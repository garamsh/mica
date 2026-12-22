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

var _ node.EgressRouteStore = (*APIServer)(nil)

// egressRoutePageSize is how many EgressRoutes one list call asks for.
const egressRoutePageSize = 500

func egressRoutesPath() string {
	return "/apis/" + workspaceapi.GroupVersion.Group + "/" + workspaceapi.GroupVersion.Version + "/egressroutes"
}

// EgressRoutes lists the cluster's EgressRoutes, page by page.
func (a *APIServer) EgressRoutes(ctx context.Context) ([]workspaceapi.EgressRoute, error) {
	var all []workspaceapi.EgressRoute
	next := ""
	for {
		q := url.Values{"limit": {fmt.Sprint(egressRoutePageSize)}}
		if next != "" {
			q.Set("continue", next)
		}
		var page workspaceapi.EgressRouteList
		if err := a.call(ctx, http.MethodGet, egressRoutesPath()+"?"+q.Encode(), "", nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if page.Continue == "" {
			return all, nil
		}
		next = page.Continue
	}
}

// SetEgressRouteStatus replaces an EgressRoute's status by a merge patch of its status
// subresource made against its resource version.
func (a *APIServer) SetEgressRouteStatus(ctx context.Context, r *workspaceapi.EgressRoute) error {
	type metadata struct {
		ResourceVersion string `json:"resourceVersion"`
	}
	patch := struct {
		Metadata metadata                       `json:"metadata"`
		Status   workspaceapi.EgressRouteStatus `json:"status"`
	}{metadata{ResourceVersion: r.ResourceVersion}, r.Status}
	var out workspaceapi.EgressRoute
	return a.call(ctx, http.MethodPatch, egressRoutesPath()+"/"+url.PathEscape(r.Name)+"/status", mergePatch, patch, &out)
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
