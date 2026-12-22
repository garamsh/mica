package node

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// memoryStep is the unit a Machine's memory is a multiple of: micad refuses
// any other figure (ADR 0029).
const memoryStep = 2 << 20

// diskStep is the unit a root disk's size is rounded down to, a multiple of
// the 512-byte sector each Driver reads a disk in.
const diskStep = 1 << 20

// MachineDefaults is what a container's VM takes where its Pod states no
// figure: the vCPUs without a CPU limit, the memory without a memory limit,
// and the root disk without an ephemeral-storage limit or request.
type MachineDefaults struct {
	VCPUs         uint32
	MemoryBytes   uint64
	RootDiskBytes uint64
}

// DefaultMachineDefaults are the node agent's defaults until
// SetMachineSizing sets others.
var DefaultMachineDefaults = MachineDefaults{VCPUs: 1, MemoryBytes: 1 << 30, RootDiskBytes: 16 << 30}

// Validate refuses a figure of zero, memory that is not a multiple of 2 MiB,
// and a root disk that is not a multiple of 1 MiB.
func (d MachineDefaults) Validate() error {
	switch {
	case d.VCPUs == 0:
		return errors.New("the default vCPUs are zero")
	case d.MemoryBytes == 0 || d.MemoryBytes%memoryStep != 0:
		return fmt.Errorf("the default memory of %d bytes is not a positive multiple of 2 MiB", d.MemoryBytes)
	case d.RootDiskBytes == 0 || d.RootDiskBytes%diskStep != 0:
		return fmt.Errorf("the default root disk of %d bytes is not a positive multiple of 1 MiB", d.RootDiskBytes)
	}
	return nil
}

// SetMachineSizing sets the figures a container's VM takes where its Pod
// states none, and the reader of the Pod's ephemeral storage, which sizes the
// root disk; with pods nil every root disk takes the default. It is called
// before the shim API is served.
func (s *Shim) SetMachineSizing(defaults MachineDefaults, pods PodReader) error {
	if err := defaults.Validate(); err != nil {
		return err
	}
	s.defaults, s.pods = defaults, pods
	return nil
}

// machineSize is what a container's VM is made with.
type machineSize struct {
	resources     *v1alpha2.Resources
	rootDiskBytes uint64
}

// sizeOf answers the size of a container's VM: its vCPUs and memory from its
// spec's limits, its root disk from its container's ephemeral-storage limit or
// else request in the Pod the API server holds, each figure the spec or Pod
// does not state taken from the defaults.
func (s *Shim) sizeOf(ctx context.Context, spec *ociSpec) (machineSize, error) {
	vcpus, memory, err := spec.limits()
	if err != nil {
		return machineSize{}, err
	}
	disk, err := s.ephemeralStorage(ctx, spec)
	if err != nil {
		return machineSize{}, err
	}
	if vcpus == 0 {
		vcpus = s.defaults.VCPUs
	}
	if memory == 0 {
		memory = s.defaults.MemoryBytes
	}
	if disk == 0 {
		disk = s.defaults.RootDiskBytes
	}
	return machineSize{resources: &v1alpha2.Resources{CpuCount: vcpus, MemoryBytes: memory}, rootDiskBytes: disk}, nil
}

// errSizeNotRead is a Pod whose ephemeral storage could not be read: the
// create is refused as unavailable, and the kubelet tries it again.
var errSizeNotRead = errors.New("the Pod's ephemeral storage, which sizes the VM's root disk, was not read")

// ephemeralStorage answers the ephemeral-storage limit, or else request, of
// the spec's container in its Pod, rounded down to 1 MiB; zero where the Pod
// states neither or no reader is set.
func (s *Shim) ephemeralStorage(ctx context.Context, spec *ociSpec) (uint64, error) {
	p, name := spec.pod(), spec.Annotations[annotationContainerName]
	if s.pods == nil || p.Namespace == "" || p.Name == "" || name == "" {
		return 0, nil
	}
	pod, err := s.pods.Pod(ctx, p.Namespace, p.Name)
	if err != nil {
		return 0, fmt.Errorf("%w: %s/%s: %v", errSizeNotRead, p.Namespace, p.Name, err)
	}
	if p.UID != "" && pod.UID != p.UID {
		return 0, fmt.Errorf("%w: %s/%s is another Pod than uid %s", errSizeNotRead, p.Namespace, p.Name, p.UID)
	}
	for _, c := range pod.Spec.Containers {
		if c.Name != name {
			continue
		}
		q, ok := c.Resources.Limits[corev1.ResourceEphemeralStorage]
		if !ok {
			q = c.Resources.Requests[corev1.ResourceEphemeralStorage]
		}
		if v := q.Value(); v > 0 {
			return uint64(v) / diskStep * diskStep, nil
		}
		return 0, nil
	}
	return 0, nil
}
