package image_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/image"
	"github.com/garamsh/mica/daemon/internal/machine"
)

// outlived has micad end in the middle of a conversion whose supervisor has
// ended and whose VMM does not, and starts the next one, with an allocator that
// knows of no user. It returns the user the converter runs as.
func (r *rig) outlived(t *testing.T, ref image.Reference) machine.User {
	t.Helper()
	id := conversionID(ref)
	converting, release := make(chan machine.User, 1), make(chan struct{})
	r.conv.Serve(func(_ context.Context, id machine.MachineID, _ image.ConversionJob) (uint64, error) {
		user, _ := r.sup.User(id)
		converting <- user
		<-release
		return 0, errors.New("micad is gone")
	})
	pulled := make(chan error, 1)
	go func() { pulled <- r.pull(ref) }()
	user := <-converting
	require.NoError(t, r.sup.Terminate(t.Context(), id))
	r.failAt("terminate", errors.New("its VMM is not gone"))
	t.Cleanup(func() { close(release); <-pulled })

	r.uids = machine.NewUIDs(machine.UIDRange{First: firstUID, Count: 8})
	r.conv.Serve(nil)
	r.start()
	return user
}

// A converter VMM that outlived micad and its own supervisor does not keep micad
// from starting, and keeps its staging area and its user until it is gone.
func TestSweep_AConverterThatDoesNotEndKeepsItsStagingAndItsUser(t *testing.T) {
	ends := map[string]func(*testing.T, *rig, image.Reference){
		"Watch ends it": func(t *testing.T, r *rig, _ image.Reference) { image.EndLeft(t.Context(), r.svc) },
		"a pull of the image ends it": func(t *testing.T, r *rig, ref image.Reference) {
			require.NoError(t, r.pull(ref))
			r.requireListed(t, ref)
		},
	}
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			ref := r.add("one")
			user := r.outlived(t, ref)
			crashed := r.add("crashed")
			r.store.Leave(crashed.Digest)

			require.NoError(t, r.sweep(t))

			assert.Equal(t, 1, r.store.Staging(), "the area no converter holds is swept, and the other kept")
			require.Equal(t, 1, r.uids.Held())
			uid, err := r.uids.AllocateMachine("m")
			require.NoError(t, err)
			assert.NotEqual(t, user.UID, uid, "a Machine got the user the VMM runs as")
			r.uids.ReleaseMachine("m")

			image.EndLeft(t.Context(), r.svc)
			assert.Equal(t, 1, r.store.Staging(), "a pass that does not end the VMM releases nothing")
			assert.Equal(t, 1, r.uids.Held())

			r.heal("terminate")
			end(t, r, ref)
			assert.Zero(t, r.store.Staging())
			assert.Zero(t, r.uids.Held())
		})
	}
}

// A start waits for the converters no longer than its bound, however many.
func TestSweep_WaitsOnceForTheConvertersThatDoNotEnd(t *testing.T) {
	r := newRig(t)
	for _, tag := range []string{"a", "b", "c", "d", "e"} {
		r.sup.KeepState(conversionID(r.add(tag)))
	}
	r.svc = image.NewService(r.registry, r.conv, r.store, r.uids, r.driver, slowEnds{r.sup}, r.settings)
	const bound = 300 * time.Millisecond
	began := time.Now()
	require.NoError(t, r.svc.Sweep(t.Context(), began.Add(bound)))
	assert.Less(t, time.Since(began), 2*bound)
}

// slowEnds are conversions whose VMMs do not end within any caller's wait.
type slowEnds struct{ machine.Supervision }

func (slowEnds) Terminate(ctx context.Context, _ machine.MachineID) error {
	<-ctx.Done()
	return ctx.Err()
}

// stuckEnd is a conversion supervision in which one converter does not end within
// any caller's wait. entered gets each call that waits for it.
type stuckEnd struct {
	machine.Supervision
	id      machine.MachineID
	entered chan struct{}
}

func (s stuckEnd) Terminate(ctx context.Context, id machine.MachineID) error {
	if id != s.id {
		return s.Supervision.Terminate(ctx, id)
	}
	s.entered <- struct{}{}
	<-ctx.Done()
	return ctx.Err()
}

// A pull that waits for a converter that is stuck holds up no other pull, and
// nobody that waits for the same converter longer than their own context.
func TestPull_AConverterThatIsStuckHoldsUpItsOwnImageAlone(t *testing.T) {
	r := newRig(t)
	stuck, other := r.add("stuck"), r.add("other")
	sup := stuckEnd{r.sup, conversionID(stuck), make(chan struct{}, 8)}
	r.sup.KeepState(sup.id)
	r.svc = image.NewService(r.registry, r.conv, r.store, r.uids, r.driver, sup, r.settings, image.WithPullTimeout(3*time.Second))
	require.NoError(t, r.svc.Sweep(t.Context(), time.Now().Add(20*time.Millisecond)))
	<-sup.entered

	pulled := make(chan error, 1)
	go func() { pulled <- r.pull(stuck) }()
	<-sup.entered

	began := time.Now()
	require.NoError(t, r.pull(other))
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	image.EndLeft(ctx, r.svc)
	assert.Less(t, time.Since(began), 2*time.Second)
	assert.Error(t, <-pulled)
}
