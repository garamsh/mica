package machine_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
)

func TestRestore_AsksNoGuestForItsDisks(t *testing.T) {
	e := attachedRunning(t)
	asked := e.guest.Calls("find-disk")
	svc := e.reopenedWith(t)
	assert.Equal(t, asked, e.guest.Calls("find-disk"))
	machine.FindRestored(context.Background(), svc)
	assert.Equal(t, asked+1, e.guest.Calls("find-disk"))
}

func TestFindRestored_ACallOnTheMachineWaitsForItsGuest(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name string
		call func(machine.Service) error
	}{
		{"attach a disk", func(s machine.Service) error { return s.AttachDisk(ctx, "m", rw("d2")) }},
		{"attach it again", func(s machine.Service) error { return s.AttachDisk(ctx, "m", rw("d")) }},
		{"attach a layer", func(s machine.Service) error { return s.AttachLayer(ctx, "m", usrLayer) }},
		{"detach the disk", func(s machine.Service) error { return s.DetachDisk(ctx, "m", "d") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnvWith(hotplugAndResize, machine.WithLayers(layerDir{}))
			e.guest.Layer("layer/"+usrLayer, usrUUID)
			for _, d := range []machine.DiskID{"d", "d2"} {
				e.disks.Provide(d)
			}
			e.inState(t, "m", machine.StateRunning)
			e.inState(t, "other", machine.StateRunning)
			require.NoError(t, e.svc.AttachDisk(ctx, "m", rw("d")))
			svc := e.reopenedWith(t, machine.WithLayers(layerDir{}))

			entered, letGo := e.guest.Hold("find-disk")
			svc.FindRestored(ctx)
			hot, finds, releases := e.driver.HotDisks("m"), e.guest.Calls("find-disk"), e.guest.Calls("release-disk")
			called := inGo(func() error { return c.call(svc) })
			<-entered
			require.Eventually(t, func() bool { return machine.LockUsers(svc, "m") == 2 }, patience, time.Millisecond)
			m, err := svc.Inspect(ctx, "m")
			require.NoError(t, err)
			assert.Equal(t, machine.StateRunning, m.State)
			require.NoError(t, svc.Stop(ctx, "other", 0), "another Machine's calls go on")
			select {
			case err := <-called:
				require.Fail(t, "the call did not wait", "%v", err)
			case <-time.After(20 * time.Millisecond):
			}
			assert.Equal(t, hot, e.driver.HotDisks("m"))
			assert.Equal(t, finds, e.guest.Calls("find-disk"))
			assert.Equal(t, releases, e.guest.Calls("release-disk"))

			letGo()
			require.NoError(t, requireSoon(t, called, "the call does not end"))
		})
	}
}

func TestFindRestored_GivesWayToAStop(t *testing.T) {
	ctx := context.Background()
	for _, grace := range []time.Duration{0, time.Second} {
		t.Run(fmt.Sprintf("with a grace of %s", grace), func(t *testing.T) {
			e := attachedRunning(t)
			svc := e.reopenedWith(t, machine.SettlingFor(2*patience))
			e.guest.Silence("find-disk", true)
			before := e.guest.Calls("find-disk")
			svc.FindRestored(ctx)
			require.Eventually(t, func() bool { return e.guest.Calls("find-disk") > before }, patience, time.Millisecond)
			require.NoError(t, requireSoon(t, inGo(func() error { return svc.Stop(ctx, "m", grace) }), "the stop does not end"))
			m, err := svc.Inspect(ctx, "m")
			require.NoError(t, err)
			assert.Equal(t, machine.StateStopped, m.State, m.FailureReason)
			assert.Equal(t, []machine.DiskAttachment{rw("d")}, m.Disks)
			assert.NotContains(t, e.events.States("m"), machine.StateFaulted)

			machine.FindRestored(ctx, svc)
			assert.Equal(t, before+1, e.guest.Calls("find-disk"), "the guest of a Stopped Machine is not asked")
			e.guest.Silence("find-disk", false)
			require.NoError(t, svc.Start(ctx, "m"))
			assert.True(t, e.guest.DiskFound("m", "d"))
		})
	}
}

func TestFindRestored_WhatIsNoAnswerOfTheGuestFaultsNothing(t *testing.T) {
	unreached := fmt.Errorf("dial: %w", machine.ErrGuestUnreachable)

	t.Run("micad ends", func(t *testing.T) {
		e := attachedRunning(t)
		svc := e.reopenedWith(t)
		e.guest.Silence("find-disk", true)
		before := e.guest.Calls("find-disk")
		ctx, cancel := context.WithCancel(context.Background())
		found := make(chan error, 1)
		go func() { machine.FindRestored(ctx, svc); found <- nil }()
		require.Eventually(t, func() bool { return e.guest.Calls("find-disk") > before }, patience, time.Millisecond)
		cancel()
		require.NoError(t, requireSoon(t, found, "it does not end with its context"))
		e.requireStored(t, "m", machine.StateRunning)
	})

	t.Run("the VMM ended", func(t *testing.T) {
		ctx := context.Background()
		e := attachedRunning(t)
		svc := e.reopenedWith(t)
		require.NoError(t, e.sup.Terminate(ctx, "m"))
		e.guest.FailAt("find-disk", unreached)
		machine.FindRestored(ctx, svc)
		e.requireStored(t, "m", machine.StateRunning)
		machine.ObserveEnds(ctx, svc)
		e.requireStored(t, "m", machine.StateStopped)
	})

	t.Run("it is reached a while later", func(t *testing.T) {
		ctx := context.Background()
		e := attachedRunning(t)
		require.NoError(t, e.guest.ReleaseDisk(ctx, "m", "d"))
		svc := e.reopenedWith(t)
		e.guest.FailAt("find-disk", unreached)
		before := e.guest.Calls("find-disk")
		svc.FindRestored(ctx)
		require.Eventually(t, func() bool { return e.guest.Calls("find-disk") > before }, patience, time.Millisecond)
		e.guest.Heal("find-disk")
		require.Eventually(t, func() bool { return e.guest.DiskFound("m", "d") }, patience, time.Millisecond)
		machine.FindRestored(ctx, svc)
		e.requireStored(t, "m", machine.StateRunning)
	})
}

// The memory is asked for after the disks, under the same turn.
func TestFindRestored_TheSharedMemoryGivesWayToAStop(t *testing.T) {
	ctx := context.Background()
	e, shared := sharingEnv()
	e.inState(t, "m", machine.StateRunning)
	require.NoError(t, e.svc.AttachSharedMemory(ctx, "m", sharedBytes))
	svc := e.reopenedWith(t, machine.WithSharedMemory(shared), machine.AskingAboutSharedMemoryFor(time.Hour))
	e.guest.Silence("find-shared-memory", true)
	before := e.guest.Calls("find-shared-memory")
	svc.FindRestored(ctx)
	require.Eventually(t, func() bool { return e.guest.Calls("find-shared-memory") > before }, patience, time.Millisecond)
	require.NoError(t, requireSoon(t, inGo(func() error { return svc.Stop(ctx, "m", 0) }), "the stop does not end"))
	m, err := svc.Inspect(ctx, "m")
	require.NoError(t, err)
	assert.Equal(t, machine.StateStopped, m.State, m.FailureReason)
}
