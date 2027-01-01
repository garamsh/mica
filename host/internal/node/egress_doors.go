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
	// Namespace and Policy name the EgressPolicy the door is opened with.
	Namespace, Policy string
	// Socket is the path the gateway listens at.
	Socket string
}

// MaxDoors is how many doors a node has at most. The gateway keeps 256 file
// descriptors for its own files (sluice internal/gateway/held.go at
// v0.1.0-dev.12), and refuses the whole table for one socket it cannot open: a
// door has one socket, two with the model APIs', and the rest stays the
// gateway's.
const MaxDoors = 100

// The gateway reads a table of 16 MiB at most (sluice
// internal/gateway/control.go at v0.1.0-dev.12). Half is the doors', so that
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
	// Unlock lets the container of the door of id use the socket the gateway made
	// in it, which the gateway makes for its own user alone. It answers
	// fs.ErrNotExist for a socket that is not there.
	Unlock(id string) error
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

// addDoors puts each door into t with the destinations of its policy of specs.
// One whose policy the gateway would refuse, or takes more than a door's share of
// the table, is put in with none, so that what it had is taken back, and the
// whole table is refused for no door.
func (e *Egress) addDoors(t *egressapi.Table, specs map[string]workspaceapi.EgressPolicySpec) error {
	e.unserved = map[string]error{}
	if e.doors == nil {
		return nil
	}
	others, err := json.Marshal(t)
	if err != nil {
		return err
	}
	share := min(maxDoorsTable, maxTable-len(others)) / MaxDoors
	for _, d := range e.doors.Doors() {
		policy := d.Namespace + "/" + d.Policy
		spec := specs[policy]
		if len(spec.Connections)+len(spec.Routes) > 0 {
			e.unserved[d.ID] = fmt.Errorf("the EgressPolicy %s names connections or routes, which a container's socket does not carry yet", policy)
		}
		bare := egressapi.Workspace{ID: d.ID, Socket: d.Socket, Hosts: []string{}}
		w := e.reachOf(bare, spec)
		if err := checkDoor(*t, w, share); err != nil {
			e.unserved[d.ID] = fmt.Errorf("the gateway would refuse the door %s with the EgressPolicy %s: %w", d.ID, policy, err)
			if w = bare; checkDoor(*t, w, share) != nil {
				continue
			}
		}
		t.Workspaces = append(t.Workspaces, w)
	}
	return nil
}

// checkDoor is checkAlone of a door that may take share bytes of the table.
func checkDoor(t egressapi.Table, w egressapi.Workspace, share int) error {
	if err := checkAlone(t, w, nil, nil, nil); err != nil {
		return err
	}
	b, err := json.Marshal(w)
	if err != nil {
		return err
	}
	// The comma before it counts.
	if size := len(b) + 1; size > share {
		return fmt.Errorf("it takes %d bytes of the gateway's table, and a door may take %d", size, share)
	}
	return nil
}

// unlockDoors lets each container use the socket the gateway has in its door. A
// gateway keeps a socket open whose file is gone and makes no other, so such a
// door is taken out of the table and put in again.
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
		e.log.Warn("the gateway makes the sockets anew that are gone from their doors", "doors", slices.Sorted(maps.Keys(lost)))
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
			e.log.Warn("a door's socket is not opened to its container", "door", id, "error", err)
			e.unserved[id] = fmt.Errorf("the gateway's socket: %w", err)
		}
	}
	return nil
}
