package image_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/image"
	"github.com/garamsh/mica/daemon/internal/image/memory"
	"github.com/garamsh/mica/daemon/internal/machine"
)

// pullSteps are the calls of a successful pull in the order it reaches them.
// Each is the point ADR 0007's table has a failure at, with the ports' own
// calls the table folds into a step. "end leftover" is the Terminate that ends
// a converter an earlier pull left running, and "terminate" the one that ends
// the pull's own.
var pullSteps = []string{"locate", "end leftover", "stage", "manifest", "config", "layer", "put-layer", "describe", "start", "boot", "convert", "terminate", "seal", "record", "publish"}

// inject makes the step of pullSteps fail with err, and heal makes it succeed
// again.
func inject(r *rig, step string, err error) {
	switch step {
	case "end leftover":
		r.failAt("terminate", err)
	case "terminate":
		r.failToEnd(err)
	default:
		r.failAt(step, err)
	}
}

func heal(r *rig, step string) {
	if step == "end leftover" {
		step = "terminate"
	}
	r.heal(step)
}

// ran is how many times a pull reached the step of pullSteps. Its two
// Terminates are told apart by their order.
func ran(r *rig, step string) int {
	switch step {
	case "end leftover":
		return min(r.calls("terminate"), 1)
	case "terminate":
		return max(r.calls("terminate")-1, 0)
	}
	return r.calls(step)
}

// A failure at any step leaves nothing visible in the cache, and no step
// after it runs. The control of each is the same pull succeeding once the
// failure is withdrawn, which shows the failure was the only thing in its way.
func TestPull_FailureAtAStepLeavesNothingVisible(t *testing.T) {
	// The converter's VMM is ended after a failure from describe to convert,
	// so a terminate that follows them is cleanup and not a later step.
	cleanup := func(failing, later string) bool {
		i := slices.Index(pullSteps, failing)
		return later == "terminate" && i >= slices.Index(pullSteps, "describe") && i <= slices.Index(pullSteps, "convert")
	}

	for i, step := range pullSteps {
		t.Run(step, func(t *testing.T) {
			r := newRig(t)
			ref := r.add("one")
			boom := errors.New("injected at " + step)
			inject(r, step, boom)

			err := r.pull(ref)

			e := requireKind(t, err, machine.ErrFailed)
			assert.Contains(t, e.Reason, boom.Error())
			assert.NotZero(t, ran(r, step), "the step never ran, so nothing was injected")
			for _, later := range pullSteps[i+1:] {
				if !cleanup(step, later) {
					assert.Zero(t, ran(r, later), "step %s ran after %s failed", later, step)
				}
			}
			assert.Empty(t, r.store.Listed(), "the cache lists an image")
			_, locateErr := r.store.Locate(t.Context(), ref.Digest)
			if step != "locate" { // the injected failure is what Locate answers
				assert.ErrorIs(t, locateErr, machine.ErrImageAbsent)
			}
			left := 0
			if step == "terminate" {
				left = 1 // The VMM may still use it.
			}
			assert.Equal(t, left, r.store.Staging(), "the staging areas left")

			heal(r, step)
			require.NoError(t, r.pull(ref), "the pull did not succeed once the failure was withdrawn")
			r.requireListed(t, ref)
			assert.Zero(t, r.store.Staging())
			_, running := r.sup.Running(conversionID(ref))
			assert.False(t, running)
		})
	}
}

// A failure of the converter's VMM, wherever it came from, leaves the VMM
// ended and its user released; one that cannot be ended leaves both, because a
// VMM may still run as that user.
func TestPull_ConverterVMEndsWhateverHappened(t *testing.T) {
	for _, step := range []string{"describe", "start", "boot", "convert", "seal", "record", "publish"} {
		t.Run("a failed "+step+" ends it", func(t *testing.T) {
			r := newRig(t)
			ref := r.add("one")
			r.failAt(step, errors.New("injected"))

			require.Error(t, r.pull(ref))

			r.requireNothingVisible(t, ref)
			assert.Equal(t, 1, ran(r, "terminate"), "the converter's VMM was not ended")
		})
	}

	t.Run("a VMM that cannot be ended keeps its user and fails the pull before the output is used", func(t *testing.T) {
		r := newRig(t)
		ref := r.add("one")
		r.failToEnd(errors.New("injected"))

		err := requireKind(t, r.pull(ref), machine.ErrFailed)

		assert.Contains(t, err.Reason, "end the converter's VMM")
		assert.Zero(t, r.calls("seal"), "the output was used while the VMM may still run")
		assert.Equal(t, 1, r.uids.Held(), "the user was released with a VMM that may still run")
		assert.Empty(t, r.store.Listed())
		assert.Equal(t, 1, r.store.Staging(), "the staging area was removed with a VMM that may still use it")
		image.EndLeft(t.Context(), r.svc)
		assert.Equal(t, 1, r.uids.Held(), "a pass that does not end the VMM releases nothing")
		assert.Equal(t, 1, r.store.Staging())

		// The next pull ends the VMM, and what it held goes.
		r.heal("terminate")
		require.NoError(t, r.pull(ref))
		assert.Zero(t, r.uids.Held())
		assert.Zero(t, r.store.Staging())
	})
}

