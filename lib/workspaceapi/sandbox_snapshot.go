package workspaceapi

import (
	"maps"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// AnnotationFromSnapshot, on a Sandbox, names a SandboxSnapshot of the Sandbox's own namespace
// that its VM is restored from instead of booted (ADR 0118 item 8, ADR 0169 item 5). It is a
// name, never a namespace and a name.
const AnnotationFromSnapshot = "sandbox.garam.sh/from-snapshot"

// SnapshotFinalizer holds a SandboxSnapshot until the node that holds its snapshot has deleted
// it, blobs and all (ADR 0169 item 4).
const SnapshotFinalizer = "sandbox.garam.sh/snapshot"

// ConditionReady is a SandboxSnapshot's condition: True once its snapshot is stored on a node and
// can be restored, False when taking it failed, which is not tried again.
const ConditionReady = "Ready"

// The reasons of a SandboxSnapshot's Ready condition.
const (
	// ReasonTaken is a snapshot stored on the node its status names.
	ReasonTaken = "Taken"
	// ReasonDeviceAttached is a Sandbox whose Pod asks for a device, which is passed to the VM by
	// VFIO and has no snapshot (ADR 0118 item 14).
	ReasonDeviceAttached = "DeviceAttached"
	// ReasonClaimMounted is a Sandbox whose Pod mounts a PersistentVolumeClaim, whose disk a VM
	// restored from the snapshot would write to beside the first (ADR 0221 item 17).
	ReasonClaimMounted = "ClaimMounted"
	// ReasonEngineInside is a Sandbox marked by AnnotationEngineInside, whose VM may hold a login that
	// is not to be taken out of it.
	ReasonEngineInside = "EngineInside"
	// ReasonVMNotRunning is a Sandbox whose VM is not running or sleeping, so there is nothing
	// to snapshot.
	ReasonVMNotRunning = "VMNotRunning"
	// ReasonSnapshotFailed is a snapshot the node's micad refused or failed to take; the message
	// is micad's.
	ReasonSnapshotFailed = "SnapshotFailed"
)

// SandboxSnapshot is the one name a caller has for a snapshot of a Sandbox's VM: creating one
// takes the snapshot, listing them lists the snapshots, deleting one deletes the snapshot, and a
// Sandbox annotated with AnnotationFromSnapshot is created from one (ADR 0118 item 8). It is
// namespaced; the node agent of the node that runs the Sandbox takes it and writes its status.
type SandboxSnapshot struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`

	Spec   SandboxSnapshotSpec   `json:"spec"`
	Status SandboxSnapshotStatus `json:"status,omitzero"`
}

// SandboxSnapshotSpec is what a SandboxSnapshot is of. It does not change once created.
type SandboxSnapshotSpec struct {
	// SandboxName is the Sandbox, in the SandboxSnapshot's namespace, whose VM is snapshotted.
	SandboxName string `json:"sandboxName"`
}

// SandboxSnapshotStatus is where a SandboxSnapshot's snapshot is and whether it can be restored.
type SandboxSnapshotStatus struct {
	// Node is the node whose micad holds the snapshot; while snapshots are stored on the node, a
	// Sandbox created from it runs there.
	Node string `json:"node,omitempty"`
	// Handler is the containerd runtime handler, the RuntimeClass, of the micad that holds it; a
	// Sandbox created from it runs under the same.
	Handler string `json:"handler,omitempty"`
	// SnapshotID is the snapshot's identifier on that micad.
	SnapshotID string `json:"snapshotID,omitempty"`
	// Digest is the digest of the snapshot's OCI manifest, its reference (ADR 0150 item 5).
	Digest string `json:"digest,omitempty"`
	// ImageDigest is the digest of the image the snapshotted VM runs; a Sandbox created from it
	// pins the same.
	ImageDigest string `json:"imageDigest,omitempty"`
	// Images are the image digests of the Pod's containers the snapshotted VM runs, by their
	// Kubernetes names; a Sandbox created from it pins the same by name (ADR 0193 item 6.4).
	Images map[string]string `json:"images,omitempty"`
	// Limits are the CPU and memory limits the Pod of the snapshotted VM declared; a Sandbox
	// created from it declares the same. Absent where the node does not know the VM's.
	Limits *PodLimits `json:"limits,omitempty"`
	// SizeBytes is the disk space the node's files for the snapshot occupy, as micad counts it.
	SizeBytes int64 `json:"sizeBytes,omitempty"`
	// TakenAt is when the snapshot was stored.
	TakenAt *metav1.Time `json:"takenAt,omitempty"`
	// Conditions holds ConditionReady.
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// PodLimits are the CPU and memory limits a Pod declares, which size its VM.
type PodLimits struct {
	// Pod are the limits of the Pod's own resources.
	Pod Limits `json:"pod,omitzero"`
	// Containers are each container's, init containers included, by name.
	Containers map[string]Limits `json:"containers,omitempty"`
}

// Limits are a CPU and a memory limit as quantities, each empty where none is declared.
type Limits struct {
	CPU    string `json:"cpu,omitempty"`
	Memory string `json:"memory,omitempty"`
}

// Ready answers whether s's snapshot is stored and can be restored.
func (s *SandboxSnapshot) Ready() bool {
	for _, c := range s.Status.Conditions {
		if c.Type == ConditionReady {
			return c.Status == metav1.ConditionTrue && s.Status.Digest != ""
		}
	}
	return false
}

// SandboxSnapshotList is a list of SandboxSnapshot.
type SandboxSnapshotList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata"`

	Items []SandboxSnapshot `json:"items"`
}

