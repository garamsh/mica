package instrument_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/garamsh/mvmd/daemon/internal/instrument"
	"github.com/garamsh/mvmd/daemon/internal/machine"
	"github.com/garamsh/mvmd/daemon/internal/machine/memory"
)

func meter(t *testing.T) (*sdkmetric.ManualReader, *sdkmetric.MeterProvider) {
	t.Helper()
	r := sdkmetric.NewManualReader()
	return r, sdkmetric.NewMeterProvider(sdkmetric.WithReader(r))
}

func collect(t *testing.T, r *sdkmetric.ManualReader, name string) (metricdata.Metrics, bool) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, r.Collect(context.Background(), &rm))
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == name {
				return m, true
			}
		}
	}
	return metricdata.Metrics{}, false
}

type lister struct {
	machines []machine.Machine
	err      error
}

func (l lister) List(context.Context) ([]machine.Machine, error) { return l.machines, l.err }

func TestMachines_CountsEveryStateEachCollection(t *testing.T) {
	r, mp := meter(t)
	require.NoError(t, instrument.Machines(mp.Meter(instrument.Scope), lister{machines: []machine.Machine{
		{ID: "a", State: machine.StateRunning}, {ID: "b", State: machine.StateRunning}, {ID: "c", State: machine.StatePaused},
	}}))
	m, ok := collect(t, r, instrument.MachineCount)
	require.True(t, ok)
	assert.Equal(t, "{machine}", m.Unit)
	got := map[string]int64{}
	for _, p := range m.Data.(metricdata.Sum[int64]).DataPoints {
		v, _ := p.Attributes.Value(instrument.MachineState)
		got[v.AsString()] = p.Value
	}
	assert.Equal(t, map[string]int64{"Created": 0, "Running": 2, "Paused": 1, "Stopped": 0, "Faulted": 0}, got)
}

func TestMachines_AFailedListingReportsNothing(t *testing.T) {
	r, mp := meter(t)
	require.NoError(t, instrument.Machines(mp.Meter(instrument.Scope), lister{err: errors.New("database closed")}))
	var rm metricdata.ResourceMetrics
	require.ErrorContains(t, r.Collect(context.Background(), &rm), "database closed")
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			assert.NotEqual(t, instrument.MachineCount, m.Name)
		}
	}
}

// failing is a Driver whose Pause fails with err and whose Resume succeeds.
type failing struct {
	machine.Driver
	err error
}

func (f failing) Pause(context.Context, machine.MachineID) error  { return f.err }
func (f failing) Resume(context.Context, machine.MachineID) error { return nil }

func TestDriver_RecordsEachOperationAndItsErrorType(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"a deadline that passed", context.DeadlineExceeded, "timeout"},
		{"a context that ended", context.Canceled, "canceled"},
		{"any other error", errors.New("vmm gone"), "_OTHER"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, mp := meter(t)
			d, err := instrument.Driver(failing{Driver: memory.NewDriver(machine.DriverInfo{Name: "memory"}), err: tc.err}, mp.Meter(instrument.Scope))
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			require.ErrorIs(t, d.Pause(ctx, "m"), tc.err)
			require.NoError(t, d.Resume(context.Background(), "m"))

			m, ok := collect(t, r, instrument.DriverOperationDuration)
			require.True(t, ok)
			assert.Equal(t, "s", m.Unit)
			got := map[string]attribute.Set{}
			for _, p := range m.Data.(metricdata.Histogram[float64]).DataPoints {
				op, _ := p.Attributes.Value(instrument.DriverOperation)
				got[op.AsString()] = p.Attributes
				assert.Equal(t, uint64(1), p.Count)
			}
			require.Len(t, got, 2)
			assert.Equal(t, attribute.NewSet(instrument.DriverName.String("memory"), instrument.DriverOperation.String("pause"), instrument.ErrorType.String(tc.want)), got["pause"])
			assert.Equal(t, attribute.NewSet(instrument.DriverName.String("memory"), instrument.DriverOperation.String("resume")), got["resume"])
		})
	}
}
