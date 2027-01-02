package machine_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/machine/memory"
)

// patience is how long a test waits for what comes at once when the bound under
// test holds.
const patience = 10 * time.Second

func requireSoon(t *testing.T, done <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(patience):
		require.Fail(t, what)
		return nil
	}
}

// inBackground runs call and returns once the guest was asked step.
func (e *env) inBackground(t *testing.T, step string, call func() error) <-chan error {
	t.Helper()
	before := e.guest.Calls(step)
	done := make(chan error, 1)
	go func() { done <- call() }()
	require.Eventually(t, func() bool { return e.guest.Calls(step) > before }, patience, time.Millisecond)
	return done
}

func TestGuestDisk_AnAttachHasABoundOfItsOwnAndARetryConverges(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name   string
		call   func(machine.Service) error
		plugs  machine.DiskID
		before func(*testing.T, machine.Service)
	}{
		{"a disk", func(s machine.Service) error { return s.AttachDisk(ctx, "m", rw("d")) }, "d", nil},
		{"a layer", func(s machine.Service) error { return s.AttachLayer(ctx, "m", usrLayer) }, "layer/" + usrLayer, nil},
		{"a repeated disk", func(s machine.Service) error { return s.AttachDisk(ctx, "m", rw("d")) }, "d", func(t *testing.T, s machine.Service) {
			require.NoError(t, s.AttachDisk(ctx, "m", rw("d")))
		}},
		{"a repeated layer", func(s machine.Service) error { return s.AttachLayer(ctx, "m", usrLayer) }, "layer/" + usrLayer, func(t *testing.T, s machine.Service) {
			require.NoError(t, s.AttachLayer(ctx, "m", usrLayer))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnvWith(hotplugAndResize, machine.WithLayers(layerDir{}))
			e.guest.Layer("layer/"+usrLayer, usrUUID)
			e.disks.Provide("d")
			e.inState(t, "m", machine.StateRunning)
			svc := e.reopenedWith(t, machine.WithLayers(layerDir{}), machine.AskingAboutDisksFor(50*time.Millisecond))
			if c.before != nil {
				c.before(t, svc)
			}

			e.guest.Silence("find-disk", true)
			called := e.inBackground(t, "find-disk", func() error { return c.call(svc) })
			require.ErrorIs(t, requireSoon(t, called, "the attach does not end"), machine.ErrFailed)
			assert.Equal(t, c.before != nil, slices.Contains(e.driver.HotDisks("m"), c.plugs), "what the attach plugged is taken off, and what was there stays")

			e.guest.Silence("find-disk", false)
			require.NoError(t, c.call(svc))
			assert.True(t, e.guest.DiskFound("m", c.plugs))
		})
	}
}

func TestGuestDisk_ADetachOfWhatIsOnlyReadHasABoundOfItsOwn(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name           string
		attach, detach func(machine.Service) error
		plugs          machine.DiskID
	}{
		{
			"a layer",
			func(s machine.Service) error { return s.AttachLayer(ctx, "m", usrLayer) },
			func(s machine.Service) error { return s.DetachLayer(ctx, "m", usrLayer) },
			"layer/" + usrLayer,
		},
		{
			"a read-only disk",
			func(s machine.Service) error {
				return s.AttachDisk(ctx, "m", machine.DiskAttachment{Disk: "d", ReadOnly: true})
			},
			func(s machine.Service) error { return s.DetachDisk(ctx, "m", "d") },
			"d",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnvWith(hotplugAndResize, machine.WithLayers(layerDir{}))
			e.guest.Layer("layer/"+usrLayer, usrUUID)
			e.disks.Provide("d")
			e.inState(t, "m", machine.StateRunning)
			svc := e.reopenedWith(t, machine.WithLayers(layerDir{}), machine.AskingAboutDisksFor(50*time.Millisecond))
			require.NoError(t, c.attach(svc))

			e.guest.Silence("release-disk", true)
			called := e.inBackground(t, "release-disk", func() error { return c.detach(svc) })
			require.ErrorIs(t, requireSoon(t, called, "the detach does not end"), machine.ErrFailed)
			assert.Contains(t, e.driver.HotDisks("m"), c.plugs, "it stays attached")

			e.guest.Silence("release-disk", false)
			require.NoError(t, c.detach(svc))
			assert.NotContains(t, e.driver.HotDisks("m"), c.plugs)
		})
	}
}

