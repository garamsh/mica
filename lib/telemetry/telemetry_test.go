package telemetry_test

import (
	"context"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/telemetry"
)

func families(t *testing.T, reg *prometheus.Registry) map[string]string {
	t.Helper()
	got, err := reg.Gather()
	require.NoError(t, err)
	out := map[string]string{}
	for _, f := range got {
		out[f.GetName()] = f.GetType().String()
	}
	return out
}

func newTelemetry(t *testing.T, reg *prometheus.Registry) *telemetry.Telemetry {
	t.Helper()
	tel, err := telemetry.New(context.Background(), telemetry.Config{Service: "mvmd-test", Version: "1.2.3", Registry: reg})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, tel.Shutdown(context.Background())) })
	return tel
}

func TestNew_ExposesTheMetersInstrumentsInTheRegistry(t *testing.T) {
	t.Setenv(telemetry.MetricsExporter, "")
	reg := prometheus.NewRegistry()
	tel := newTelemetry(t, reg)
	calls, err := tel.Meters.Meter("test").Int64Counter("mvmd.test.calls")
	require.NoError(t, err)
	calls.Add(context.Background(), 2)

	got := families(t, reg)
	assert.Equal(t, "COUNTER", got["mvmd_test_calls_total"])
	assert.Equal(t, "GAUGE", got["target_info"])

	gathered, err := reg.Gather()
	require.NoError(t, err)
	for _, f := range gathered {
		if f.GetName() != "target_info" {
			continue
		}
		labels := map[string]string{}
		for _, l := range f.GetMetric()[0].GetLabel() {
			labels[l.GetName()] = l.GetValue()
		}
		assert.Equal(t, "mvmd-test", labels["service_name"])
		assert.Equal(t, "1.2.3", labels["service_version"])
	}
}

func TestNew_RecordsNoSpanUnlessAnExporterIsNamed(t *testing.T) {
	t.Setenv(telemetry.TracesExporter, "")
	tel := newTelemetry(t, prometheus.NewRegistry())
	_, span := tel.Tracers.Tracer("test").Start(context.Background(), "op")
	assert.False(t, span.IsRecording())
	span.End()

	t.Setenv(telemetry.TracesExporter, "none")
	tel = newTelemetry(t, prometheus.NewRegistry())
	_, span = tel.Tracers.Tracer("test").Start(context.Background(), "op")
	assert.False(t, span.IsRecording())
	span.End()
}

func TestNew_RecordsSpansForANamedExporter(t *testing.T) {
	t.Setenv(telemetry.TracesExporter, "console")
	tel := newTelemetry(t, prometheus.NewRegistry())
	_, span := tel.Tracers.Tracer("test").Start(context.Background(), "op")
	assert.True(t, span.IsRecording())
	span.End()
}

func TestNew_Refuses(t *testing.T) {
	t.Setenv(telemetry.MetricsExporter, "prometheus")
	_, err := telemetry.New(context.Background(), telemetry.Config{Service: "s", Registry: prometheus.NewRegistry()})
	require.ErrorIs(t, err, telemetry.ErrPrometheusExporter)

	t.Setenv(telemetry.MetricsExporter, "")
	_, err = telemetry.New(context.Background(), telemetry.Config{Registry: prometheus.NewRegistry()})
	require.Error(t, err)
	_, err = telemetry.New(context.Background(), telemetry.Config{Service: "s"})
	require.Error(t, err)
}

func TestNewTracing_RecordsSpansAsNewDoesAndNoMetric(t *testing.T) {
	t.Setenv(telemetry.MetricsExporter, "console")
	t.Setenv(telemetry.TracesExporter, "")
	tel, err := telemetry.NewTracing(context.Background(), "shim-test", "")
	require.NoError(t, err)
	_, span := tel.Tracers.Tracer("test").Start(context.Background(), "op")
	assert.False(t, span.IsRecording())
	span.End()
	calls, err := tel.Meters.Meter("test").Int64Counter("mvmd.test.calls")
	require.NoError(t, err)
	assert.False(t, calls.Enabled(context.Background()))
	require.NoError(t, tel.Shutdown(context.Background()))

	t.Setenv(telemetry.TracesExporter, "console")
	tel, err = telemetry.NewTracing(context.Background(), "shim-test", "")
	require.NoError(t, err)
	_, span = tel.Tracers.Tracer("test").Start(context.Background(), "op")
	assert.True(t, span.IsRecording())
	span.End()
	require.NoError(t, tel.Shutdown(context.Background()))

	_, err = telemetry.NewTracing(context.Background(), "", "")
	require.Error(t, err)
}
