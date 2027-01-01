package node

import (
	"context"
	"fmt"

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

// DoorKeeper holds the node's doors.
type DoorKeeper interface {
	// Doors answers every open door whose directory is there, by ID.
	Doors() []Door
	// Unlock lets each container use the socket the gateway made in its door,
	// which the gateway makes for its own user alone. It is called after each
	// table the gateway took.
	Unlock()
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

// addDoors puts each door into t with the destinations of its policy of specs,
// but for one the gateway would refuse, and the whole table for it.
func (e *Egress) addDoors(t *egressapi.Table, specs map[string]workspaceapi.EgressPolicySpec) {
	e.unserved = map[string]error{}
	if e.doors == nil {
		return
	}
	for _, d := range e.doors.Doors() {
		policy := d.Namespace + "/" + d.Policy
		spec := specs[policy]
		if len(spec.Connections)+len(spec.Routes) > 0 {
			e.unserved[d.ID] = fmt.Errorf("the EgressPolicy %s names connections or routes, which a container's socket does not carry yet", policy)
		}
		w := e.reachOf(egressapi.Workspace{ID: d.ID, Socket: d.Socket, Hosts: []string{}}, spec)
		if err := checkAlone(*t, w, nil, nil, nil); err != nil {
			e.unserved[d.ID] = fmt.Errorf("the gateway would refuse the door %s: %w", d.ID, err)
			continue
		}
		t.Workspaces = append(t.Workspaces, w)
	}
}
