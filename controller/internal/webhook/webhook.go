// Package webhook serves mvm-controller's admission webhooks: the Pod checks of podcheck, the
// cluster's Sandbox limit of sandboxlimit, the image pinning and signature check of imagecheck,
// and the SandboxSnapshot references of snapshotref. It is the one place that turns their answers into admission responses, patches and
// HTTP codes.
package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/garamsh/mvmd/controller/internal/podcheck"
	"github.com/garamsh/mvmd/controller/internal/sandboxlimit"
	"github.com/garamsh/mvmd/controller/internal/snapshotref"
	"github.com/garamsh/mvmd/lib/podpolicy"
)

// The paths the webhooks are served at, which the registration's clientConfig names.
const (
	PodPath             = "/validate-pod"
	SandboxPath         = "/validate-sandbox"
	SandboxSnapshotPath = "/validate-sandboxsnapshot"
	SnapshotPinPath     = "/mutate-pod-snapshot-node"
)

// ReasonMachineLimit is the reason of the refusal of a Sandbox over the cluster's limit, which
// garam shows as Queued (garam#2869).
const ReasonMachineLimit metav1.StatusReason = "machine-limit"

// NewPodHandler returns the handler that refuses a created or updated Pod of an mvmd RuntimeClass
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
// changes after it, and refuses a Sandbox's create with HTTP 429 and reason machine-limit when the
// cluster already holds limit's maximum. Any other change of a Sandbox that exists is allowed.
func NewSandboxHandler(limit sandboxlimit.Limit, snapshots snapshotref.Checker) admission.Handler {
	return &sandboxHandler{limit: limit, snapshots: snapshots}
}

type sandboxHandler struct {
	limit     sandboxlimit.Limit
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
	refusal, err := h.snapshots.CheckSandbox(ctx, req.Namespace, annotations, old)
	if err != nil {
		return admission.Errored(http.StatusServiceUnavailable, fmt.Errorf("read the SandboxSnapshot: %w", err))
	}
	if refusal != "" {
		return admission.Denied(refusal)
	}
	if req.Operation != admissionv1.Create {
		return admission.Allowed("")
	}
	err = h.limit.AllowCreate(ctx)
	if err == nil {
		return admission.Allowed("")
	}
	var reached *sandboxlimit.ReachedError
	if errors.As(err, &reached) {
		return admission.Response{AdmissionResponse: admissionv1.AdmissionResponse{
			UID:     req.UID,
			Allowed: false,
			Result: &metav1.Status{
				Status:  metav1.StatusFailure,
				Code:    http.StatusTooManyRequests,
				Reason:  ReasonMachineLimit,
				Message: reached.Error(),
			},
		}}
	}
	return admission.Errored(http.StatusInternalServerError, err)
}
