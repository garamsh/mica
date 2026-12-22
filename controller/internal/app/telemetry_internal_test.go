package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/garamsh/mica/lib/telemetry"
)

// The server of a webhook call is the webhook server's address, whatever Host
// header the caller sends, so the header makes no series of its own.
func TestInstrumentHook_TheServerIsTheWebhookServersAddressNotTheHostHeader(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	tel := &telemetry.Telemetry{
		Meters:     sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)),
		Tracers:    noop.NewTracerProvider(),
		Propagator: propagation.TraceContext{},
	}
	hook := instrumentHook(tel, "0.0.0.0:9443", "/validate-pod", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	for _, host := range []string{"caller-chosen.example:1234", "another.example:9999"} {
		r := httptest.NewRequest(http.MethodPost, "/validate-pod", nil)
		r.Host = host
		hook.ServeHTTP(httptest.NewRecorder(), r)
	}

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	points := 0
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "http.server.request.duration" {
				continue
			}
			for _, p := range m.Data.(metricdata.Histogram[float64]).DataPoints {
				points++
				address, _ := p.Attributes.Value("server.address")
				port, _ := p.Attributes.Value("server.port")
				assert.Equal(t, "0.0.0.0", address.AsString())
				assert.Equal(t, int64(9443), port.AsInt64())
				assert.Equal(t, uint64(2), p.Count, "both calls are one series")
			}
		}
	}
	assert.Equal(t, 1, points)
}
