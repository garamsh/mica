package nodeauth

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAPIServer_ReadsTheTrustPolicyNamedDefault(t *testing.T) {
	answer := http.StatusOK
	mux := http.NewServeMux()
	mux.HandleFunc("GET /apis/sandbox.garam.sh/v1alpha1/trustpolicies/default", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(answer)
		_, _ = io.WriteString(w, `{"metadata":{"name":"default"},"spec":{"requireSignature":true}}`)
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	api, err := NewAPIServer(srv.URL, writeFile(t, dir, "ca.crt", certPEM(srv.Certificate())), writeFile(t, dir, "token", []byte("node-token\n")), "micad")
	require.NoError(t, err)

	spec, found, err := api.TrustPolicy(t.Context())
	require.NoError(t, err)
	assert.True(t, found)
	assert.True(t, spec.RequireSignature)

	answer = http.StatusNotFound
	_, found, err = api.TrustPolicy(t.Context())
	require.NoError(t, err, "a cluster without the policy or its CRD has none")
	assert.False(t, found)

	answer = http.StatusForbidden
	_, _, err = api.TrustPolicy(t.Context())
	assert.Error(t, err, "a refused read is not a missing policy")
}
