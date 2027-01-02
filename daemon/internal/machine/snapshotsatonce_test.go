package machine_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/machine/memory"
)

// heldSnapshots is a Driver whose snapshots wait for letGo.
type heldSnapshots struct {
	*memory.Driver
	letGo           chan struct{}
	writing, paused atomic.Int32
}

func (d *heldSnapshots) Pause(ctx context.Context, id machine.MachineID) error {
	d.paused.Add(1)
	return d.Driver.Pause(ctx, id)
}

func (d *heldSnapshots) Snapshot(ctx context.Context, id machine.MachineID) (machine.DriverSnapshot, error) {
	d.writing.Add(1)
	<-d.letGo
	defer d.writing.Add(-1)
	return d.Driver.Snapshot(ctx, id)
}

func TestSnapshot_SoManyAreWrittenAtOnce(t *testing.T) {
	ctx := context.Background()
	e := newEnv(machine.CapabilitySnapshot, machine.CapabilityDiskHotplug)
	const machines = machine.SnapshotsAtOnce + 2
	id := func(i int) machine.MachineID { return machine.MachineID(fmt.Sprintf("m%d", i)) }
	for i := range machines {
		e.inState(t, id(i), machine.StateRunning)
	}
	e.disks.Provide("d")
	e.inState(t, "attaching", machine.StateRunning)
	driver := &heldSnapshots{Driver: e.driver, letGo: make(chan struct{})}
	svc := machine.NewService(driver, e.sup, e.net, e.disks, e.images, e.snaps, e.guest, e.clock, e.store, e.permit,
		machine.NewUIDs(machine.UIDRange{First: 1000, Count: 256}), e.events, machine.WithKernels(memory.Kernels()), machine.WithCatalog(e.catalog), machine.AskingAboutDisksFor(time.Second))
	require.NoError(t, svc.Restore(ctx, time.Now().Add(time.Second)))

	// A snapshot that waits for its Machine has no place yet.
	e.guest.Silence("find-disk", true)
	attached := e.inBackground(t, "find-disk", func() error { return svc.AttachDisk(ctx, "attaching", rw("d")) })
	waits := inGo(func() error { return svc.Snapshot(ctx, "attaching", "snap-attaching", "r") })

	taken := make([]<-chan error, machines)
	for i := range machine.SnapshotsAtOnce {
		taken[i] = inGo(func() error { return svc.Snapshot(ctx, id(i), machine.SnapshotID("snap-"+id(i)), "r") })
	}
	require.Eventually(t, func() bool { return driver.writing.Load() == machine.SnapshotsAtOnce }, patience, time.Millisecond)
	for i := machine.SnapshotsAtOnce; i < machines; i++ {
		taken[i] = inGo(func() error { return svc.Snapshot(ctx, id(i), machine.SnapshotID("snap-"+id(i)), "r") })
		require.Eventually(t, func() bool { return machine.LockUsers(svc, id(i)) == 1 }, patience, time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	assert.EqualValues(t, machine.SnapshotsAtOnce, driver.writing.Load())
	assert.EqualValues(t, machine.SnapshotsAtOnce, driver.paused.Load(), "a guest runs on while its snapshot waits")

	// A stop does not wait for the snapshots of others.
	last := machines - 1
	require.NoError(t, requireSoon(t, inGo(func() error { return svc.Stop(ctx, id(last), 0) }), "the stop does not end"))
	require.ErrorContains(t, <-taken[last], "a stop of the Machine waits")

	close(driver.letGo)
	for i := range last {
		require.NoError(t, requireSoon(t, taken[i], "a snapshot does not end"))
	}
	assert.Zero(t, driver.writing.Load())
	require.Error(t, requireSoon(t, attached, "the attach does not end"))
	require.NoError(t, requireSoon(t, waits, "a snapshot does not end"))
}