// DeepCopyInto copies s into out.
func (s *SandboxSnapshot) DeepCopyInto(out *SandboxSnapshot) {
	*out = *s
	s.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	s.Status.DeepCopyInto(&out.Status)
}

// DeepCopy is a copy of s.
func (s *SandboxSnapshot) DeepCopy() *SandboxSnapshot {
	if s == nil {
		return nil
	}
	out := new(SandboxSnapshot)
	s.DeepCopyInto(out)
	return out
}

// DeepCopyObject is a copy of s as a runtime.Object.
func (s *SandboxSnapshot) DeepCopyObject() runtime.Object { return s.DeepCopy() }

// DeepCopyInto copies s into out.
func (s *SandboxSnapshotStatus) DeepCopyInto(out *SandboxSnapshotStatus) {
	*out = *s
	if s.Limits != nil {
		out.Limits = &PodLimits{Pod: s.Limits.Pod, Containers: maps.Clone(s.Limits.Containers)}
	}
	if s.TakenAt != nil {
		out.TakenAt = s.TakenAt.DeepCopy()
	}
	if s.Conditions != nil {
		out.Conditions = make([]metav1.Condition, len(s.Conditions))
		for i := range s.Conditions {
			s.Conditions[i].DeepCopyInto(&out.Conditions[i])
		}
	}
}

// DeepCopyInto copies l into out.
func (l *SandboxSnapshotList) DeepCopyInto(out *SandboxSnapshotList) {
	*out = *l
	l.ListMeta.DeepCopyInto(&out.ListMeta)
	if l.Items != nil {
		out.Items = make([]SandboxSnapshot, len(l.Items))
		for i := range l.Items {
			l.Items[i].DeepCopyInto(&out.Items[i])
		}
	}
}

// DeepCopy is a copy of l.
func (l *SandboxSnapshotList) DeepCopy() *SandboxSnapshotList {
	if l == nil {
		return nil
	}
	out := new(SandboxSnapshotList)
	l.DeepCopyInto(out)
	return out
}

// DeepCopyObject is a copy of l as a runtime.Object.
func (l *SandboxSnapshotList) DeepCopyObject() runtime.Object { return l.DeepCopy() }

// HasFinalizer answers whether s carries SnapshotFinalizer.
func (s *SandboxSnapshot) HasFinalizer() bool {
	return slices.Contains(s.Finalizers, SnapshotFinalizer)
}
