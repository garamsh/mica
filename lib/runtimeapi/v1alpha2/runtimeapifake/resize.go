package runtimeapifake

import (
	"bytes"
	"context"

	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// diskSnapshot is a disk snapshot the fake node holds and the request that took it.
type diskSnapshot struct {
	pb      *v1alpha2.DiskSnapshot
	request string
	// data is the disk's bytes when it was snapshotted, as disk.data holds them.
	data []byte
}

// SnapshotDisk implements v1alpha2.RuntimeServiceServer. A snapshot is the disk's size, filesystem
// and bytes.
func (s *Server) SnapshotDisk(_ context.Context, req *v1alpha2.SnapshotDiskRequest) (*v1alpha2.SnapshotDiskResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, invalid(err.Error())
	}
	if err := checkDiskID(req.GetSnapshotId()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if snap, ok := s.diskSnapshots[req.GetSnapshotId()]; ok {
		if snap.request != req.GetRequestId() || snap.pb.GetDiskId() != req.GetDiskId() {
			return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "disk snapshot "+req.GetSnapshotId()+" exists under another request ID or disk")
		}
		return &v1alpha2.SnapshotDiskResponse{DiskSnapshot: proto.CloneOf(snap.pb)}, nil
	}
	d, ok := s.disks[req.GetDiskId()]
	if !ok {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "no disk "+req.GetDiskId())
	}
	if m, held := s.machines[d.pb.GetHolderMachineId()]; held && m.pb.GetState() == v1alpha2.MachineState_MACHINE_STATE_FAULTED {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "disk "+req.GetDiskId()+" is held by a Faulted Machine")
	}
	snap := &diskSnapshot{
		pb: &v1alpha2.DiskSnapshot{
			Id: req.GetSnapshotId(), DiskId: req.GetDiskId(), SizeBytes: d.pb.GetSizeBytes(),
			Filesystem: d.pb.GetFilesystem(), CreatedAt: timestampOf(s.now()),
		},
		request: req.GetRequestId(),
		data:    bytes.Clone(d.data),
	}
	s.diskSnapshots[req.GetSnapshotId()] = snap
	return &v1alpha2.SnapshotDiskResponse{DiskSnapshot: proto.CloneOf(snap.pb)}, nil
}

// ListDiskSnapshots implements v1alpha2.RuntimeServiceServer.
func (s *Server) ListDiskSnapshots(context.Context, *v1alpha2.ListDiskSnapshotsRequest) (*v1alpha2.ListDiskSnapshotsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	resp := &v1alpha2.ListDiskSnapshotsResponse{}
	for _, snap := range sortedValues(s.diskSnapshots) {
		resp.DiskSnapshots = append(resp.DiskSnapshots, proto.CloneOf(snap.pb))
	}
	return resp, nil
}

// DeleteDiskSnapshot implements v1alpha2.RuntimeServiceServer: a snapshot the node does not hold
// is already deleted.
func (s *Server) DeleteDiskSnapshot(_ context.Context, req *v1alpha2.DeleteDiskSnapshotRequest) (*v1alpha2.DeleteDiskSnapshotResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.diskSnapshots, req.GetSnapshotId())
	return &v1alpha2.DeleteDiskSnapshotResponse{}, nil
}

// ResizeDisk implements v1alpha2.RuntimeServiceServer: a disk only grows, never a root disk, and
// a Running Machine's only on a Driver with the disk resize capability.
func (s *Server) ResizeDisk(_ context.Context, req *v1alpha2.ResizeDiskRequest) (*v1alpha2.ResizeDiskResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.disks[req.GetDiskId()]
	if !ok {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "no disk "+req.GetDiskId())
	}
	holder := d.pb.GetHolderMachineId()
	if holder != "" && req.GetDiskId() == holder+"-root" {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "disk "+req.GetDiskId()+" is a Machine's root disk")
	}
	if req.GetSizeBytes() < d.pb.GetSizeBytes() {
		return nil, invalid("a disk only grows")
	}
	if m, held := s.machines[holder]; held {
		switch m.pb.GetState() {
		case v1alpha2.MachineState_MACHINE_STATE_CREATED, v1alpha2.MachineState_MACHINE_STATE_STOPPED:
		case v1alpha2.MachineState_MACHINE_STATE_RUNNING:
			if !s.capable(v1alpha2.Capability_CAPABILITY_DISK_RESIZE) {
				return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "the Driver cannot grow a Running Machine's disk")
			}
			if i := attachment(m, req.GetDiskId()); i >= 0 && m.pb.GetDisks()[i].GetReadOnly() {
				return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "disk "+req.GetDiskId()+" is attached read-only")
			}
		default:
			return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "disk "+req.GetDiskId()+" is held by a Machine that is "+m.pb.GetState().String())
		}
	}
	d.pb.SizeBytes = req.GetSizeBytes()
	return &v1alpha2.ResizeDiskResponse{}, nil
}

