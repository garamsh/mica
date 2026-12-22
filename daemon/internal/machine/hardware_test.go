package machine_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// A Driver that does not report nested virtualization refuses a start asking for it and records
// nothing; one that does gives it, keeps it across a plain start, and a Running Machine refuses
// other hardware.
func TestStartWithHardware(t *testing.T) {
	ctx := context.Background()
	nested := machine.Hardware{NestedVirtualization: true}

	e := newEnv(hotplugAndResize...)
	e.created(t, "m")
	requireKind(t, e.svc.StartWithHardware(ctx, "m", nil, nested), machine.ErrUnsupported)
	m, err := e.svc.Inspect(ctx, "m")
	require.NoError(t, err)
	assert.Equal(t, machine.StateCreated, m.State)
	assert.Equal(t, machine.Hardware{}, m.Hardware)

	e = newEnv(append(hotplugAndResize, machine.CapabilityNestedVirtualization)...)
	e.created(t, "m")
	require.NoError(t, e.svc.StartWithHardware(ctx, "m", nil, nested))
	requireKind(t, e.svc.StartWithHardware(ctx, "m", nil, machine.Hardware{}), machine.ErrPreconditionFailed)
	require.NoError(t, e.svc.Stop(ctx, "m", 0))
	require.NoError(t, e.svc.Start(ctx, "m"))
	m, err = e.svc.Inspect(ctx, "m")
	require.NoError(t, err)
	assert.Equal(t, nested, m.Hardware, "a plain start keeps the hardware")
	assert.Equal(t, nested, e.driver.BootedWith("m").Hardware, "the Driver was booted with it")
}
