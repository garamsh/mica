package runtimeapifake

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"

	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// snapshot is a snapshot the fake node holds: what List snapshots reports, the Machine it
// restores as, and the request that took it.
type snapshot struct {
	pb      *v1alpha2.Snapshot
	machine *v1alpha2.Machine
	// user is the source Machine's user, which a Machine restored from the snapshot runs as.
	user string
	env  map[string]string
	// containers are the requests that made the source Machine's containers, by name.
	containers map[string]*v1alpha2.CreateContainerRequest
	// execs are the commands of the guest and of each container, by its name, which go on in a Machine
	// restored from the snapshot.
	execs map[string]map[string]*guestExec
	// claims are the disk and generation of each claim volume, by name.
	claims  map[string]claimMark
	created proto.Message
	request string
}

// SnapshotMachine implements v1alpha2.RuntimeServiceServer. The snapshot's digest is the SHA-256
// of what it records and of the Machine it restores as.
func (s *Server) SnapshotMachine(_ context.Context, req *v1alpha2.SnapshotMachineRequest) (*v1alpha2.SnapshotMachineResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, err.Error())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.capable(v1alpha2.Capability_CAPABILITY_SNAPSHOT) {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_UNSUPPORTED, "the Driver cannot snapshot a Machine")
	}
	if snap, ok := s.snapshots[req.GetSnapshotId()]; ok {
		if snap.request != req.GetRequestId() || !proto.Equal(snap.created, req) {
			return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "snapshot "+req.GetSnapshotId()+" exists with another request ID or of another Machine")
		}
		return &v1alpha2.SnapshotMachineResponse{SnapshotId: snap.pb.GetId(), Digest: snap.pb.GetDigest()}, nil
	}
	m, err := s.lookup(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	if m.pb.GetOsBoot() != nil {
		return nil, osFormRefusal(m)
	}
	if !m.running() {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+m.pb.GetId()+" is "+m.pb.GetState().String()+", not Running or Paused")
	}
	if m.pb.GetHostDirectory() != nil {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+m.pb.GetId()+" shares a host directory, which a snapshot cannot hold")
	}
	if len(claimsOf(m.pb)) > 0 && m.pb.GetState() != v1alpha2.MachineState_MACHINE_STATE_PAUSED {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+m.pb.GetId()+" has a claim volume, so it is snapshotted while Paused")
	}
	pb := &v1alpha2.Snapshot{
		Id: req.GetSnapshotId(), MachineId: m.pb.GetId(), ImageDigest: m.pb.GetImageDigest(),
		Driver: proto.CloneOf(m.pb.GetDriver()), CpuModel: cpuModel, RootDiskBytes: m.pb.GetRootDiskBytes(),
		KernelDigest: m.pb.GetKernelDigest(), Kernel: m.pb.GetKernel(), CreatedAt: timestampOf(s.now()),
	}
	for _, a := range m.pb.GetDisks() {
		pb.Disks = append(pb.Disks, &v1alpha2.SnapshotDisk{DiskId: a.GetDiskId(), ReadOnly: a.GetReadOnly(), SizeBytes: s.disks[a.GetDiskId()].pb.GetSizeBytes(), MountPath: a.GetMountPath()})
	}
	state, err := proto.MarshalOptions{Deterministic: true}.Marshal(m.pb)
	if err != nil {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_FAILED, err.Error())
	}
	manifest, err := proto.MarshalOptions{Deterministic: true}.Marshal(pb)
	if err != nil {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_FAILED, err.Error())
	}
	sum := sha256.Sum256(append(manifest, state...))
	pb.Digest = "sha256:" + hex.EncodeToString(sum[:])
	pb.SizeBytes = uint64(len(state))
	requests := map[string]*v1alpha2.CreateContainerRequest{}
	for name, c := range m.containers {
		requests[name] = proto.CloneOf(c.created)
	}
	s.snapshots[pb.GetId()] = &snapshot{pb: pb, machine: proto.CloneOf(m.pb), user: m.user, env: maps.Clone(m.env), containers: requests, execs: heldExecs(m), claims: s.markClaims(m.pb), created: proto.CloneOf(req), request: req.GetRequestId()}
	return &v1alpha2.SnapshotMachineResponse{SnapshotId: pb.GetId(), Digest: pb.GetDigest()}, nil
}

// heldExecs answers the commands a snapshot of m holds, as they are now. s.mu is held.
func heldExecs(m *machine) map[string]map[string]*guestExec {
	held := map[string]map[string]*guestExec{}
	hold := func(container string, sc *guestScope) {
		held[container] = map[string]*guestExec{}
		for id, e := range sc.execs {
			held[container][id] = e.clone()
		}
	}
	hold("", &m.guestScope)
	for name, c := range m.containers {
		hold(name, &c.guestScope)
	}
	return held
}

