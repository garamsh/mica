package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"

	"github.com/garamsh/sluice/egressapi"

	"github.com/garamsh/mica/lib/workspaceapi"
)

// Door is the gateway's socket of one container of a Pod that is no VM (ADR
// 0261).
type Door struct {
	// ID is the container's in the gateway's table, a DNS label.
	ID string
	// Container is the container, as the API server names it.
	Container egressapi.Container
	// Policy is the EgressPolicy of the container's namespace the door is opened
	// with.
	Policy string
	// Socket and LLMSocket are the paths the gateway listens at, as the proxy
	// and for the model APIs.
	Socket, LLMSocket string
}

// MaxDoors is how many doors a node has at most. The gateway keeps 256 file
// descriptors for its own files (sluice internal/gateway/held.go at
// v0.1.0-dev.16), and refuses the whole table for one socket it cannot open: a
// door has two sockets, and the rest stays the gateway's.
const MaxDoors = 100

// The gateway reads a table of 16 MiB at most (sluice
// internal/gateway/control.go at v0.1.0-dev.16). Half is the doors', so that
// the VMs', whose number the node's memory bounds, have the other. Each door
// has an equal share, which no other door's policy makes smaller; a policy of
// 256 hosts of the longest names fits in it.
const (
	maxTable      = 16 << 20
	maxDoorsTable = maxTable / 2
)

// DoorKeeper holds the node's doors.
type DoorKeeper interface {
	// Doors answers every open door whose directory is there, by ID, MaxDoors at
	// most.
	Doors() []Door
	// Unlock lets the container of the door of id use the sockets the gateway
	// made in it, which the gateway makes for its own user alone. It answers
	// fs.ErrNotExist for a socket that is not there.
	Unlock(id string) error
	// Trust puts the certificate of the CA the gateway made for the door of id,
	// in PEM, into the door, and takes away what is there where it is empty.
	Trust(id, certificate string) error
}

// SetDoors gives the table the doors of keeper. It is called before Run.
func (e *Egress) SetDoors(keeper DoorKeeper) { e.doors = keeper }

// Sync sets the gateway's table now, after one being set already.
func (e *Egress) Sync(ctx context.Context) error {
	done, err := e.takeTurn(ctx)
	if err != nil {
		return err
	}
	defer done()
	return e.sync(ctx)
}

// ServeDoor answers nil once the gateway serves the door of id with all its
// EgressPolicy names.
func (e *Egress) ServeDoor(ctx context.Context, id string) error {
	done, err := e.takeTurn(ctx)
	if err != nil {
		return err
	}
	defer done()
	if err := e.sync(ctx); err != nil {
		return err
	}
	if err := e.unserved[id]; err != nil {
		return err
	}
	for _, w := range e.set.Workspaces {
		if w.ID == id {
			return nil
		}
	}
	return fmt.Errorf("the door %s is not in the gateway's table", id)
}

// takeTurn waits until no other table is being set, and answers what ends the
// turn.
func (e *Egress) takeTurn(ctx context.Context) (func(), error) {
	select {
	case e.turn <- struct{}{}:
		return func() { <-e.turn }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// addDoors puts each door into t with what its policy of specs gives it, and
// answers their IDs. One whose policy the gateway would refuse, or takes more
// than a door's share of the table, is put in with no right, so that what it had
// is taken back, and the whole table is refused for no door. containers is
// whether the gateway knows containers: without one named, no connection is
// bound.
func (e *Egress) addDoors(t *draft, specs map[string]workspaceapi.EgressPolicySpec, containers bool) (map[string]bool, error) {
	e.unserved = map[string]error{}
	ids := map[string]bool{}
	if e.doors == nil {
		return ids, nil
	}
	others := t.Table
	others.Secrets = t.secrets()
	b, err := json.Marshal(others)
	if err != nil {
		return nil, err
	}
	share := min(maxDoorsTable, maxTable-len(b)) / MaxDoors
	for _, d := range e.doors.Doors() {
		ids[d.ID] = true
		policy := d.Container.Namespace + "/" + d.Policy
		spec := specs[policy]
		bare := egressapi.Workspace{ID: d.ID, Socket: d.Socket, LLMSocket: d.LLMSocket, Hosts: []string{}}
		if containers {
			bare.Container = &d.Container
		}
		err := t.add(e.rightsOf(bare, spec, t.ready), bare, share)
		e.noteUnfit(d.ID, d.Container.Namespace, d.Container.Pod, err)
		switch {
		case err != nil:
			e.unserved[d.ID] = fmt.Errorf("the gateway would refuse the door %s with the EgressPolicy %s: %w", d.ID, policy, err)
		case !containers && len(spec.Connections) > 0:
			e.unserved[d.ID] = fmt.Errorf("the EgressPolicy %s names connections, which the gateway on this node gives a container from release %s", policy, containersSince)
		}
	}
	return ids, nil
}

// trustDoors puts the certificate of its CA into each door that binds a
// connection, and leaves none in the others, whose CA the gateway keeps. A door
// this fails for is not served, and is looked at again at the next pass.
func (e *Egress) trustDoors(ctx context.Context) {
	e.untrusted = false
	for _, w := range e.set.Workspaces {
		if w.Socket == "" {
			continue
		}
		var certificate string
		var err error
		if slices.ContainsFunc(w.Bindings, func(b egressapi.Binding) bool { return b.Secret.Caller == ConnectionCaller }) {
			certificate, err = e.gateway.Authority(ctx, w.ID)
		}
		if err == nil {
			err = e.doors.Trust(w.ID, certificate)
		}
		if err != nil {
			e.log.Warn("a door has not the certificate of its CA", "door", w.ID, "error", err)
			e.unserved[w.ID] = fmt.Errorf("the certificate of the door's CA: %w", err)
			e.untrusted = true
		}
	}
}

// unlockDoors lets each container use the sockets the gateway has in its door.
// A gateway keeps a socket open whose file is gone and makes no other, so such a
// door is taken out of the table and put in again, with a CA made anew.
func (e *Egress) unlockDoors(ctx context.Context) error {
	whole := *e.set
	locked := map[string]error{}
	lost := map[string]bool{}
	for _, w := range whole.Workspaces {
		if w.Socket == "" {
			continue
		}
		err := e.doors.Unlock(w.ID)
		locked[w.ID] = err
		if errors.Is(err, fs.ErrNotExist) {
			lost[w.ID] = true
		}
	}
	if len(lost) > 0 {
		e.log.Warn("the gateway makes the sockets anew of doors that lack one", "doors", slices.Sorted(maps.Keys(lost)))
		rest := whole
		rest.Workspaces = slices.DeleteFunc(slices.Clone(whole.Workspaces), func(w egressapi.Workspace) bool { return lost[w.ID] })
		for _, t := range []egressapi.Table{rest, whole} {
			if err := e.setTable(ctx, t); err != nil {
				return err
			}
		}
		for id := range lost {
			locked[id] = e.doors.Unlock(id)
		}
	}
	for id, err := range locked {
		if err != nil {
			e.log.Warn("a door's sockets are not opened to its container", "door", id, "error", err)
			e.unserved[id] = fmt.Errorf("the gateway's sockets: %w", err)
		}
	}
	return nil
}
