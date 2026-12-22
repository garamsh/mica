package runtimeapifake

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// disk is a disk the fake node holds: a root disk, whose request is empty, or one a client
// created, with the request that made it.
type disk struct {
	pb      *v1alpha2.Disk
	created proto.Message
	request string
	// data is the disk's bytes from offset 0; every byte past it, up to the size, is zero.
	data []byte
	// digest is the SHA-256 in hex a disk made from a stream was made with, empty for any other.
	digest string
}

// maxContents is the most bytes Create disk writes from a request's contents.
const maxContents = 1 << 20

func checkDiskID(id string) error {
	if id == "" || id == "." || id == ".." || strings.HasPrefix(id, "tmp-") || len(id) > 255 || strings.ContainsAny(id, "/\x00") {
		return fail(v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, fmt.Sprintf("%q is not a disk identifier", id))
	}
	return nil
}

// CreateDisk implements v1alpha2.RuntimeServiceServer. The fake holds no disk snapshot, so a disk
// made from one names a snapshot the node does not hold.
func (s *Server) CreateDisk(_ context.Context, req *v1alpha2.CreateDiskRequest) (*v1alpha2.CreateDiskResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, err.Error())
	}
	if err := checkDiskID(req.GetDiskId()); err != nil {
		return nil, err
	}
	fs := req.GetFilesystem()
	if fs == v1alpha2.Filesystem_FILESYSTEM_UNSPECIFIED {
		fs = v1alpha2.Filesystem_FILESYSTEM_EXT4
	}
	if _, known := v1alpha2.Filesystem_name[int32(fs)]; !known {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "the filesystem is unknown")
	}
	size := req.GetSizeBytes()
	if contents := req.GetContents(); len(contents) > 0 {
		switch {
		case len(contents) > maxContents:
			return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "the contents are above 1 MiB")
		case req.GetFilesystem() != v1alpha2.Filesystem_FILESYSTEM_NONE || req.GetFromSnapshotId() != "":
			return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "contents need the filesystem none and no snapshot")
		case size == 0:
			size = (uint64(len(contents)) + 511) / 512 * 512
		case size < uint64(len(contents)):
			return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "the size is below the contents' length")
		}
	}
	if size == 0 {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "the size is zero")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if d, ok := s.disks[req.GetDiskId()]; ok {
		if d.request != req.GetRequestId() || !proto.Equal(d.created, req) {
			return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "disk "+req.GetDiskId()+" exists with another request ID or other parameters, or is a root disk")
		}
		return &v1alpha2.CreateDiskResponse{Disk: proto.CloneOf(d.pb)}, nil
	}
	if id := req.GetFromSnapshotId(); id != "" {
		snap, ok := s.diskSnapshots[id]
		switch {
		case !ok:
			return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "the node holds no disk snapshot "+id)
		case req.GetFilesystem() != v1alpha2.Filesystem_FILESYSTEM_UNSPECIFIED && req.GetFilesystem() != snap.pb.GetFilesystem():
			return nil, invalid("the filesystem is not the disk snapshot's")
		case size < snap.pb.GetSizeBytes():
			return nil, invalid("the size is below the disk snapshot's")
		}
		fs = snap.pb.GetFilesystem()
	}
	d := &disk{pb: &v1alpha2.Disk{Id: req.GetDiskId(), SizeBytes: size, Filesystem: fs}, created: proto.CloneOf(req), request: req.GetRequestId(), data: bytes.Clone(req.GetContents())}
	if id := req.GetFromSnapshotId(); id != "" {
		d.data = bytes.Clone(s.diskSnapshots[id].data)
	}
	s.disks[req.GetDiskId()] = d
	return &v1alpha2.CreateDiskResponse{Disk: proto.CloneOf(d.pb)}, nil
}

// ListDisks implements v1alpha2.RuntimeServiceServer.
func (s *Server) ListDisks(context.Context, *v1alpha2.ListDisksRequest) (*v1alpha2.ListDisksResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	resp := &v1alpha2.ListDisksResponse{}
	for _, d := range sortedValues(s.disks) {
		resp.Disks = append(resp.Disks, proto.CloneOf(d.pb))
	}
	return resp, nil
}

