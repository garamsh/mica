package nodeauth

import (
	"context"
	"fmt"
	"net/http"
	"net/url"

	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/lib/workspaceapi"
)

var _ node.ModelProviderStore = (*APIServer)(nil)

// modelProviderPageSize is how many ModelProviders one list call asks for.
const modelProviderPageSize = 500

func modelProvidersPath() string {
	return "/apis/" + workspaceapi.GroupVersion.Group + "/" + workspaceapi.GroupVersion.Version + "/modelproviders"
}

// ModelProviders lists the cluster's ModelProviders, page by page.
func (a *APIServer) ModelProviders(ctx context.Context) ([]workspaceapi.ModelProvider, error) {
	var all []workspaceapi.ModelProvider
	next := ""
	for {
		q := url.Values{"limit": {fmt.Sprint(modelProviderPageSize)}}
		if next != "" {
			q.Set("continue", next)
		}
		var page workspaceapi.ModelProviderList
		if err := a.call(ctx, http.MethodGet, modelProvidersPath()+"?"+q.Encode(), "", nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if page.Continue == "" {
			return all, nil
		}
		next = page.Continue
	}
}

// SetModelProviderStatus replaces a ModelProvider's status by a merge patch of its status
// subresource made against its resource version.
func (a *APIServer) SetModelProviderStatus(ctx context.Context, p *workspaceapi.ModelProvider) error {
	type metadata struct {
		ResourceVersion string `json:"resourceVersion"`
	}
	patch := struct {
		Metadata metadata                         `json:"metadata"`
		Status   workspaceapi.ModelProviderStatus `json:"status"`
	}{metadata{ResourceVersion: p.ResourceVersion}, p.Status}
	var out workspaceapi.ModelProvider
	return a.call(ctx, http.MethodPatch, modelProvidersPath()+"/"+url.PathEscape(p.Name)+"/status", mergePatch, patch, &out)
}

// Secret reads a Secret's data and resource version.
func (a *APIServer) Secret(ctx context.Context, namespace, name string) (node.Secret, error) {
	var s corev1.Secret
	path := "/api/v1/namespaces/" + url.PathEscape(namespace) + "/secrets/" + url.PathEscape(name)
	if err := a.call(ctx, http.MethodGet, path, "", nil, &s); err != nil {
		return node.Secret{}, translate(err, node.ErrSecretNotFound)
	}
	return node.Secret{ResourceVersion: s.ResourceVersion, Data: s.Data}, nil
}
