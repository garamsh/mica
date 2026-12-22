package app

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/garamsh/mica/daemon/internal/instrument"
	"github.com/garamsh/mica/daemon/internal/machine"
	machinememory "github.com/garamsh/mica/daemon/internal/machine/memory"
)

// operations collects the mica.driver.operation values r recorded.
func operations(t *testing.T, r *sdkmetric.ManualReader) []string {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, r.Collect(context.Background(), &rm))
	var ops []string
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != instrument.DriverOperationDuration {
				continue
			}
			for _, p := range m.Data.(metricdata.Histogram[float64]).DataPoints {
				op, _ := p.Attributes.Value(instrument.DriverOperation)
				ops = append(ops, op.AsString())
			}
		}
	}
	return ops
}

// The Guest Agent channel of a real Driver connects through the measured
// Driver, so each connection it opens is recorded as guest_conn; the control
// is a Guest given, as the memory one is, which is kept as it is.
func TestMeasured_TheGuestAgentChannelConnectsThroughTheMeasuredDriver(t *testing.T) {
	r := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(r)).Meter(instrument.Scope)
	_, guest, err := measured(machinememory.NewDriver(machine.DriverInfo{Name: "memory"}), nil, meter)
	require.NoError(t, err)

	require.Error(t, guest.Health(context.Background(), "absent"), "no Machine answers")
	assert.Contains(t, operations(t, r), "guest_conn")

	given := machinememory.NewGuest(0)
	_, kept, err := measured(machinememory.NewDriver(machine.DriverInfo{Name: "memory"}), given, meter)
	require.NoError(t, err)
	assert.Same(t, given, kept)
}
