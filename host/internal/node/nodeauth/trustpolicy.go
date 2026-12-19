package nodeauth

import (
	"context"
	"errors"
	"net/http"

	"github.com/garamsh/mvmd/host/internal/node"
	"github.com/garamsh/mvmd/lib/workspaceapi"
)

var _ node.TrustPolicyReader = (*APIServer)(nil)

// TrustPolicy reads the TrustPolicy named default. A cluster without one, or without the
// TrustPolicy CRD, answers 404 and has none.
func (a *APIServer) TrustPolicy(ctx context.Context) (workspaceapi.TrustPolicySpec, bool, error) {
	var p workspaceapi.TrustPolicy
	path := "/apis/" + workspaceapi.GroupVersion.Group + "/" + workspaceapi.GroupVersion.Version + "/trustpolicies/" + workspaceapi.TrustPolicyName
	err := a.call(ctx, http.MethodGet, path, "", nil, &p)
	if status, ok := errors.AsType[*statusError](err); ok && status.code == http.StatusNotFound {
		return workspaceapi.TrustPolicySpec{}, false, nil
	}
	if err != nil {
		return workspaceapi.TrustPolicySpec{}, false, err
	}
	return p.Spec, true, nil
}