// RestoreMachine implements v1alpha2.RuntimeServiceServer: a new Machine, Running, with the
// snapshot's spec and annotations, the request's network policy and cgroup, exactly the snapshot's
// disks, each held by no Machine and of the size the snapshot recorded, and its layers, each still in
// the node's layer directory.
func (s *Server) RestoreMachine(_ context.Context, req *v1alpha2.RestoreMachineRequest) (*v1alpha2.RestoreMachineResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, err.Error())
	}
	if err := checkMachineID(req.GetMachineId()); err != nil {
		return nil, err
	}
	if err := req.GetNetworkPolicy().Validate(); err != nil {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, err.Error())
	}
	if req.GetCgroup() != "" {
		if _, err := v1alpha2.CgroupPath(req.GetCgroup()); err != nil {
			return nil, invalid("cgroup: " + err.Error())
		}
	}
	if req.GetHostname() != "" {
		if err := v1alpha2.CheckHostname(req.GetHostname()); err != nil {
			return nil, invalid("hostname: " + err.Error())
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.capable(v1alpha2.Capability_CAPABILITY_SNAPSHOT) {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_UNSUPPORTED, "the Driver cannot restore a snapshot")
	}
	if m, ok := s.machines[req.GetMachineId()]; ok {
		pb, err := repeat(m, req.GetRequestId(), req)
		if err != nil {
			return nil, err
		}
		return &v1alpha2.RestoreMachineResponse{Machine: pb}, nil
	}
	snap, err := s.resolve(req.GetSnapshotId(), req.GetSnapshotDigest())
	if err != nil {
		return nil, err
	}
	if err := s.startable(nil); err != nil {
		return nil, err
	}
	root := req.GetMachineId() + "-root"
	if _, ok := s.disks[root]; ok {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "disk "+root+" exists")
	}
	for _, sd := range snap.pb.GetDisks() {
		d, ok := s.disks[sd.GetDiskId()]
		switch {
		case !ok:
			return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "disk "+sd.GetDiskId()+" of the snapshot is not on the node")
		case d.pb.GetHolderMachineId() != "":
			return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "disk "+sd.GetDiskId()+" of the snapshot is held by Machine "+d.pb.GetHolderMachineId())
		case d.pb.GetSizeBytes() != sd.GetSizeBytes():
			return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "disk "+sd.GetDiskId()+" of the snapshot changed since it was taken")
		}
	}
	for _, l := range snap.machine.GetLayers() {
		if _, ok := s.layers[l.GetDigest()]; !ok {
			return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "layer "+l.GetDigest()+" of the snapshot is not in the node's layer directory")
		}
	}
	pb := proto.CloneOf(snap.machine)
	pb.Id = req.GetMachineId()
	if err := s.placeClaims(pb, snap.claims, req.GetClaims()); err != nil {
		return nil, err
	}
	address, routed, err := s.network("", "", req.GetRoutedPrefixes())
	if err != nil {
		return nil, err
	}
	if err := s.takeClaims(pb); err != nil {
		return nil, err
	}
	pb.Addresses = nil
	if address != "" {
		pb.Addresses = []string{address}
	}
	pb.RoutedPrefixes = routed
	pb.State = v1alpha2.MachineState_MACHINE_STATE_RUNNING
	pb.VmmVersion = DriverVersion
	pb.NetworkPolicy = proto.CloneOf(req.GetNetworkPolicy())
	if pb.NetworkPolicy == nil {
		pb.NetworkPolicy = &v1alpha2.NetworkPolicy{}
	}
	pb.Cgroup = req.GetCgroup()
	pb.Fenced = false
	pb.FenceLapsedAt = nil
	pb.LastFailureReason = ""
	m := &machine{pb: pb, guestScope: newScope(snap.user, maps.Clone(snap.env), pb.GetWorkingDir(), pb.GetImageDigest()), created: proto.CloneOf(req), request: req.GetRequestId()}
	s.restoreContainers(m, snap.containers)
	for container, execs := range snap.execs {
		if sc, err := m.scope(container); err == nil {
			for id, e := range execs {
				if id != entrypointExec {
					sc.execs[id] = e.clone()
				}
			}
		}
	}
	s.machines[pb.GetId()] = m
	s.disks[root] = &disk{pb: &v1alpha2.Disk{Id: root, SizeBytes: pb.GetRootDiskBytes(), HolderMachineId: pb.GetId(), Filesystem: v1alpha2.Filesystem_FILESYSTEM_EXT4}}
	for _, a := range pb.GetDisks() {
		s.disks[a.GetDiskId()].pb.HolderMachineId = pb.GetId()
	}
	s.emitState(pb.GetId(), v1alpha2.MachineState_MACHINE_STATE_RUNNING)
	return &v1alpha2.RestoreMachineResponse{Machine: proto.CloneOf(pb)}, nil
}

// resolve finds the snapshot a restore names by identifier, digest or both. s.mu is held.
func (s *Server) resolve(id, digest string) (*snapshot, error) {
	if id == "" {
		for _, snap := range s.snapshots {
			if snap.pb.GetDigest() == digest {
				return snap, nil
			}
		}
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "no snapshot of digest "+digest)
	}
	snap, ok := s.snapshots[id]
	switch {
	case !ok:
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "no snapshot "+id)
	case digest != "" && snap.pb.GetDigest() != digest:
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "snapshot "+id+" has another digest")
	}
	return snap, nil
}

// ListSnapshots implements v1alpha2.RuntimeServiceServer.
func (s *Server) ListSnapshots(context.Context, *v1alpha2.ListSnapshotsRequest) (*v1alpha2.ListSnapshotsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	resp := &v1alpha2.ListSnapshotsResponse{}
	for _, snap := range sortedValues(s.snapshots) {
		resp.Snapshots = append(resp.Snapshots, proto.CloneOf(snap.pb))
	}
	return resp, nil
}

// DeleteSnapshot implements v1alpha2.RuntimeServiceServer. A call of the fake holds the node for
// its whole length, so no Snapshot or Restore is using a snapshot when it is deleted.
func (s *Server) DeleteSnapshot(_ context.Context, req *v1alpha2.DeleteSnapshotRequest) (*v1alpha2.DeleteSnapshotResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap, err := s.resolve(req.GetSnapshotId(), req.GetSnapshotDigest())
	switch {
	case v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND:
		return &v1alpha2.DeleteSnapshotResponse{}, nil
	case err != nil:
		return nil, err
	}
	delete(s.snapshots, snap.pb.GetId())
	return &v1alpha2.DeleteSnapshotResponse{}, nil
}
