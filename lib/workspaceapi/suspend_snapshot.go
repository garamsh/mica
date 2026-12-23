package workspaceapi

import (
	"encoding/json"
	"errors"
	"fmt"
)

// AnnotationSuspendSnapshot, on a Sandbox, names the snapshot its VM was written to when the
// Sandbox was made Suspended and its Pod ended, which the Sandbox's next Pod is restored from
// (ADR 0118 item 2, ADR 0187). The node agent writes it, as JSON of SuspendSnapshot, and takes it
// off once a Pod has been restored from it; mica-controller takes it off once the podTemplate no
// longer declares what the snapshot's VM was made from (ADR 0225).
const AnnotationSuspendSnapshot = "sandbox.garam.sh/suspend-snapshot"

// AnnotationSuspendReleased, on a Sandbox, says mica-controller took its suspend snapshot off, as
// JSON of SuspendReleased (ADR 0225). While it is there and no suspend snapshot is named, the
// Sandbox boots cold and not from the SandboxSnapshot it was created from, which is older. The
// node agent takes it off once a later suspend's memory is restored.
const AnnotationSuspendReleased = "sandbox.garam.sh/suspend-released"

// SuspendReleased is the value of AnnotationSuspendReleased: the node whose pin was taken off,
// and the snapshot that node holds.
type SuspendReleased struct {
	Node       string `json:"node"`
	SnapshotID string `json:"snapshotId"`
}

// String answers the annotation's value.
func (s SuspendReleased) String() string {
	b, _ := json.Marshal(s)
	return string(b)
}

// ParseSuspendReleased reads the value of AnnotationSuspendReleased. A value without a node is
// refused: no pin would be known from it.
func ParseSuspendReleased(value string) (SuspendReleased, error) {
	var s SuspendReleased
	if err := json.Unmarshal([]byte(value), &s); err != nil {
		return SuspendReleased{}, fmt.Errorf("decode: %w", err)
	}
	if s.Node == "" {
		return SuspendReleased{}, errors.New("it names no node")
	}
	return s, nil
}

// OperatingModeSuspended is the value of a Sandbox's spec.operatingMode that ends its Pod.
const OperatingModeSuspended = "Suspended"

// SuspendSnapshot is the value of AnnotationSuspendSnapshot: where the snapshot is stored and
// what it was taken of.
type SuspendSnapshot struct {
	// Node is the node whose micad holds the snapshot, and Handler the runtime handler.
	Node    string `json:"node"`
	Handler string `json:"handler"`
	// SnapshotID and Digest name the snapshot on that micad.
	SnapshotID string `json:"snapshotId"`
	Digest     string `json:"digest"`
	// ImageDigest is the image of the VM the snapshot was taken of.
	ImageDigest string `json:"imageDigest,omitempty"`
	// Images are the image digests of the Pod's containers the snapshot was taken of, by their
	// Kubernetes names; a Pod restored from it runs the same images by name (ADR 0193 item 6.4).
	Images map[string]string `json:"images,omitempty"`
	// TemplateDigest is the suspendpin.TemplateDigest of the Sandbox's
	// podTemplate as that VM was made, which mica-controller holds the
	// podTemplate to (ADR 0225). A release before wrote none.
	TemplateDigest string `json:"templateDigest,omitempty"`
	// TermsBeforePin is the podTemplate's required node affinity terms as they
	// were before the pin, a JSON list of NodeSelectorTerm, where the pin
	// replaced a requirement on a node's name: whoever takes the pin off puts
	// it back from here (ADR 0225).
	TermsBeforePin json.RawMessage `json:"termsBeforePin,omitempty"`
}

// ParseSuspendSnapshot reads the value of AnnotationSuspendSnapshot, refusing one that does not
// name a node, a handler and a snapshot.
func ParseSuspendSnapshot(value string) (SuspendSnapshot, error) {
	var s SuspendSnapshot
	if err := json.Unmarshal([]byte(value), &s); err != nil {
		return SuspendSnapshot{}, fmt.Errorf("%s is not JSON of a node, a handler and a snapshot: %w", AnnotationSuspendSnapshot, err)
	}
	if s.Node == "" || s.Handler == "" || s.SnapshotID == "" || s.Digest == "" {
		return SuspendSnapshot{}, errors.New(AnnotationSuspendSnapshot + " names no node, handler, snapshotId or digest")
	}
	return s, nil
}

// String answers the annotation's value.
func (s SuspendSnapshot) String() string {
	b, _ := json.Marshal(s)
	return string(b)
}
