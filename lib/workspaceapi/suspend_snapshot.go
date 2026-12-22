package workspaceapi

import (
	"encoding/json"
	"errors"
	"fmt"
)

// AnnotationSuspendSnapshot, on a Sandbox, names the snapshot its VM was written to when the
// Sandbox was made Suspended and its Pod ended, which the Sandbox's next Pod is restored from
// (ADR 0118 item 2, ADR 0187). The node agent writes it, as JSON of SuspendSnapshot, and takes it
// off once a Pod has been restored from it.
const AnnotationSuspendSnapshot = "sandbox.garam.sh/suspend-snapshot"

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
