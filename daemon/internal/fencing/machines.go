package fencing

import (
	"context"
	"time"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// Machines is the lifecycle as the deadline needs it: the Machines to bring
// to Stopped once their supervisors are gone. machine.Service satisfies it.
type Machines interface {
	List(ctx context.Context) ([]machine.Machine, error)
	// ForceStop ends the Machine's VMM at once and leaves it Stopped.
	ForceStop(ctx context.Context, id machine.MachineID) error
	// Expire is ForceStop for a passed expiry. It waits for the VMM no longer
	// than endBy: one not gone by then leaves its Machine Faulted for the
	// lifecycle to go on with. It does nothing and reports false while a call
	// holds the Machine. What fails is on the Machine and in the log.
	Expire(ctx context.Context, id machine.MachineID, endBy time.Time) bool
}
