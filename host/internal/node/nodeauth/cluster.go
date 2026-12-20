package nodeauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/garamsh/mvmd/host/internal/node"
	"github.com/garamsh/mvmd/lib/nodeapi"
)

// mergePatch is a JSON merge patch's media type (RFC 7386).
const mergePatch = "application/merge-patch+json"

var (
	_ node.PodReader        = (*APIServer)(nil)
	_ node.SandboxWriter    = (*APIServer)(nil)
	_ node.SandboxReader    = (*APIServer)(nil)
	_ node.PodResizer       = (*APIServer)(nil)
	_ node.PullSecretReader = (*APIServer)(nil)
)

// call sends a request and decodes a 2xx JSON answer into out; any other
// answer is a *statusError, its body not read beyond a bound.
func (a *APIServer) call(ctx context.Context, method, path, contentType string, in, out any) error {
	req, err := a.request(ctx, method, path, "application/json", contentType, in)
	if err != nil {
		return err
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxAPIBody))
		return &statusError{method: req.Method, url: req.URL.Redacted(), status: resp.Status, code: resp.StatusCode}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAPIBody)).Decode(out); err != nil {
		return fmt.Errorf("%s %s: the answer is not the JSON expected: %w", method, path, err)
	}
	return nil
}

// translate turns a not found or conflict answer into the sentinel the
// caller branches on.
func translate(err error, notFound error) error {
	var se *statusError
	if !errors.As(err, &se) {
		return err
	}
	switch se.code {
	case http.StatusNotFound:
		return fmt.Errorf("%w: %v", notFound, err)
	case http.StatusConflict:
		return fmt.Errorf("%w: %v", node.ErrSandboxConflict, err)
	}
	return err
}

func podPath(namespace, name string) string {
	return "/api/v1/namespaces/" + url.PathEscape(namespace) + "/pods/" + url.PathEscape(name)
}

// Pod reads a Pod's uid, annotations, spec and status.
func (a *APIServer) Pod(ctx context.Context, namespace, name string) (node.Pod, error) {
	var pod corev1.Pod
	if err := a.call(ctx, http.MethodGet, podPath(namespace, name), "", nil, &pod); err != nil {
		return node.Pod{}, translate(err, node.ErrPodNotFound)
	}
	return node.Pod{UID: string(pod.UID), Annotations: pod.Annotations, Owners: pod.OwnerReferences, Spec: pod.Spec, Status: pod.Status}, nil
}

// sandboxDocument is the part of a Sandbox the node agent reads and writes.
type sandboxDocument struct {
	Metadata struct {
		UID             string             `json:"uid,omitempty"`
		ResourceVersion string             `json:"resourceVersion"`
		Labels          map[string]string  `json:"labels,omitempty"`
		Annotations     map[string]*string `json:"annotations,omitempty"`
		// DeletionTimestamp is only read.
		DeletionTimestamp *metav1.Time `json:"deletionTimestamp,omitempty"`
	} `json:"metadata"`
	// Spec is only read.
	Spec *struct {
		OperatingMode string `json:"operatingMode"`
		PodTemplate   struct {
			Spec struct {
				Affinity *corev1.Affinity `json:"affinity"`
			} `json:"spec"`
		} `json:"podTemplate"`
	} `json:"spec,omitempty"`
	Status *struct {
		Conditions []metav1.Condition `json:"conditions"`
	} `json:"status,omitempty"`
}

func sandboxPath(ref nodeapi.Sandbox) string {
	return "/apis/" + sandboxGroup + "/" + sandboxVersion + "/namespaces/" + url.PathEscape(ref.Namespace) + "/" + sandboxResource + "/" + url.PathEscape(ref.Name)
}

