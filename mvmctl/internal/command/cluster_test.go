package command_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// suspend-node is given what mvmctl's release ships, or why it is not known,
// as in this test's build, which is of no release.
func TestClusterSuspendNode_IsGivenTheVMMsItsReleaseShips(t *testing.T) {
	mux := http.NewServeMux()
	answer := func(path, body string) {
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, body)
		})
	}
	answer("/api/v1/nodes/n1", `{"kind":"Node","apiVersion":"v1","metadata":{"name":"n1"},"spec":{"unschedulable":true}}`)
	answer("/api/v1/pods", `{"kind":"PodList","apiVersion":"v1","items":[]}`)
	answer("/apis/node.k8s.io/v1/runtimeclasses", `{"kind":"RuntimeClassList","apiVersion":"node.k8s.io/v1","items":[]}`)
	answer("/apis/agents.x-k8s.io/v1beta1/sandboxes", `{"kind":"SandboxList","apiVersion":"agents.x-k8s.io/v1beta1","items":[]}`)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	kubeconfig := filepath.Join(t.TempDir(), "config")
	require.NoError(t, os.WriteFile(kubeconfig, []byte(`{"apiVersion":"v1","kind":"Config","current-context":"c","clusters":[{"name":"c","cluster":{"server":"`+srv.URL+`"}}],"contexts":[{"name":"c","context":{"cluster":"c","user":""}}]}`), 0o600))

	out, err := run(t, "cluster", "suspend-node", "n1", "--kubeconfig", kubeconfig)
	require.NoError(t, err, out)
	assert.Contains(t, out, "cannot tell whether the VMs of node n1 are restored after an upgrade: this program was built from a checkout and is of no release")
}
