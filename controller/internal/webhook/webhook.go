// Package webhook serves mica-controller's admission webhooks: the Pod checks of podcheck, the
// the image pinning and signature check of imagecheck,
// and the SandboxSnapshot references of snapshotref. It is the one place that turns their answers into admission responses, patches and
// HTTP codes.
package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/garamsh/mica/controller/internal/podcheck"
	"github.com/garamsh/mica/controller/internal/snapshotref"
	"github.com/garamsh/mica/lib/podpolicy"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// The paths the webhooks are served at, which the registration's clientConfig names.
const (
	PodPath             = "/validate-pod"
	SandboxPath         = "/validate-sandbox"
	SandboxSnapshotPath = "/validate-sandboxsnapshot"
	SnapshotPinPath     = "/mutate-pod-snapshot-node"
)

// NewPodHandler returns the handler that refuses a created or updated Pod of a MICA RuntimeClass
// when checker finds a probe, a hostPath volume or a secret reference in it. An update is refused
// only for what the Pod before it did not already hold, so a Pod made before a rule was added can
// still be updated. Every other operation, and every other Pod, is allowed.
func NewPodHandler(checker podcheck.Checker, decoder admission.Decoder) admission.Handler {
	return &podHandler{checker: checker, decoder: decoder}
}

type podHandler struct {
	checker podcheck.Checker
	decoder admission.Decoder
}

func (h *podHandler) Handle(_ context.Context, req admission.Request) admission.Response {
	if req.Operation != admissionv1.Create && req.Operation != admissionv1.Update {
		return admission.Allowed("")
	}
	var pod corev1.Pod
	if err := h.decoder.Decode(req, &pod); err != nil {
		return admission.Errored(http.StatusBadRequest, fmt.Errorf("decode pod: %w", err))
	}
	refusals := h.checker.Check(pod.Spec)
	if req.Operation == admissionv1.Update && len(refusals) > 0 && len(req.OldObject.Raw) > 0 {
		var old corev1.Pod
		if err := h.decoder.DecodeRaw(req.OldObject, &old); err != nil {
			return admission.Errored(http.StatusBadRequest, fmt.Errorf("decode the old pod: %w", err))
		}
		held := map[podpolicy.Refusal]bool{}
		for _, refusal := range h.checker.Check(old.Spec) {
			held[refusal] = true
		}
		refusals = slices.DeleteFunc(refusals, func(r podpolicy.Refusal) bool { return held[r] })
	}
	if len(refusals) == 0 {
		return admission.Allowed("")
	}
	parts := make([]string, len(refusals))
	for i, refusal := range refusals {
		parts[i] = refusal.FieldPath + ": " + refusal.Reason
	}
	return admission.Denied(strings.Join(parts, "; "))
}

// NewSandboxHandler returns the handler that refuses a Sandbox whose annotation
// sandbox.garam.sh/from-snapshot names no ready SandboxSnapshot of its own namespace at its create, or
// changes after it, and one whose annotation sandbox.garam.sh/engine-inside is not "true" or is taken off.
// Any other change of a Sandbox is allowed; a cluster limits its Sandboxes with a
// ResourceQuota on count/sandboxes.agents.x-k8s.io.
func NewSandboxHandler(snapshots snapshotref.Checker) admission.Handler {
	return &sandboxHandler{snapshots: snapshots}
}

type sandboxHandler struct {
	snapshots snapshotref.Checker
}

// annotationsOf decodes the annotations of an admitted object, of any kind.
func annotationsOf(raw []byte) (map[string]string, error) {
	var obj metav1.PartialObjectMetadata
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	if obj.Annotations == nil {
		return map[string]string{}, nil
	}
	return obj.Annotations, nil
}

func (h *sandboxHandler) Handle(ctx context.Context, req admission.Request) admission.Response {
	if req.Operation != admissionv1.Create && req.Operation != admissionv1.Update {
		return admission.Allowed("")
	}
	annotations, err := annotationsOf(req.Object.Raw)
	if err != nil {
		return admission.Errored(http.StatusBadRequest, fmt.Errorf("decode sandbox: %w", err))
	}
	var old map[string]string
	if req.Operation == admissionv1.Update {
		if old, err = annotationsOf(req.OldObject.Raw); err != nil {
			return admission.Errored(http.StatusBadRequest, fmt.Errorf("decode the old sandbox: %w", err))
		}
	}
	if refusal := checkEngineInside(annotations, old); refusal != "" {
		return admission.Denied(refusal)
	}
	refusal, err := h.snapshots.CheckSandbox(ctx, req.Namespace, annotations, old)
	if err != nil {
		return admission.Errored(http.StatusServiceUnavailable, fmt.Errorf("read the SandboxSnapshot: %w", err))
	}
	if refusal != "" {
		return admission.Denied(refusal)
	}
	return admission.Allowed("")
}

// checkEngineInside answers why a Sandbox's create or update is refused for its annotation
// workspaceapi.AnnotationEngineInside, or empty. old is nil on a create.
func checkEngineInside(annotations, old map[string]string) string {
	value, marked := annotations[workspaceapi.AnnotationEngineInside]
	switch {
	case workspaceapi.EngineInside(annotations):
		return ""
	case workspaceapi.EngineInside(old):
		return fmt.Sprintf("metadata.annotations[%s]: it is not taken off, since the Sandbox's VM may still hold what was signed in to", workspaceapi.AnnotationEngineInside)
	case marked:
		return fmt.Sprintf("metadata.annotations[%s]: %q is not \"true\", its one value", workspaceapi.AnnotationEngineInside, value)
	}
	return ""
}