// Sandbox reads a Sandbox's uid, resource version, annotations and
// conditions.
func (a *APIServer) Sandbox(ctx context.Context, ref nodeapi.Sandbox) (node.SandboxObject, error) {
	var doc sandboxDocument
	if err := a.call(ctx, http.MethodGet, sandboxPath(ref), "", nil, &doc); err != nil {
		return node.SandboxObject{}, translate(err, node.ErrSandboxNotFound)
	}
	obj := node.SandboxObject{UID: doc.Metadata.UID, ResourceVersion: doc.Metadata.ResourceVersion, Labels: doc.Metadata.Labels, Annotations: map[string]string{}}
	for k, v := range doc.Metadata.Annotations {
		if v != nil {
			obj.Annotations[k] = *v
		}
	}
	if doc.Status != nil {
		obj.Conditions = doc.Status.Conditions
	}
	obj.Deleting = doc.Metadata.DeletionTimestamp != nil
	if doc.Spec != nil {
		obj.OperatingMode = doc.Spec.OperatingMode
		if a := doc.Spec.PodTemplate.Spec.Affinity; a != nil && a.NodeAffinity != nil && a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil {
			obj.NodeSelectorTerms = a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
		}
	}
	return obj, nil
}

// SetNodeSelectorTerms replaces the required node affinity terms of a
// Sandbox's podTemplate, or removes the requirement when terms is empty, by a
// merge patch made against resourceVersion. The rest of the affinity is left
// as it is.
func (a *APIServer) SetNodeSelectorTerms(ctx context.Context, ref nodeapi.Sandbox, resourceVersion string, terms []corev1.NodeSelectorTerm) (string, error) {
	var required any
	if len(terms) > 0 {
		required = map[string]any{"nodeSelectorTerms": terms}
	}
	patch := map[string]any{
		"metadata": map[string]any{"resourceVersion": resourceVersion},
		"spec": map[string]any{"podTemplate": map[string]any{"spec": map[string]any{"affinity": map[string]any{
			"nodeAffinity": map[string]any{"requiredDuringSchedulingIgnoredDuringExecution": required},
		}}}},
	}
	var out sandboxDocument
	if err := a.call(ctx, http.MethodPatch, sandboxPath(ref), mergePatch, patch, &out); err != nil {
		return "", translate(err, node.ErrSandboxNotFound)
	}
	return out.Metadata.ResourceVersion, nil
}

// SetAnnotation sets or removes one annotation by a merge patch made against
// resourceVersion, which the API server refuses as a conflict once the
// Sandbox has changed.
func (a *APIServer) SetAnnotation(ctx context.Context, ref nodeapi.Sandbox, resourceVersion, key string, value *string) (string, error) {
	var patch sandboxDocument
	patch.Metadata.ResourceVersion = resourceVersion
	patch.Metadata.Annotations = map[string]*string{key: value}
	var out sandboxDocument
	if err := a.call(ctx, http.MethodPatch, sandboxPath(ref), mergePatch, patch, &out); err != nil {
		return "", translate(err, node.ErrSandboxNotFound)
	}
	return out.Metadata.ResourceVersion, nil
}

// SetConditions replaces the status's conditions by a merge patch on the
// status subresource made against resourceVersion. Conditions are one list
// to a merge patch, so the version keeps a writer from dropping another's.
func (a *APIServer) SetConditions(ctx context.Context, ref nodeapi.Sandbox, resourceVersion string, conditions []metav1.Condition) (string, error) {
	type status struct {
		Conditions []metav1.Condition `json:"conditions"`
	}
	patch := struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
		Status status `json:"status"`
	}{Status: status{Conditions: conditions}}
	patch.Metadata.ResourceVersion = resourceVersion
	var out sandboxDocument
	if err := a.call(ctx, http.MethodPatch, sandboxPath(ref)+"/status", mergePatch, patch, &out); err != nil {
		return "", translate(err, node.ErrSandboxNotFound)
	}
	return out.Metadata.ResourceVersion, nil
}