// The unmount of a disk that is written to flushes it, however long that takes.
func TestGuestDisk_ADetachOfAWrittenDiskWaitsForItsFlush(t *testing.T) {
	ctx := context.Background()
	const answer = 20 * time.Millisecond
	e := attachedRunning(t)
	svc := e.reopenedWith(t, machine.AskingAboutDisksFor(answer))
	e.guest.Silence("release-disk", true)
	called := e.inBackground(t, "release-disk", func() error { return svc.DetachDisk(ctx, "m", "d") })
	select {
	case err := <-called:
		require.Fail(t, "the detach did not wait for the flush", "%v", err)
	case <-time.After(10 * answer):
	}
	require.NoError(t, requireSoon(t, inGo(func() error { return svc.Stop(ctx, "m", 0) }), "the stop does not end"))
	require.ErrorIs(t, <-called, machine.ErrFailed)
}

func inGo(call func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- call() }()
	return done
}

func TestGuestDisk_ADetachOfAWrittenDiskGivesWayToAStop(t *testing.T) {
	ctx := context.Background()

	t.Run("while it waits", func(t *testing.T) {
		e := attachedRunning(t)
		e.guest.Silence("release-disk", true)
		called := e.inBackground(t, "release-disk", func() error { return e.svc.DetachDisk(ctx, "m", "d") })
		require.NoError(t, requireSoon(t, inGo(func() error { return e.svc.Stop(ctx, "m", 0) }), "the stop does not end"))
		err := <-called
		require.ErrorIs(t, err, machine.ErrFailed)
		require.ErrorContains(t, err, "a stop of the Machine waits")

		m := e.requireState(t, "m", machine.StateStopped)
		assert.Equal(t, []machine.DiskAttachment{rw("d")}, m.Disks, "the disk stays attached")
		require.NoError(t, e.svc.DetachDisk(ctx, "m", "d"), "a retry detaches it")
	})

	t.Run("when the stop came first", func(t *testing.T) {
		e := attachedRunning(t)
		entered, letGo := e.driver.Hold("resume")
		require.NoError(t, e.svc.Pause(ctx, "m"))
		resumed := inGo(func() error { return e.svc.Resume(ctx, "m") })
		<-entered
		e.guest.Silence("release-disk", true)
		detached := inGo(func() error { return e.svc.DetachDisk(ctx, "m", "d") })
		require.Eventually(t, func() bool { return machine.LockUsers(e.svc, "m") == 2 }, patience, time.Millisecond)
		stopped := inGo(func() error { return e.svc.Stop(ctx, "m", 0) })
		require.Eventually(t, func() bool { return machine.LockUsers(e.svc, "m") == 3 }, patience, time.Millisecond)
		letGo()
		require.NoError(t, <-resumed)
		require.NoError(t, requireSoon(t, stopped, "the stop does not end"))
		// The lock decides which of the two goes first.
		if err := <-detached; err != nil {
			require.ErrorIs(t, err, machine.ErrFailed)
		}
	})
}

func TestInspect_TheWaitForTheContainersHasABoundOfItsOwn(t *testing.T) {
	ctx := context.Background()
	e := newEnv(podCaps...)
	e.podRunning(t, "p", podSpec())
	e.createContainer(t, "p", "web")
	require.NoError(t, e.svc.StartContainer(ctx, "p", "web"))
	svc := e.reopenedWith(t, machine.AskingAboutContainersFor(50*time.Millisecond))

	e.guest.Silence("start-container", true)
	inspected := e.inBackground(t, "start-container", func() error {
		m, err := svc.Inspect(ctx, "p")
		if err == nil && m.Containers[0].State != machine.ContainerRunning {
			return errors.New("the container is not reported as it is recorded")
		}
		return err
	})
	require.NoError(t, requireSoon(t, inGo(func() error { return svc.Stop(ctx, "p", 0) }), "the stop does not end"))
	require.NoError(t, <-inspected)
}

func TestRestore_SettlesTheMachinesSideBySide(t *testing.T) {
	ctx := context.Background()
	e := newEnv(machine.CapabilityDiskHotplug)
	for _, id := range []machine.MachineID{"a", "b"} {
		disk := machine.DiskID("disk-" + id)
		e.disks.Provide(disk)
		e.inState(t, id, machine.StateRunning)
		require.NoError(t, e.svc.AttachDisk(ctx, id, rw(disk)))
	}
	e.guest.Silence("find-disk", true)
	before := e.guest.Calls("find-disk")
	reopened := make(chan machine.Service, 1)
	go func() {
		svc := e.reopenedWith(t, machine.SettlingFor(2*time.Second))
		machine.FindRestored(ctx, svc)
		reopened <- svc
	}()
	require.Eventually(t, func() bool { return e.guest.Calls("find-disk") == before+2 }, time.Second, time.Millisecond, "both guests are asked before one has answered")
	svc := <-reopened
	for _, id := range []machine.MachineID{"a", "b"} {
		m, err := svc.Inspect(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, machine.StateFaulted, m.State)
	}
}

// slowToFind is a guest that finds each disk of one Machine after a while.
type slowToFind struct {
	*memory.Guest
	id   machine.MachineID
	each time.Duration
}

