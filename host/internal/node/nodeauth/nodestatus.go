package nodeauth

import (
	"context"
	"net/http"
	"net/url"

	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mvmd/host/internal/nodecheck"
)

// strategicMergePatch is the media type of a Kubernetes strategic merge
// patch, which merges a Node's conditions by their type.
const strategicMergePatch = "application/strategic-merge-patch+json"

var _ nodecheck.NodeStatusWriter = (*APIServer)(nil)

func nodePath(name string) string { return "/api/v1/nodes/" + url.PathEscape(name) }

// NodeState reads the Node's container runtime, as its kubelet reports it,
// and its condition of conditionType.
func (a *APIServer) NodeState(ctx context.Context, name, conditionType string) (nodecheck.NodeState, error) {
	var n corev1.Node
	if err := a.call(ctx, http.MethodGet, nodePath(name), "", nil, &n); err != nil {
		return nodecheck.NodeState{}, err
	}
	state := nodecheck.NodeState{Runtime: nodecheck.Runtime{Version: n.Status.NodeInfo.ContainerRuntimeVersion}}
	for _, h := range n.Status.RuntimeHandlers {
		state.Runtime.Handlers = append(state.Runtime.Handlers, h.Name)
	}
	for i := range n.Status.Conditions {
		if string(n.Status.Conditions[i].Type) == conditionType {
			state.Condition = &n.Status.Conditions[i]
		}
	}
	return state, nil
}

// SetNodeCondition writes one condition on the Node's status by a strategic
// merge patch, which replaces the condition of the same type and leaves the
// kubelet's and other writers' conditions as they are.
func (a *APIServer) SetNodeCondition(ctx context.Context, name string, condition corev1.NodeCondition) error {
	type status struct {
		Conditions []corev1.NodeCondition `json:"conditions"`
	}
	patch := struct {
		Status status `json:"status"`
	}{Status: status{Conditions: []corev1.NodeCondition{condition}}}
	var out struct{}
	return a.call(ctx, http.MethodPatch, nodePath(name)+"/status", strategicMergePatch, patch, &out)
}
