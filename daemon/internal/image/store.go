package image

import (
	"context"
	"io"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// Store is the Image Store as a pull needs it, beside the Locate the
// lifecycle uses. An image becomes visible only in Publish, and no other call
// changes what Locate answers (ADR 0007).
type Store interface {
	machine.ImageStore
	// Stage opens the working area of a pull of the image, with its output
	// file created sparse at outputBytes.
	Stage(ctx context.Context, image machine.ImageDigest, outputBytes uint64) (Staging, error)
	// Lend gives the output to the user, who holds it until Reclaim, and no
	// other unprivileged user can open it. A Lend that fails gave nothing
	// away. The caller lends before the converter's VMM starts (ADR 0024).
	Lend(ctx context.Context, staging Staging, user machine.User) error
	// Reclaim takes the output back from the user Lend gave it to, and
	// restores the mode it was created with. The caller reclaims only once the
	// converter's VMM has ended, since a VMM holding the file open keeps it
	// whatever Reclaim does (ADR 0024).
	Reclaim(ctx context.Context, staging Staging) error
	// PutLayer stores the layer at the index by reading content to its end,
	// and returns its path. A read error fails the call.
	PutLayer(ctx context.Context, staging Staging, index int, content io.Reader) (path string, err error)
	// Seal truncates the output to length, flushes and hashes it, enables
	// fs-verity on it and measures it, and returns the digest. The converter's
	// VMM has ended by then (ADR 0008) and the output is reclaimed: a Seal of
	// an output still lent fails and changes nothing (ADR 0024).
	Seal(ctx context.Context, staging Staging, length uint64) (verity string, err error)
	// Record writes the MachineImage's config blob and manifest into staging.
	// It follows Seal.
	Record(ctx context.Context, staging Staging, record Record) error
	// Publish moves the staged blobs into the cache and then makes the image
	// visible in one swap of the index. It follows Record, and the caller
	// serializes its calls. An error return does not say whether the image
	// is visible: the swap of the index can have happened before a later
	// step, the sync that makes it durable, failed. Locate says which.
	Publish(ctx context.Context, staging Staging) error
	// ReplaceRun replaces the run part of the config of a listed image, in one
	// swap of the index. The image's EROFS, filesystem UUID and fs-verity
	// digest stay as they are. It returns machine.ErrImageAbsent for an image
	// not listed. As with Publish, an error does not say whether the swap
	// happened; Locate says which.
	ReplaceRun(ctx context.Context, image machine.ImageDigest, run machine.ImageRun) error
	// Discard removes the staging area. What Publish moved is left.
	Discard(ctx context.Context, staging Staging) error
	// LentOutputs lists the staging areas whose output a user holds, those an
	// earlier run left among them.
	LentOutputs(ctx context.Context) ([]LentOutput, error)
	// Sweep removes every staging area but those to keep, and every blob no
	// listed image reaches.
	Sweep(ctx context.Context, keep ...Staging) error
}

// LentOutput is a staging area whose output Lend gave to a user and no Reclaim
// has taken back.
type LentOutput struct {
	Staging Staging
	UID     uint32
}
