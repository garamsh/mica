package nodeauth

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/lib/workspaceapi"
)

func newTestAPIServer(t *testing.T, mux *http.ServeMux) *APIServer {
	t.Helper()
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	api, err := NewAPIServer(srv.URL, writeFile(t, dir, "ca.crt", certPEM(srv.Certificate())), writeFile(t, dir, "token", []byte("node-token\n")), "mica")
	require.NoError(t, err)
	return api
}

func TestAPIServer_ListsModelProvidersPageByPage(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /apis/sandbox.garam.sh/v1alpha1/modelproviders", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "500", r.URL.Query().Get("limit"))
		if r.URL.Query().Get("continue") == "" {
			_, _ = io.WriteString(w, `{"metadata":{"continue":"page-2"},"items":[{"metadata":{"name":"anthropic"},"spec":{"host":"api.anthropic.com","secretRef":{"name":"keys","key":"anthropic"}}}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"metadata":{},"items":[{"metadata":{"name":"openai"},"spec":{"host":"api.openai.com"}}]}`)
	})
	all, err := newTestAPIServer(t, mux).ModelProviders(t.Context())
	require.NoError(t, err)
	require.Len(t, all, 2)
	assert.Equal(t, workspaceapi.ModelProviderSecretRef{Name: "keys", Key: "anthropic"}, all[0].Spec.SecretRef)
	assert.Equal(t, "api.openai.com", all[1].Spec.Host)
}

func TestAPIServer_ReadsASecretAndAnswersErrSecretNotFoundForOneItLacks(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/namespaces/sluice/secrets/keys", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"metadata":{"name":"keys","resourceVersion":"7"},"data":{"anthropic":"c2stYW50"}}`)
	})
	mux.HandleFunc("GET /api/v1/namespaces/sluice/secrets/absent", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"kind":"Status","code":404}`, http.StatusNotFound)
	})
	api := newTestAPIServer(t, mux)
	s, err := api.Secret(t.Context(), "sluice", "keys")
	require.NoError(t, err)
	assert.Equal(t, node.Secret{ResourceVersion: "7", Data: map[string][]byte{"anthropic": []byte("sk-ant")}}, s)
	_, err = api.Secret(t.Context(), "sluice", "absent")
	assert.ErrorIs(t, err, node.ErrSecretNotFound)
}

func TestAPIServer_SetsAModelProvidersStatusAgainstItsVersion(t *testing.T) {
	var got struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
		Status workspaceapi.ModelProviderStatus `json:"status"`
	}
	mux := http.NewServeMux()
	mux.HandleFunc("PATCH /apis/sandbox.garam.sh/v1alpha1/modelproviders/anthropic/status", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "application/merge-patch+json", r.Header.Get("Content-Type"))
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		_, _ = io.WriteString(w, `{"metadata":{"name":"anthropic","resourceVersion":"8"}}`)
	})
	provider := &workspaceapi.ModelProvider{ObjectMeta: metav1.ObjectMeta{Name: "anthropic", ResourceVersion: "7"}}
	provider.Status.Conditions = []metav1.Condition{{Type: workspaceapi.ConditionModelProviderReady, Status: metav1.ConditionFalse, Reason: workspaceapi.ReasonKeyMissing, Message: "m"}}
	require.NoError(t, newTestAPIServer(t, mux).SetModelProviderStatus(t.Context(), provider))
	assert.Equal(t, "7", got.Metadata.ResourceVersion)
	require.Len(t, got.Status.Conditions, 1)
	assert.Equal(t, workspaceapi.ReasonKeyMissing, got.Status.Conditions[0].Reason)
}
