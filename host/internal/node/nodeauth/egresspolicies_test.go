package nodeauth

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAPIServer_ListsEgressPoliciesOfEveryNamespacePageByPage(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /apis/sandbox.garam.sh/v1alpha1/egresspolicies", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "500", r.URL.Query().Get("limit"))
		if r.URL.Query().Get("continue") == "" {
			_, _ = io.WriteString(w, `{"metadata":{"continue":"page-2"},"items":[{"metadata":{"namespace":"team-a","name":"web"},"spec":{"hosts":["example.org"]}}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"metadata":{},"items":[{"metadata":{"namespace":"team-b","name":"models"},"spec":{"routes":["anthropic"]}}]}`)
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	api, err := NewAPIServer(srv.URL, writeFile(t, dir, "ca.crt", certPEM(srv.Certificate())), writeFile(t, dir, "token", []byte("node-token\n")), "micad")
	require.NoError(t, err)

	all, err := api.EgressPolicies(t.Context())
	require.NoError(t, err)
	require.Len(t, all, 2)
	assert.Equal(t, []string{"example.org"}, all[0].Spec.Hosts)
	assert.Equal(t, "team-b", all[1].Namespace)
	assert.Equal(t, []string{"anthropic"}, all[1].Spec.Routes)
}
