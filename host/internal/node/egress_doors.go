package node

import (
	"context"
	"errors"
	"fmt"
	"net/http"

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

// DoorKeeper holds the node's doors.
type DoorKeeper interface {
	// Doors answers every open door whose directory is there, by ID.
	Doors() []Door
	// Unlock lets each container use the sockets the gateway made in its door,
	// which the gateway makes for its own user alone. It is called after each
	// table the gateway took.
	Unlock()
	// Trust puts the certificate of the CA the gateway made for the door of id,
	// in PEM, into the door.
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
// answers their IDs. containers is whether the gateway knows containers: without
// one named, no connection is bound.
func (e *Egress) addDoors(t *draft, specs map[string]workspaceapi.EgressPolicySpec, containers bool) map[string]bool {
	e.unserved = map[string]error{}
	ids := map[string]bool{}
	if e.doors == nil {
		return ids
	}
	for _, d := range e.doors.Doors() {
		ids[d.ID] = true
		policy := d.Container.Namespace + "/" + d.Policy
		spec := specs[policy]
		bare := egressapi.Workspace{ID: d.ID, Socket: d.Socket, LLMSocket: d.LLMSocket, Hosts: []string{}}
		if containers {
			bare.Container = &d.Container
		}
		err := t.add(e.rightsOf(bare, spec, t.ready), bare)
		e.noteUnfit(d.ID, d.Container.Namespace, d.Container.Pod, err)
		switch {
		case err != nil:
			e.unserved[d.ID] = fmt.Errorf("the gateway would refuse the door %s: %w", d.ID, err)
		case !containers && len(spec.Connections) > 0:
			e.unserved[d.ID] = fmt.Errorf("the EgressPolicy %s names connections, which the gateway on this node gives a container from release %s", policy, containersSince)
		}
	}
	return ids
}

// openDoors lets each container use its door of the table the gateway holds: the
// sockets, and the certificate of the CA where the gateway made one. A door that
// lacks its certificate is not served, and is looked at again at the next pass.
func (e *Egress) openDoors(ctx context.Context) {
	e.untrusted = false
	if e.doors == nil {
		return
	}
	e.doors.Unlock()
	for _, w := range e.set.Workspaces {
		if w.Socket == "" {
			continue
		}
		certificate, err := e.gateway.Authority(ctx, w.ID)
		if refusal, ok := errors.AsType[*egressapi.Error](err); ok && refusal.Status == http.StatusNotFound {
			continue
		}
		if err == nil {
			err = e.doors.Trust(w.ID, certificate)
		}
		if err != nil {
			e.log.Warn("a door lacks the certificate of its CA", "door", w.ID, "error", err)
			e.unserved[w.ID] = fmt.Errorf("the certificate of the door's CA: %w", err)
			e.untrusted = true
		}
	}
}
