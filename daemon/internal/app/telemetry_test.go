package app_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/app"
	"github.com/garamsh/mica/daemon/internal/instrument"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// catalogueRow is the start of a row of runtime-api.md §Telemetry's table: the instrument's
// OpenTelemetry name and the name of its Prometheus family.
var catalogueRow = regexp.MustCompile("^\\| `([^`]+)` \\| `([^`]+)` \\|")

// catalogue reads runtime-api.md §Telemetry's table, OpenTelemetry name to Prometheus name.
func catalogue(t *testing.T) map[string]string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "architecture", "runtime-api.md"))
	require.NoError(t, err)
	out := map[string]string{}
	in := false
	for l := range strings.SplitSeq(string(b), "\n") {
		switch {
		case l == "## Telemetry":
			in = true
		case in && strings.HasPrefix(l, "#"):
			in = false
		case in:
			if m := catalogueRow.FindStringSubmatch(l); m != nil {
				out[m[1]] = m[2]
			}
		}
	}
	require.NotEmpty(t, out, "runtime-api.md §Telemetry has no catalogue")
	return out
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return l.Addr().String()
}

// scrape reads the families the metrics address serves, name to their sample lines.
func scrape(t *testing.T, addr string) map[string][]string {
	t.Helper()
	var body string
	require.Eventually(t, func() bool {
		resp, err := http.Get("http://" + addr + "/metrics")
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		body = string(b)
		return err == nil && resp.StatusCode == http.StatusOK
	}, 5*time.Second, 20*time.Millisecond)
	out := map[string][]string{}
	for l := range strings.SplitSeq(body, "\n") {
		if name, ok := strings.CutPrefix(l, "# TYPE "); ok {
			out[strings.Fields(name)[0]] = nil
			continue
		}
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		for family := range out {
			if strings.HasPrefix(l, family) {
				out[family] = append(out[family], l)
			}
		}
	}
	return out
}

// owned reports whether a family is one the catalogue covers: the daemon's own, and the runtime
// API's calls. The Go runtime, process and target_info families are not catalogued.
func owned(family string) bool {
	return strings.HasPrefix(family, "mica_") || strings.HasPrefix(family, "rpc_")
}

// The families the metrics address serves after a call, a create and a start are exactly the ones
// runtime-api.md §Telemetry catalogues, and the catalogue names the daemon's own instruments.
func TestTelemetry_TheServedFamiliesAreTheCatalogue(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	cfg.MetricsAddress = freeAddr(t)
	n := start(t, cfg)
	n.app.Substitutes.Images.Provide(digest)
	renew(t, n, 1)
	_, err := n.client.CreateMachine(ctx, create("m"))
	require.NoError(t, err)
	_, err = n.client.StartMachine(ctx, &v1alpha2.StartMachineRequest{MachineId: "m"})
	require.NoError(t, err)

	cat := catalogue(t)
	assert.Contains(t, cat, instrument.MachineCount)
	assert.Contains(t, cat, instrument.DriverOperationDuration)
	got := scrape(t, cfg.MetricsAddress)
	var served []string
	for family := range got {
		if owned(family) {
			served = append(served, family)
		}
	}
	var catalogued []string
	for _, family := range cat {
		catalogued = append(catalogued, family)
	}
	slices.Sort(served)
	slices.Sort(catalogued)
	assert.Equal(t, catalogued, served)

	assert.Contains(t, got["mica_machine_count"], `mica_machine_count{mica_machine_state="Running",otel_scope_name="github.com/garamsh/mica/daemon",otel_scope_schema_url="",otel_scope_version=""} 1`)
	assert.Contains(t, got["mica_machine_count"], `mica_machine_count{mica_machine_state="Faulted",otel_scope_name="github.com/garamsh/mica/daemon",otel_scope_schema_url="",otel_scope_version=""} 0`)
	assert.True(t, slices.ContainsFunc(got["mica_driver_operation_duration_seconds"], func(l string) bool {
		return strings.Contains(l, `_count{`) && strings.Contains(l, `mica_driver_name="memory"`) && strings.Contains(l, `mica_driver_operation="boot"`)
	}), "no boot was measured: %v", got["mica_driver_operation_duration_seconds"])
	assert.True(t, slices.ContainsFunc(got["rpc_server_call_duration_seconds"], func(l string) bool {
		return strings.Contains(l, `_count{`) && strings.Contains(l, `StartMachine`)
	}), "no start was measured: %v", got["rpc_server_call_duration_seconds"])
}

// A configuration whose metrics address is not a host and a port is refused at load.
func TestTelemetry_AMetricsAddressIsAHostAndAPort(t *testing.T) {
	cfg := testConfig(t)
	cfg.MetricsAddress = "9464"
	_, err := app.New(cfg)
	require.ErrorContains(t, err, "metrics_address")
}