// A pull ends a converter left running under the image's identifier, as a
// Terminate that failed leaves it, and converts under the same identifier. The
// control is a second start of the identifier while the leftover runs, which
// the supervision refuses as the real adapter does: without the first stage,
// that start is the pull's.
func TestPull_EndsTheConverterAFailedTerminateLeftRunning(t *testing.T) {
	r := newRig(t)
	ref := r.add("one")
	id := conversionID(ref)
	stuck := machine.User{UID: firstUID + 7, GID: firstUID + 7}
	require.NoError(t, r.sup.Start(t.Context(), id, machine.ProcessDescription{}, stuck))
	user, running := r.sup.User(id)
	require.True(t, running, "no converter is left running, so there is nothing to end")
	require.Equal(t, stuck, user)

	err := r.sup.Start(t.Context(), id, machine.ProcessDescription{}, stuck)

	require.Error(t, err, "a second start of the identifier was not refused while the leftover runs")

	var converted machine.MachineID
	r.conv.Serve(func(_ context.Context, got machine.MachineID, _ image.ConversionJob) (uint64, error) {
		converted = got
		return memory.DefaultLength, nil
	})

	require.NoError(t, r.pull(ref))

	r.requireListed(t, ref)
	assert.Equal(t, id, converted, "the pull converted under another identifier")
	_, running = r.sup.Running(id)
	assert.False(t, running, "a converter outlived the pull")
}

// A publish that fails has moved its blobs, which no listed image reaches
// until the sweep removes them (ADR 0007 step 9).
func TestPull_FailedPublishLeavesUnreferencedBlobsTheSweepRemoves(t *testing.T) {
	r := newRig(t)
	ref := r.add("one")
	r.failAt("publish", errors.New("injected"))

	require.Error(t, r.pull(ref))

	r.requireNothingVisible(t, ref)
	assert.NotZero(t, r.store.Unreferenced(), "the blobs were not moved before the replace, so the case is not the one under test")

	require.NoError(t, r.sweep(t))
	assert.Zero(t, r.store.Unreferenced())
}

// A Publish that fails after the swap of the index leaves the image visible,
// and a pull that failed leaves nothing visible, so the pull succeeds; one that
// fails before the swap fails (the control).
func TestPull_PublishFailingAfterTheSwapIsSuccess(t *testing.T) {
	after := newRig(t)
	ref := after.add("one")
	after.failAt("publish-sync", errors.New("sync failed"))

	require.NoError(t, after.pull(ref))
	after.requireListed(t, ref)

	before := newRig(t)
	ref = before.add("one")
	before.failAt("publish", errors.New("injected"))

	requireKind(t, before.pull(ref), machine.ErrFailed)
	before.requireNothingVisible(t, ref)
}

// A staging area that cannot be removed after a failure is reported with it.
func TestPull_FailureAndFailedCleanupAreBothReported(t *testing.T) {
	r := newRig(t)
	ref := r.add("one")
	r.failAt("convert", errors.New("converter broke"))
	r.failAt("discard", errors.New("disk gone"))

	err := requireKind(t, r.pull(ref), machine.ErrFailed)

	assert.Contains(t, err.Reason, "converter broke")
	assert.Contains(t, err.Reason, "disk gone")
	assert.Empty(t, r.store.Listed())
	assert.Equal(t, 1, r.store.Staging(), "the staging area is what the sweep removes")

	require.NoError(t, r.sweep(t))
	assert.Zero(t, r.store.Staging())
}

// Once the image is visible a failed removal of staging changes nothing a
// caller sees (ADR 0007 step 10).
func TestPull_FailedRemovalAfterThePublishIsSuccess(t *testing.T) {
	r := newRig(t)
	ref := r.add("one")
	r.failAt("discard", errors.New("injected"))

	require.NoError(t, r.pull(ref))

	r.requireListed(t, ref)
	assert.Equal(t, 1, r.store.Staging())

	// The control: the sweep removes the leftover and keeps the image.
	require.NoError(t, r.sweep(t))
	assert.Zero(t, r.store.Staging())
	r.requireListed(t, ref)
}
