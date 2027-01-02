package machine_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
)

const heldContainer = "web"

// containerCalls are the calls that have the guest act on a container, each with
// what the container is before it.
var containerCalls = []struct {
	name, step string
	before     func(*testing.T, *env)
	call       func(machine.Service) error
}{
	{
		"create", "create-container", nil,
		func(s machine.Service) error {
			return s.CreateContainer(context.Background(), "p", "req", machine.ContainerSpec{Name: heldContainer, KubernetesName: heldContainer, Image: image})
		},
	},
	{
		"start", "start-container",
		func(t *testing.T, e *env) { e.createContainer(t, "p", heldContainer) },
		func(s machine.Service) error { return s.StartContainer(context.Background(), "p", heldContainer) },
	},
	{
		"make again", "create-container", cutShort,
		func(s machine.Service) error { return s.StartContainer(context.Background(), "p", heldContainer) },
	},
	{
		"start again", "start-container", cutShort,
		func(s machine.Service) error { return s.StartContainer(context.Background(), "p", heldContainer) },
	},
	{
		"stop", "stop-container", runningContainer,
		func(s machine.Service) error {
			return s.StopContainer(context.Background(), "p", heldContainer, 0, time.Minute)
		},
	},
	{
		"kill what an exited one left", "stop-container",
		func(t *testing.T, e *env) {
			runningContainer(t, e)
			require.NoError(t, e.svc.StopContainer(context.Background(), "p", heldContainer, 0, 0))
		},
		func(s machine.Service) error {
			return s.StopContainer(context.Background(), "p", heldContainer, 9, 0)
		},
	},
	{
		"delete", "delete-container",
		func(t *testing.T, e *env) { e.createContainer(t, "p", heldContainer) },
		func(s machine.Service) error { return s.DeleteContainer(context.Background(), "p", heldContainer) },
	},
}

func runningContainer(t *testing.T, e *env) {
	e.createContainer(t, "p", heldContainer)
	require.NoError(t, e.svc.StartContainer(context.Background(), "p", heldContainer))
}

// cutShort leaves a container whose Machine ended under it and runs again.
func cutShort(t *testing.T, e *env) {
	runningContainer(t, e)
	require.NoError(t, e.svc.Stop(context.Background(), "p", 0))
	require.NoError(t, e.svc.Start(context.Background(), "p"))
}

func TestGuestContainer_ACallGivesWayToAStop(t *testing.T) {
	ctx := context.Background()
	for _, c := range containerCalls {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(podCaps...)
			e.podRunning(t, "p", podSpec())
			if c.before != nil {
				c.before(t, e)
			}

			e.guest.Silence(c.step, true)
			called := e.inBackground(t, c.step, func() error { return c.call(e.svc) })
			require.NoError(t, requireSoon(t, inGo(func() error { return e.svc.Stop(ctx, "p", 0) }), "the stop does not end"))
			err := <-called
			require.ErrorIs(t, err, machine.ErrFailed)
			require.ErrorContains(t, err, "a stop of the Machine waits")
			e.requireState(t, "p", machine.StateStopped)

			e.guest.Silence(c.step, false)
			require.NoError(t, e.svc.Start(ctx, "p"))
			requireUsable(t, e)
		})
	}
}

// requireUsable takes the container of a Machine that ran again to its end,
// making it first where the call that gave way was to make it.
func requireUsable(t *testing.T, e *env) {
	t.Helper()
	ctx := context.Background()
	m := e.requireState(t, "p", machine.StateRunning)
	if len(m.Containers) == 0 {
		e.createContainer(t, "p", heldContainer)
		require.NoError(t, e.svc.StartContainer(ctx, "p", heldContainer))
		require.Equal(t, machine.ContainerRunning, e.containerOf(t, "p", heldContainer).State)
		require.NoError(t, e.svc.StopContainer(ctx, "p", heldContainer, 0, 0))
	}
	require.NoError(t, e.svc.DeleteContainer(ctx, "p", heldContainer))
	assert.Empty(t, e.requireState(t, "p", machine.StateRunning).Containers)
}

// A guest that takes long over a container has the whole of the call.
func TestGuestContainer_ACallWaitsForAGuestThatTakesLong(t *testing.T) {
	const answer = 20 * time.Millisecond
	for _, c := range containerCalls {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(podCaps...)
			e.podRunning(t, "p", podSpec())
			if c.before != nil {
				c.before(t, e)
			}
			svc := e.reopenedWith(t, machine.AskingAboutDisksFor(answer), machine.AskingAboutContainersFor(answer), machine.AskingAboutPluginsFor(answer))
			e.guest.Silence(c.step, true)
			called := e.inBackground(t, c.step, func() error { return c.call(svc) })
			select {
			case err := <-called:
				require.Fail(t, "the call did not wait for the guest", "%v", err)
			case <-time.After(5 * answer):
			}
			require.NoError(t, requireSoon(t, inGo(func() error { return svc.Stop(context.Background(), "p", 0) }), "the stop does not end"))
			require.Error(t, <-called)
		})
	}
}

func TestApplyPlugins_HasABoundOfItsOwnAndARepeatConverges(t *testing.T) {
	ctx := context.Background()
	e := newEnvWith(hotplugAndResize, machine.WithLayers(layerDir{}))
	e.guest.Layer("layer/"+usrLayer, usrUUID)
	e.inState(t, "m", machine.StateRunning)
	svc := e.reopenedWith(t, machine.WithLayers(layerDir{}), machine.AskingAboutPluginsFor(50*time.Millisecond))
	require.NoError(t, svc.AttachLayer(ctx, "m", usrLayer))
	apply := func() error {
		_, err := svc.ApplyPlugins(ctx, "m", plugin(""))
		return err
	}

	e.guest.Silence("apply-plugins", true)
	require.ErrorIs(t, requireSoon(t, e.inBackground(t, "apply-plugins", apply), "the call does not end"), machine.ErrFailed)
	e.guest.Silence("apply-plugins", false)
	require.NoError(t, apply())
}
