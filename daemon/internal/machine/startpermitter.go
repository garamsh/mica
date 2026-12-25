package machine

import "context"

// StartPermitter says whether a Machine may be started now. The fencing issue
// fills it with the deadline; Start asks it before doing anything else.
type StartPermitter interface {
	// PermitStart returns nil to permit the start, or the reason it is refused.
	PermitStart(ctx context.Context, id MachineID) error
	// EndedByExpiry says whether the fencing expiry ended the VMM the Machine was
	// last started with, also once a renewal permits starts again.
	EndedByExpiry(id MachineID) bool
}
