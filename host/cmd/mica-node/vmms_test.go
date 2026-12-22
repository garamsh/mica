package main

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/host/internal/node/nodeauth"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// lightRuntime is a micad that answers its Driver alone.
type lightRuntime struct{ v1alpha2.RuntimeServiceClient }

func (lightRuntime) GetRuntimeInfo(context.Context, *v1alpha2.GetRuntimeInfoRequest, ...grpc.CallOption) (*v1alpha2.GetRuntimeInfoResponse, error) {
	return &v1alpha2.GetRuntimeInfoResponse{Drivers: []*v1alpha2.DriverInfo{{Driver: &v1alpha2.Driver{Name: "firecracker", Version: "1.17.0"}}}}, nil
}

// The node agent writes its handlers' VMMs on its Node once it runs, and
// writes nothing where no Node is named.
func TestStartVMMReporter_WritesTheHandlersVMMsOnTheNode(t *testing.T) {
	type write struct{ path, value string }
	wrote := make(chan write, 8)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Metadata struct{ Annotations map[string]string }
		}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		wrote <- write{r.Method + " " + r.URL.Path, body.Metadata.Annotations["mica.garam.sh/vmms"]}
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(srv.Close)
	ca, token := filepath.Join(t.TempDir(), "ca.crt"), filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600))
	require.NoError(t, os.WriteFile(token, []byte("t"), 0o600))
	api, err := nodeauth.NewAPIServer(srv.URL, ca, token, "micad")
	require.NoError(t, err)
	runtimes := node.Runtimes{"mica-light": lightRuntime{}}

	startVMMReporter(t.Context(), runtimes, api, "", slog.New(slog.DiscardHandler))
	startVMMReporter(t.Context(), runtimes, nil, "node-0", slog.New(slog.DiscardHandler))
	startVMMReporter(t.Context(), runtimes, api, "node-1", slog.New(slog.DiscardHandler))
	select {
	case w := <-wrote:
		assert.Equal(t, "PATCH /api/v1/nodes/node-1/status", w.path)
		assert.JSONEq(t, `{"release":"","handlers":{"mica-light":{"name":"firecracker","version":"1.17.0"}}}`, w.value)
	case <-time.After(10 * time.Second):
		t.Fatal("nothing was written on the Node")
	}
}