// ceilingOf is the ceiling a Machine has: each figure set, or the resources' where it is not.
func ceilingOf(resources, ceiling *v1alpha2.Resources) *v1alpha2.Resources {
	out := &v1alpha2.Resources{CpuCount: ceiling.GetCpuCount(), MemoryBytes: ceiling.GetMemoryBytes()}
	if out.CpuCount == 0 {
		out.CpuCount = resources.GetCpuCount()
	}
	if out.MemoryBytes == 0 {
		out.MemoryBytes = resources.GetMemoryBytes()
	}
	return out
}

// SetResources implements v1alpha2.RuntimeServiceServer. A figure the Driver cannot resize live
// has its ceiling equal to its resources; a Running Machine changes only a figure the Driver can
// resize live, and its ceiling not at all.
func (s *Server) SetResources(_ context.Context, req *v1alpha2.SetResourcesRequest) (*v1alpha2.SetResourcesResponse, error) {
	target, asked := req.GetTarget(), req.GetResourceCeiling()
	if target.GetCpuCount() == 0 || target.GetMemoryBytes() == 0 {
		return nil, invalid("the target needs at least one vCPU and some memory")
	}
	if target.GetMemoryBytes()%(2<<20) != 0 || asked.GetMemoryBytes()%(2<<20) != 0 {
		return nil, invalid("a memory figure is not a multiple of 2 MiB")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.lookup(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	state, current := m.pb.GetState(), m.pb.GetResources()
	ceiling := ceilingOf(current, m.pb.GetResourceCeiling())
	if asked.GetCpuCount() != 0 {
		ceiling.CpuCount = asked.GetCpuCount()
	}
	if asked.GetMemoryBytes() != 0 {
		ceiling.MemoryBytes = asked.GetMemoryBytes()
	}
	cpuLive, memoryLive := s.capable(v1alpha2.Capability_CAPABILITY_CPU_RESIZE), s.capable(v1alpha2.Capability_CAPABILITY_MEMORY_RESIZE)
	switch {
	case !cpuLive && asked.GetCpuCount() != 0 && asked.GetCpuCount() != target.GetCpuCount(),
		!memoryLive && asked.GetMemoryBytes() != 0 && asked.GetMemoryBytes() != target.GetMemoryBytes():
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_UNSUPPORTED, "the Driver cannot resize a figure live, so its ceiling is its resources")
	}
	if !cpuLive {
		ceiling.CpuCount = target.GetCpuCount()
	}
	if !memoryLive {
		ceiling.MemoryBytes = target.GetMemoryBytes()
	}
	if target.GetCpuCount() > ceiling.GetCpuCount() || target.GetMemoryBytes() > ceiling.GetMemoryBytes() {
		return nil, invalid("the target is above the resource ceiling")
	}
	switch state {
	case v1alpha2.MachineState_MACHINE_STATE_PAUSED:
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+req.GetMachineId()+" is Paused")
	case v1alpha2.MachineState_MACHINE_STATE_RUNNING:
		switch {
		case target.GetCpuCount() != current.GetCpuCount() && !cpuLive,
			target.GetMemoryBytes() != current.GetMemoryBytes() && !memoryLive:
			return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_UNSUPPORTED, "the Driver cannot resize a Running Machine's figure")
		case !proto.Equal(ceiling, ceilingOf(current, m.pb.GetResourceCeiling())):
			return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "a Running Machine's ceiling does not change")
		}
	}
	m.pb.Resources = proto.CloneOf(target)
	m.pb.ResourceCeiling = ceiling
	return &v1alpha2.SetResourcesResponse{Resources: proto.CloneOf(target), ResourceCeiling: proto.CloneOf(ceiling)}, nil
}

// RemoveImage implements v1alpha2.RuntimeServiceServer: an image a Machine or a snapshot
// references stays, and one the node does not hold is already removed.
func (s *Server) RemoveImage(_ context.Context, req *v1alpha2.RemoveImageRequest) (*v1alpha2.RemoveImageResponse, error) {
	if req.GetDigest() == "" {
		return nil, invalid("the image digest is empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.machines {
		if m.pb.GetImageDigest() == req.GetDigest() {
			return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+m.pb.GetId()+" references image "+req.GetDigest())
		}
	}
	for _, snap := range s.snapshots {
		if snap.pb.GetImageDigest() == req.GetDigest() {
			return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "snapshot "+snap.pb.GetId()+" references image "+req.GetDigest())
		}
	}
	delete(s.images, req.GetDigest())
	return &v1alpha2.RemoveImageResponse{}, nil
}
