package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/telemetry"
)

// recordingTelemetry is telemetry whose spans spans holds and whose metrics
// reader collects.
func recordingTelemetry(t *testing.T) (*telemetry.Telemetry, *tracetest.SpanRecorder, *sdkmetric.ManualReader) {
	t.Helper()
	spans := tracetest.NewSpanRecorder()
	reader := sdkmetric.NewManualReader()
	return &telemetry.Telemetry{
		Meters:     sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)),
		Tracers:    sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)),
		Propagator: propagation.TraceContext{},
	}, spans, reader
}

// call serves one request to path, sent with the Host header host, through the
// node API's middleware over a mux that serves the port proxy and wake.
func call(t *testing.T, tel *telemetry.Telemetry, host, path string) {
	t.Helper()
	mux := http.NewServeMux()
	ok := func(http.ResponseWriter, *http.Request) {}
	mux.HandleFunc(nodeapi.CallPortProxy.Pattern, ok)
	mux.HandleFunc(nodeapi.CallWake.Method+" "+nodeapi.CallWake.Pattern, ok)
	r := httptest.NewRequest(http.MethodPost, path, nil)
	r.Host = host
	nodeAPIMiddleware(tel, ":7443")(mux).ServeHTTP(httptest.NewRecorder(), r)
}

func spanAttrs(s sdktrace.ReadOnlySpan) map[attribute.Key]attribute.Value {
	out := map[attribute.Key]attribute.Value{}
	for _, kv := range s.Attributes() {
		out[kv.Key] = kv.Value
	}
	return out
}

// A port proxy call's span carries its route as url.path, never the path the
// caller sent on to the guest; the control is a call to another route, which
// keeps its path.
func TestNodeAPIMiddleware_APortProxyCallsSpanCarriesItsRoute(t *testing.T) {
	tel, spans, _ := recordingTelemetry(t)
	call(t, tel, "node:7443", "/v1/namespaces/ns/sandboxes/ws/ports/8080/proxy/reset/token-abc?key=secret-query")
	call(t, tel, "node:7443", "/v1/namespaces/ns/sandboxes/ws/wake")

	ended := spans.Ended()
	require.Len(t, ended, 2)
	proxied := spanAttrs(ended[0])
	assert.Equal(t, "/v1/namespaces/{namespace}/sandboxes/{name}/ports/{port}/proxy/{path...}", proxied[urlPath].AsString())
	for k, v := range proxied {
		assert.NotContains(t, v.Emit(), "token-abc", "%s holds the proxied path", k)
		assert.NotContains(t, v.Emit(), "secret-query", "%s holds the query", k)
	}
	assert.Equal(t, "/v1/namespaces/ns/sandboxes/ws/wake", spanAttrs(ended[1])[urlPath].AsString(), "control: another route keeps its path")
}

// A port proxy handler that panics leaves its call's span with the route as
// url.path too, as the span ends with the path the caller sent otherwise.
func TestNodeAPIMiddleware_APanickingPortProxyCallsSpanCarriesItsRoute(t *testing.T) {
	tel, spans, _ := recordingTelemetry(t)
	mux := http.NewServeMux()
	mux.HandleFunc(nodeapi.CallPortProxy.Pattern, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	r := httptest.NewRequest(http.MethodPost, "/v1/namespaces/ns/sandboxes/ws/ports/8080/proxy/reset/token-abc", nil)
	assert.PanicsWithValue(t, http.ErrAbortHandler, func() {
		nodeAPIMiddleware(tel, ":7443")(mux).ServeHTTP(httptest.NewRecorder(), r)
	})

	ended := spans.Ended()
	require.Len(t, ended, 1)
	assert.Equal(t, "/v1/namespaces/{namespace}/sandboxes/{name}/ports/{port}/proxy/{path...}", spanAttrs(ended[0])[urlPath].AsString())
}

// The handler behind the middleware is served the query the span does not carry.
func TestNodeAPIMiddleware_TheHandlerIsServedTheQuery(t *testing.T) {
	tel, spans, _ := recordingTelemetry(t)
	mux := http.NewServeMux()
	var served string
	mux.HandleFunc(nodeapi.CallPortProxy.Pattern, func(_ http.ResponseWriter, r *http.Request) { served = r.URL.RawQuery })
	r := httptest.NewRequest(http.MethodGet, "/v1/namespaces/ns/sandboxes/ws/ports/8080/proxy/x?key=secret-query", nil)
	nodeAPIMiddleware(tel, ":7443")(mux).ServeHTTP(httptest.NewRecorder(), r)

	assert.Equal(t, "key=secret-query", served)
	ended := spans.Ended()
	require.Len(t, ended, 1)
	assert.NotContains(t, spanAttrs(ended[0]), attribute.Key("url.query"))
}

// The server of a node API call is the address it is served on, whatever Host
// header the caller sends, so the header makes no series of its own.
func TestNodeAPIMiddleware_TheServerIsTheServedAddressNotTheHostHeader(t *testing.T) {
	tel, spans, reader := recordingTelemetry(t)
	call(t, tel, "caller-chosen.example:1234", "/v1/namespaces/ns/sandboxes/ws/wake")
	call(t, tel, "another.example:9999", "/v1/namespaces/ns/sandboxes/ws/wake")

	for _, s := range spans.Ended() {
		attrs := spanAttrs(s)
		assert.Equal(t, "", attrs["server.address"].AsString())
		assert.Equal(t, int64(7443), attrs["server.port"].AsInt64())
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
				assert.False(t, p.Attributes.HasValue("server.address"), "the served address names no host")
				assert.False(t, p.Attributes.HasValue("server.port"), "server.port goes with server.address")
				assert.Equal(t, uint64(2), p.Count, "both calls are one series")
			}
		}
	}
	assert.Equal(t, 1, points)
}
