// Package webhook serves mvm-controller's admission webhooks: the Pod checks of podcheck, the
// cluster's Sandbox limit of sandboxlimit, and the image pinning and signature check of
// imagecheck. It is the one place that turns their answers into admission responses, patches and
// HTTP codes.
package webhook

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/garamsh/mvmd/controller/internal/podcheck"
	"github.com/garamsh/mvmd/controller/internal/sandboxlimit"
)

// The paths the webhooks are served at, which the registration's clientConfig names.
const (
	PodPath     = "/validate-pod"
	SandboxPath = "/validate-sandbox"
)

// ReasonMachineLimit is the reason of the refusal of a Sandbox over the cluster's limit, which
// garam shows as Queued (garam#2869).
const ReasonMachineLimit metav1.StatusReason = "machine-limit"

// NewPodHandler returns the handler that refuses a created or updated Pod of an mvmd RuntimeClass
// when checker finds a probe, a hostPath volume or a secret reference in it. Every other
// operation, and every other Pod, is allowed.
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
	if len(refusals) == 0 {
		return admission.Allowed("")
	}
	parts := make([]string, len(refusals))
	for i, refusal := range refusals {
		parts[i] = refusal.FieldPath + ": " + refusal.Reason
	}
	return admission.Denied(strings.Join(parts, "; "))
}

// NewSandboxHandler returns the handler that refuses a Sandbox's create with HTTP 429 and reason
// machine-limit when the cluster already holds limit's maximum. Every other operation is allowed,
// so a Sandbox that already exists can always be changed.
func NewSandboxHandler(limit sandboxlimit.Limit) admission.Handler {
	return &sandboxHandler{limit: limit}
}

type sandboxHandler struct {
	limit sandboxlimit.Limit
}

func (h *sandboxHandler) Handle(ctx context.Context, req admission.Request) admission.Response {
	if req.Operation != admissionv1.Create {
		return admission.Allowed("")
	}
	err := h.limit.AllowCreate(ctx)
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
