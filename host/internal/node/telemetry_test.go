package node

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// collected reads reader's instruments: SandboxCount by state, and the count of each histogram's
// measurements by their attributes.
func collected(t *testing.T, reader *sdkmetric.ManualReader) (map[string]int64, map[string]map[attribute.Set]uint64) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	counts := map[string]int64{}
	histograms := map[string]map[attribute.Set]uint64{}
	for _, sm := range rm.ScopeMetrics {
		require.Equal(t, TelemetryScope, sm.Scope.Name)
		for _, m := range sm.Metrics {
			switch data := m.Data.(type) {
			case metricdata.Sum[int64]:
				if m.Name != SandboxCount {
					continue
				}
				for _, p := range data.DataPoints {
					state, _ := p.Attributes.Value(SandboxState)
					counts[state.AsString()] = p.Value
				}
			case metricdata.Histogram[float64]:
				histograms[m.Name] = map[attribute.Set]uint64{}
				for _, p := range data.DataPoints {
					histograms[m.Name][p.Attributes] = p.Count
				}
			}
		}
	}
	return counts, histograms
}

// A pause, a move to the node's disk and a wake from it are counted by state, and each is
// measured: the move at the depth it moved to, the wake at the depth it woke from.
func TestInstrument_CountsAndMeasuresAPauseAndAWakeFromTheDisk(t *testing.T) {
	srv, _, _, shim := newNodeAPIWith(t, cleanPods())
	reader := sdkmetric.NewManualReader()
	require.NoError(t, shim.Instrument(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter(TelemetryScope)))

	counts, _ := collected(t, reader)
	assert.Equal(t, map[string]int64{stateCreated: 0, stateRunning: 1, ReasonPaused: 0, ReasonNodeSnapshot: 0, stateStopped: 0}, counts)

	require.Equal(t, http.StatusOK, call(t, srv, "alice", sandboxPath+"/pause", "").StatusCode)
	counts, histograms := collected(t, reader)
	assert.Equal(t, int64(1), counts[ReasonPaused])
	assert.Equal(t, int64(0), counts[stateRunning])
	assert.Equal(t, uint64(1), histograms[PauseDuration][*attribute.EmptySet()])

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := shim.sleepToDisk(canceled, "pod-1", "test")
	require.Error(t, err)
	_, histograms = collected(t, reader)
	assert.Equal(t, map[attribute.Set]uint64{
		attribute.NewSet(SleepDepth.String(ReasonNodeSnapshot), ErrorType.String("canceled")): 1,
	}, histograms[SleepDuration], "a failed move carries error.type")

	_, err = shim.sleepToDisk(t.Context(), "pod-1", "test")
	require.NoError(t, err)
	counts, histograms = collected(t, reader)
	assert.Equal(t, int64(1), counts[ReasonNodeSnapshot])
	assert.Equal(t, int64(0), counts[ReasonPaused])
	assert.Equal(t, uint64(1), histograms[SleepDuration][attribute.NewSet(SleepDepth.String(ReasonNodeSnapshot))])

	_, err = shim.sleepToDisk(t.Context(), "pod-1", "test")
	require.ErrorIs(t, err, errNotAsleep)
	_, histograms = collected(t, reader)
	assert.Len(t, histograms[SleepDuration], 2, "a VM already on the disk is no move")
	assert.Equal(t, uint64(1), histograms[SleepDuration][attribute.NewSet(SleepDepth.String(ReasonNodeSnapshot))], "a VM already on the disk is no move")

	require.Equal(t, http.StatusOK, call(t, srv, "alice", sandboxPath+"/wake", "").StatusCode)
	counts, histograms = collected(t, reader)
	assert.Equal(t, int64(1), counts[stateRunning])
	assert.Equal(t, map[attribute.Set]uint64{attribute.NewSet(SleepDepth.String(ReasonNodeSnapshot)): 1}, histograms[WakeDuration])

	require.Equal(t, http.StatusOK, call(t, srv, "alice", sandboxPath+"/wake", "").StatusCode)
	_, histograms = collected(t, reader)
	assert.Equal(t, map[attribute.Set]uint64{attribute.NewSet(SleepDepth.String(ReasonNodeSnapshot)): 1}, histograms[WakeDuration], "a VM found running is no wake")
}

func TestErrorType(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"a deadline", fmt.Errorf("resume: %w", context.DeadlineExceeded), "timeout"},
		{"micad's deadline status", &runtimeCallError{"resume", status.Error(codes.DeadlineExceeded, "deadline")}, "timeout"},
		{"a canceled context", context.Canceled, "canceled"},
		{"micad's canceled status", &runtimeCallError{"pause", status.Error(codes.Canceled, "canceled")}, "canceled"},
		{"another error", errors.New("disk full"), "_OTHER"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, errorType(tt.err))
		})
	}
}