// ResizeMemory sets the memory request of a Pod's container by a strategic
// merge patch of the Pod's resize subresource, which changes the container's
// resources and nothing else. An answer of 422, a resize the API server finds
// invalid, is node.ErrResizeRefused.
func (a *APIServer) ResizeMemory(ctx context.Context, namespace, name, container string, request resource.Quantity) error {
	type containerPatch struct {
		Name      string `json:"name"`
		Resources struct {
			Requests corev1.ResourceList `json:"requests"`
		} `json:"resources"`
	}
	c := containerPatch{Name: container}
	c.Resources.Requests = corev1.ResourceList{corev1.ResourceMemory: request}
	patch := map[string]any{"spec": map[string]any{"containers": []containerPatch{c}}}
	var out corev1.Pod
	err := a.call(ctx, http.MethodPatch, podPath(namespace, name)+"/resize", strategicMergePatch, patch, &out)
	var se *statusError
	if errors.As(err, &se) && se.code == http.StatusUnprocessableEntity {
		return fmt.Errorf("%w: %v", node.ErrResizeRefused, err)
	}
	return translate(err, node.ErrPodNotFound)
}

// SuspendSandbox sets a Sandbox's spec.operatingMode to Suspended by a merge
// patch, which agent-sandbox answers by ending its Pod.
func (a *APIServer) SuspendSandbox(ctx context.Context, ref nodeapi.Sandbox) error {
	patch := map[string]any{"spec": map[string]any{"operatingMode": "Suspended"}}
	var out sandboxDocument
	return translate(a.call(ctx, http.MethodPatch, sandboxPath(ref), mergePatch, patch, &out), node.ErrSandboxNotFound)
}

// templateGroup is the group and version of agent-sandbox's SandboxTemplate.
const templateGroup = "extensions.agents.x-k8s.io/v1beta1"

// SandboxTemplate reads a SandboxTemplate's annotations and generation.
func (a *APIServer) SandboxTemplate(ctx context.Context, namespace, name string) (node.TemplateObject, error) {
	var doc struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations,omitempty"`
			Generation  int64             `json:"generation,omitempty"`
		} `json:"metadata"`
	}
	path := "/apis/" + templateGroup + "/namespaces/" + url.PathEscape(namespace) + "/sandboxtemplates/" + url.PathEscape(name)
	if err := a.call(ctx, http.MethodGet, path, "", nil, &doc); err != nil {
		return node.TemplateObject{}, translate(err, node.ErrTemplateNotFound)
	}
	return node.TemplateObject{Annotations: doc.Metadata.Annotations, Generation: doc.Metadata.Generation}, nil
}

// ServiceAccountPullSecrets reads the names of a ServiceAccount's image pull
// secrets; a ServiceAccount the API server does not hold is
// node.ErrPullSecretNotFound.
func (a *APIServer) ServiceAccountPullSecrets(ctx context.Context, namespace, name string) ([]string, error) {
	var account corev1.ServiceAccount
	path := "/api/v1/namespaces/" + url.PathEscape(namespace) + "/serviceaccounts/" + url.PathEscape(name)
	if err := a.call(ctx, http.MethodGet, path, "", nil, &account); err != nil {
		return nil, translate(err, node.ErrPullSecretNotFound)
	}
	names := make([]string, 0, len(account.ImagePullSecrets))
	for _, r := range account.ImagePullSecrets {
		names = append(names, r.Name)
	}
	return names, nil
}

// PullSecret reads a Secret's type and data; a Secret the API server does not
// hold is node.ErrPullSecretNotFound. The error of a failed read names the
// path and the status and holds nothing of the Secret.
func (a *APIServer) PullSecret(ctx context.Context, namespace, name string) (node.PullSecret, error) {
	var secret corev1.Secret
	path := "/api/v1/namespaces/" + url.PathEscape(namespace) + "/secrets/" + url.PathEscape(name)
	if err := a.call(ctx, http.MethodGet, path, "", nil, &secret); err != nil {
		return node.PullSecret{}, translate(err, node.ErrPullSecretNotFound)
	}
	return node.PullSecret{Type: secret.Type, Data: secret.Data}, nil
}