func (g slowToFind) FindDisk(ctx context.Context, id machine.MachineID, a machine.DiskAttachment) error {
	if id == g.id {
		select {
		case <-time.After(g.each):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return g.Guest.FindDisk(ctx, id, a)
}

func TestRestore_AMachineHasOneBoundForAllItsDisks(t *testing.T) {
	ctx := context.Background()
	const disks, each = 10, 100 * time.Millisecond
	for _, c := range []struct {
		name  string
		bound time.Duration
		want  machine.State
	}{
		{"that all of them take longer than", 3 * each, machine.StateFaulted},
		{"that all of them are found within", 100 * each, machine.StateRunning},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnvWith(hotplugAndResize, machine.WithLayers(layerDir{}))
			e.guest.Layer("layer/"+usrLayer, usrUUID)
			e.inState(t, "a", machine.StateRunning)
			for i := range disks {
				d := machine.DiskID(fmt.Sprintf("d%d", i))
				e.disks.Provide(d)
				require.NoError(t, e.svc.AttachDisk(ctx, "a", machine.DiskAttachment{Disk: d}))
			}
			require.NoError(t, e.svc.AttachLayer(ctx, "a", usrLayer))
			// Each question is within a call's bound for one, or past it.
			svc := machine.NewService(e.driver, e.sup, e.net, e.disks, e.images, e.snaps, slowToFind{e.guest, "a", each}, e.clock, e.store, e.permit,
				machine.NewUIDs(machine.UIDRange{First: 1000, Count: 256}), e.events, machine.WithKernels(memory.Kernels()), machine.WithCatalog(e.catalog), machine.WithLayers(layerDir{}),
				machine.AskingAboutDisksFor(each/2), machine.SettlingFor(c.bound))
			before := e.guest.Calls("find-disk")
			require.NoError(t, svc.Restore(ctx, time.Now().Add(time.Second)))
			machine.FindRestored(ctx, svc)
			found := e.guest.Calls("find-disk") - before

			m, err := svc.Inspect(ctx, "a")
			require.NoError(t, err)
			assert.Equal(t, c.want, m.State, m.FailureReason)
			assert.Len(t, m.Disks, disks)
			if c.want == machine.StateFaulted {
				assert.Less(t, found, 4, "nothing more is asked once the bound has passed")
				rec, _ := e.store.Record("a")
				assert.Equal(t, machine.StateFaulted, rec.Machine.State, "the finding is recorded")
			} else {
				assert.Equal(t, disks+1, found)
			}
		})
	}
}

// A stop waits for none of the calls before it: neither the one the guest is
// asked for nor those that wait their turn.
func TestGuestDisk_EachCallBeforeAStopGivesWay(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name, step string
		first      func(machine.Service) error
	}{
		{"an attach is asked", "find-disk", func(s machine.Service) error { return s.AttachDisk(ctx, "m", rw("d")) }},
		{"a detach of what is only read is asked", "release-disk", func(s machine.Service) error { return s.DetachLayer(ctx, "m", usrLayer) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnvWith(hotplugAndResize, machine.WithLayers(layerDir{}))
			e.guest.Layer("layer/"+usrLayer, usrUUID)
			for _, d := range []machine.DiskID{"d", "d2", "d3"} {
				e.disks.Provide(d)
			}
			e.inState(t, "m", machine.StateRunning)
			svc := e.reopenedWith(t, machine.WithLayers(layerDir{}), machine.AskingAboutDisksFor(time.Hour))
			require.NoError(t, svc.AttachLayer(ctx, "m", usrLayer))

			e.guest.Silence("find-disk", true)
			e.guest.Silence("release-disk", true)
			first := e.inBackground(t, c.step, func() error { return c.first(svc) })
			plugs, finds := e.driver.Calls("attach"), e.guest.Calls("find-disk")
			second := inGo(func() error { return svc.AttachDisk(ctx, "m", rw("d2")) })
			third := inGo(func() error { return svc.AttachDisk(ctx, "m", rw("d3")) })
			require.Eventually(t, func() bool { return machine.LockUsers(svc, "m") == 3 }, patience, time.Millisecond)

			require.NoError(t, requireSoon(t, inGo(func() error { return svc.Stop(ctx, "m", 0) }), "the stop does not end"))
			require.ErrorIs(t, requireSoon(t, first, "the first call does not end"), machine.ErrFailed)
			// One that took its turn after the stop attached to a Stopped Machine.
			_ = requireSoon(t, second, "the second call does not end")
			_ = requireSoon(t, third, "the third call does not end")
			assert.Equal(t, plugs, e.driver.Calls("attach"), "nothing more is plugged")
			assert.Equal(t, finds, e.guest.Calls("find-disk"), "the guest is asked nothing more")
			e.requireStored(t, "m", machine.StateStopped)
		})
	}
}
