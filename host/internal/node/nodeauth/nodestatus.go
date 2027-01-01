package nodeauth

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/host/internal/nodecheck"
	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/release"
)

// strategicMergePatch is the media type of a Kubernetes strategic merge
// patch, which merges a Node's conditions by their type.
const strategicMergePatch = "application/strategic-merge-patch+json"

var (
	_ nodecheck.NodeStatusWriter = (*APIServer)(nil)
	_ node.EventRecorder         = (*APIServer)(nil)
)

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

// SetNodeAnnotation sets one annotation of the Node through its status, as the
// kubelet does: a write of a Node's status keeps the metadata it carries and
// drops only the spec, so the node agent needs no permission on Nodes beyond
// the status it writes its conditions on.
func (a *APIServer) SetNodeAnnotation(ctx context.Context, name, key, value string) error {
	patch := map[string]any{"metadata": map[string]any{"annotations": map[string]string{key: value}}}
	var out struct{}
	return a.call(ctx, http.MethodPatch, nodePath(name)+"/status", strategicMergePatch, patch, &out)
}

// eventComponent is the source component of the events the node agent
// records.
const eventComponent = "mica-node"

// RecordNodeEvent creates an Event of type Normal on the Node named node, in
// the default namespace, where a Node's events are kept. Its involved
// object's uid is the Node's name, as the kubelet's events on a Node carry,
// which `kubectl describe node` finds.
func (a *APIServer) RecordNodeEvent(ctx context.Context, node, reason, message string) error {
	return a.recordNodeEvent(ctx, node, corev1.EventTypeNormal, reason, message)
}

// RecordNodeWarning creates an Event of type Warning on the Node named node,
// as RecordNodeEvent does.
func (a *APIServer) RecordNodeWarning(ctx context.Context, node, reason, message string) error {
	return a.recordNodeEvent(ctx, node, corev1.EventTypeWarning, reason, message)
}

func (a *APIServer) recordNodeEvent(ctx context.Context, node, kind, reason, message string) error {
	now := metav1.NewTime(time.Now())
	event := corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{GenerateName: node + ".", Namespace: metav1.NamespaceDefault},
		InvolvedObject: corev1.ObjectReference{APIVersion: "v1", Kind: "Node", Name: node, UID: types.UID(node)},
		Reason:         reason,
		Message:        message,
		Type:           kind,
		Source:         corev1.EventSource{Component: eventComponent, Host: node},
		FirstTimestamp: now,
		LastTimestamp:  now,
		Count:          1,
	}
	var out struct{}
	return a.call(ctx, http.MethodPost, "/api/v1/namespaces/default/events", "application/json", event, &out)
}

// RecordSandboxEvent records an event on a Sandbox in its namespace, a
// warning when warning is set.
func (a *APIServer) RecordSandboxEvent(ctx context.Context, ref nodeapi.Sandbox, uid, reason, message string, warning bool) error {
	now := metav1.NewTime(time.Now())
	kind := corev1.EventTypeNormal
	if warning {
		kind = corev1.EventTypeWarning
	}
	event := corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{GenerateName: ref.Name + ".", Namespace: ref.Namespace},
		InvolvedObject: corev1.ObjectReference{APIVersion: sandboxGroup + "/" + sandboxVersion, Kind: "Sandbox", Namespace: ref.Namespace, Name: ref.Name, UID: types.UID(uid)},
		Reason:         reason,
		Message:        message,
		Type:           kind,
		Source:         corev1.EventSource{Component: eventComponent},
		FirstTimestamp: now,
		LastTimestamp:  now,
		Count:          1,
	}
	var out struct{}
	return a.call(ctx, http.MethodPost, "/api/v1/namespaces/"+url.PathEscape(ref.Namespace)+"/events", "application/json", event, &out)
}

// RecordPodEvent records an event on the Pod of namespace, name and uid, a
// warning when warning is set.
func (a *APIServer) RecordPodEvent(ctx context.Context, namespace, name, uid, reason, message string, warning bool) error {
	now := metav1.NewTime(time.Now())
	kind := corev1.EventTypeNormal
	if warning {
		kind = corev1.EventTypeWarning
	}
	event := corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{GenerateName: name + ".", Namespace: namespace},
		InvolvedObject: corev1.ObjectReference{APIVersion: "v1", Kind: "Pod", Namespace: namespace, Name: name, UID: types.UID(uid)},
		Reason:         reason,
		Message:        message,
		Type:           kind,
		Source:         corev1.EventSource{Component: eventComponent},
		FirstTimestamp: now,
		LastTimestamp:  now,
		Count:          1,
	}
	var out struct{}
	return a.call(ctx, http.MethodPost, "/api/v1/namespaces/"+url.PathEscape(namespace)+"/events", "application/json", event, &out)
}

// ControllerRelease reads the release mica-controller wrote on a RuntimeClass,
// "" when the RuntimeClass or its annotation is not there (ADR 0188).
func (a *APIServer) ControllerRelease(ctx context.Context, runtimeClass string) (string, error) {
	var obj struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
	}
	err := a.call(ctx, http.MethodGet, "/apis/node.k8s.io/v1/runtimeclasses/"+url.PathEscape(runtimeClass), "", nil, &obj)
	if errors.Is(translate(err, errRuntimeClassNotFound), errRuntimeClassNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return obj.Metadata.Annotations[release.AnnotationControllerRelease], nil
}

// RuntimeHandler reads the handler a RuntimeClass names.
func (a *APIServer) RuntimeHandler(ctx context.Context, runtimeClass string) (string, error) {
	var obj struct {
		Handler string `json:"handler"`
	}
	if err := a.call(ctx, http.MethodGet, "/apis/node.k8s.io/v1/runtimeclasses/"+url.PathEscape(runtimeClass), "", nil, &obj); err != nil {
		return "", err
	}
	return obj.Handler, nil
}

var errRuntimeClassNotFound = errors.New("runtime class not found")
