package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/garamsh/mvmd/controller/internal/podcheck"
	"github.com/garamsh/mvmd/controller/internal/snapshotref"
	"github.com/garamsh/mvmd/lib/workspaceapi"
)

// NewSandboxSnapshotHandler returns the handler that refuses a SandboxSnapshot's create when its
// Sandbox is not in its namespace. Every other operation is allowed; the CRD keeps its spec as
// created.
func NewSandboxSnapshotHandler(snapshots snapshotref.Checker) admission.Handler {
	return &sandboxSnapshotHandler{snapshots: snapshots}
}

type sandboxSnapshotHandler struct {
	snapshots snapshotref.Checker
}

func (h *sandboxSnapshotHandler) Handle(ctx context.Context, req admission.Request) admission.Response {
	if req.Operation != admissionv1.Create {
		return admission.Allowed("")
	}
	var snap workspaceapi.SandboxSnapshot
	if err := json.Unmarshal(req.Object.Raw, &snap); err != nil {
		return admission.Errored(http.StatusBadRequest, fmt.Errorf("decode sandboxsnapshot: %w", err))
	}
	snap.Namespace = req.Namespace
	refusal, err := h.snapshots.CheckSnapshot(ctx, &snap)
	if err != nil {
		return admission.Errored(http.StatusServiceUnavailable, fmt.Errorf("read the Sandbox: %w", err))
	}
	if refusal != "" {
		return admission.Denied(refusal)
	}
	return admission.Allowed("")
}

// NewSnapshotPinHandler returns the mutating handler that, on the create of a Pod of an mvmd
// RuntimeClass whose controlling Sandbox is created from a SandboxSnapshot, pins the Pod to the
// node that stores the snapshot, and refuses it while that SandboxSnapshot cannot be restored.
// Every other Pod and operation is left as it is.
func NewSnapshotPinHandler(classes podcheck.Checker, snapshots snapshotref.Checker, decoder admission.Decoder) admission.Handler {
	return &snapshotPinHandler{classes: classes, snapshots: snapshots, decoder: decoder}
}

type snapshotPinHandler struct {
	classes   podcheck.Checker
	snapshots snapshotref.Checker
	decoder   admission.Decoder
}

func (h *snapshotPinHandler) Handle(ctx context.Context, req admission.Request) admission.Response {
	if req.Operation != admissionv1.Create {
		return admission.Allowed("")
	}
	var pod corev1.Pod
	if err := h.decoder.Decode(req, &pod); err != nil {
		return admission.Errored(http.StatusBadRequest, fmt.Errorf("decode pod: %w", err))
	}
	if !h.classes.Applies(pod.Spec) {
		return admission.Allowed("")
	}
	if pod.Namespace == "" {
		pod.Namespace = req.Namespace
	}
	node, refusal, err := h.snapshots.NodeFor(ctx, &pod)
	if err != nil {
		return admission.Errored(http.StatusServiceUnavailable, fmt.Errorf("read the Sandbox's SandboxSnapshot: %w", err))
	}
	if refusal != "" {
		return admission.Denied(refusal)
	}
	if node == "" {
		return admission.Allowed("")
	}
	snapshotref.PinToNode(&pod, node)
	mutated, err := json.Marshal(&pod)
	if err != nil {
		return admission.Errored(http.StatusInternalServerError, fmt.Errorf("encode pod: %w", err))
	}
	return admission.PatchResponseFromRaw(req.Object.Raw, mutated)
}