// DeleteDisk implements v1alpha2.RuntimeServiceServer.
func (s *Server) DeleteDisk(_ context.Context, req *v1alpha2.DeleteDiskRequest) (*v1alpha2.DeleteDiskResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.disks[req.GetDiskId()]
	if !ok {
		return &v1alpha2.DeleteDiskResponse{}, nil
	}
	if d.pb.GetHolderMachineId() != "" {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "disk "+d.pb.GetId()+" is held by Machine "+d.pb.GetHolderMachineId())
	}
	delete(s.disks, req.GetDiskId())
	return &v1alpha2.DeleteDiskResponse{}, nil
}

// attachable refuses a disk the node does not hold or another Machine holds. s.mu is held.
func (s *Server) attachable(machineID, diskID string) error {
	d, ok := s.disks[diskID]
	switch {
	case !ok:
		return fail(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "no disk "+diskID)
	case d.pb.GetHolderMachineId() != "" && d.pb.GetHolderMachineId() != machineID:
		return fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "disk "+diskID+" is held by Machine "+d.pb.GetHolderMachineId())
	}
	return nil
}

func attachment(m *machine, diskID string) int {
	for i, a := range m.pb.GetDisks() {
		if a.GetDiskId() == diskID {
			return i
		}
	}
	return -1
}

// AttachDisk implements v1alpha2.RuntimeServiceServer. The Driver's hotplug capability is needed
// in every state, since a start plugs each attached disk.
func (s *Server) AttachDisk(_ context.Context, req *v1alpha2.AttachDiskRequest) (*v1alpha2.AttachDiskResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.lookup(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	a := req.GetDisk()
	switch {
	case !s.capable(v1alpha2.Capability_CAPABILITY_DISK_HOTPLUG):
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_UNSUPPORTED, "the Driver cannot attach a disk: it lacks the hotplug capability")
	case m.pb.GetState() == v1alpha2.MachineState_MACHINE_STATE_PAUSED:
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+m.pb.GetId()+" is Paused")
	}
	if i := attachment(m, a.GetDiskId()); i >= 0 {
		if !proto.Equal(m.pb.GetDisks()[i], a) {
			return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "disk "+a.GetDiskId()+" is attached with other parameters")
		}
		return &v1alpha2.AttachDiskResponse{Machine: proto.CloneOf(m.pb)}, nil
	}
	if err := s.attachable(m.pb.GetId(), a.GetDiskId()); err != nil {
		return nil, err
	}
	m.pb.Disks = append(m.pb.Disks, proto.CloneOf(a))
	s.disks[a.GetDiskId()].pb.HolderMachineId = m.pb.GetId()
	return &v1alpha2.AttachDiskResponse{Machine: proto.CloneOf(m.pb)}, nil
}

// DetachDisk implements v1alpha2.RuntimeServiceServer.
func (s *Server) DetachDisk(_ context.Context, req *v1alpha2.DetachDiskRequest) (*v1alpha2.DetachDiskResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.lookup(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	i := attachment(m, req.GetDiskId())
	switch {
	case i < 0:
		return &v1alpha2.DetachDiskResponse{Machine: proto.CloneOf(m.pb)}, nil
	case m.pb.GetState() == v1alpha2.MachineState_MACHINE_STATE_PAUSED:
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+m.pb.GetId()+" is Paused")
	case m.pb.GetState() == v1alpha2.MachineState_MACHINE_STATE_RUNNING && !s.capable(v1alpha2.Capability_CAPABILITY_DISK_HOTPLUG):
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_UNSUPPORTED, "the Driver cannot detach a disk from a Running Machine: it lacks the hotplug capability")
	}
	m.pb.Disks = append(m.pb.Disks[:i:i], m.pb.Disks[i+1:]...)
	if d, ok := s.disks[req.GetDiskId()]; ok {
		d.pb.HolderMachineId = ""
	}
	return &v1alpha2.DetachDiskResponse{Machine: proto.CloneOf(m.pb)}, nil
}
