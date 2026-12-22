package api

import (
	"context"

	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// target names the Machine of a request, which every call except the creating
// one and the reads of all Machines needs.
func target(id string) (machine.MachineID, error) {
	if id == "" {
		return "", rejected("machine_id is empty")
	}
	return machine.MachineID(id), nil
}

// view reads the Machine back as the response to a call that changed it.
func (s *Server) view(ctx context.Context, id machine.MachineID) (*v1alpha2.Machine, error) {
	m, err := s.machines.Inspect(ctx, id)
	if err != nil {
		return nil, status(err)
	}
	return machineToWire(m), nil
}

func (s *Server) CreateMachine(ctx context.Context, req *v1alpha2.CreateMachineRequest) (*v1alpha2.CreateMachineResponse, error) {
	spec, err := specOf(req)
	if err != nil {
		return nil, rejected("%v", err)
	}
	id := machine.MachineID(req.GetMachineId())
	if err := s.machines.Create(ctx, id, machine.RequestID(req.GetRequestId()), spec); err != nil {
		return nil, status(err)
	}
	m, err := s.view(ctx, id)
	return &v1alpha2.CreateMachineResponse{Machine: m}, err
}

func (s *Server) StartMachine(ctx context.Context, req *v1alpha2.StartMachineRequest) (*v1alpha2.StartMachineResponse, error) {
	id, err := target(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	var update *machine.RunUpdate
	if u := req.GetRunUpdate(); u != nil {
		update = &machine.RunUpdate{Env: envOf(u.GetEnv()), Files: filesOf(u.GetFiles())}
	}
	switch h := req.GetHardware(); {
	case h != nil:
		err = s.machines.StartWithHardware(ctx, id, update, machine.Hardware{NestedVirtualization: h.GetNestedVirtualization()})
	case update != nil:
		err = s.machines.StartWith(ctx, id, *update)
	default:
		err = s.machines.Start(ctx, id)
	}
	if err != nil {
		return nil, status(err)
	}
	m, err := s.view(ctx, id)
	return &v1alpha2.StartMachineResponse{Machine: m}, err
}

func (s *Server) StopMachine(ctx context.Context, req *v1alpha2.StopMachineRequest) (*v1alpha2.StopMachineResponse, error) {
	id, err := target(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	if g := req.GetGracePeriod(); g != nil {
		if err := g.CheckValid(); err != nil {
			return nil, rejected("grace_period: %v", err)
		}
		if g.AsDuration() < 0 {
			return nil, rejected("grace_period is negative")
		}
	}
	if err := s.machines.Stop(ctx, id, req.GetGracePeriod().AsDuration()); err != nil {
		return nil, status(err)
	}
	m, err := s.view(ctx, id)
	return &v1alpha2.StopMachineResponse{Machine: m}, err
}

func (s *Server) PauseMachine(ctx context.Context, req *v1alpha2.PauseMachineRequest) (*v1alpha2.PauseMachineResponse, error) {
	id, err := target(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	if err := s.machines.Pause(ctx, id); err != nil {
		return nil, status(err)
	}
	m, err := s.view(ctx, id)
	return &v1alpha2.PauseMachineResponse{Machine: m}, err
}

func (s *Server) ResumeMachine(ctx context.Context, req *v1alpha2.ResumeMachineRequest) (*v1alpha2.ResumeMachineResponse, error) {
	id, err := target(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	if err := s.machines.Resume(ctx, id); err != nil {
		return nil, status(err)
	}
	m, err := s.view(ctx, id)
	return &v1alpha2.ResumeMachineResponse{Machine: m}, err
}

func (s *Server) DeleteMachine(ctx context.Context, req *v1alpha2.DeleteMachineRequest) (*v1alpha2.DeleteMachineResponse, error) {
	id, err := target(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	if err := s.machines.Delete(ctx, id); err != nil {
		return nil, status(err)
	}
	return &v1alpha2.DeleteMachineResponse{}, nil
}

func (s *Server) SnapshotMachine(ctx context.Context, req *v1alpha2.SnapshotMachineRequest) (*v1alpha2.SnapshotMachineResponse, error) {
	id, err := target(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	snapshot := machine.SnapshotID(req.GetSnapshotId())
	if err := s.machines.Snapshot(ctx, id, snapshot, machine.RequestID(req.GetRequestId())); err != nil {
		return nil, status(err)
	}
	digest, err := s.machines.SnapshotDigest(ctx, snapshot)
	if err != nil {
		return nil, status(err)
	}
	return &v1alpha2.SnapshotMachineResponse{SnapshotId: string(snapshot), Digest: digest}, nil
}

func (s *Server) RestoreMachine(ctx context.Context, req *v1alpha2.RestoreMachineRequest) (*v1alpha2.RestoreMachineResponse, error) {
	if req.GetSnapshotId() == "" && req.GetSnapshotDigest() == "" {
		return nil, rejected("snapshot_id and snapshot_digest are empty")
	}
	policy, err := policyOf(req.GetNetworkPolicy())
	if err != nil {
		return nil, rejected("%v", err)
	}
	routed, err := routedOf(req.GetRoutedPrefixes())
	if err != nil {
		return nil, rejected("%v", err)
	}
	id := machine.MachineID(req.GetMachineId())
	ref := machine.SnapshotRef{ID: machine.SnapshotID(req.GetSnapshotId()), Digest: req.GetSnapshotDigest()}
	opts := machine.RestoreOptions{Cgroup: req.GetCgroup(), Hostname: req.GetHostname()}
	for _, c := range req.GetClaims() {
		opts.Claims = append(opts.Claims, machine.ClaimPath{Volume: c.GetVolume(), HostPath: c.GetHostPath()})
	}
	if err := s.machines.RestoreSnapshotRef(ctx, id, machine.RequestID(req.GetRequestId()), ref, opts, policy, routed...); err != nil {
		return nil, status(err)
	}
	m, err := s.view(ctx, id)
	return &v1alpha2.RestoreMachineResponse{Machine: m}, err
}

func (s *Server) AttachDisk(ctx context.Context, req *v1alpha2.AttachDiskRequest) (*v1alpha2.AttachDiskResponse, error) {
	id, err := target(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	if req.GetDisk().GetDiskId() == "" {
		return nil, rejected("disk.disk_id is empty")
	}
	attachment := machine.DiskAttachment{Disk: machine.DiskID(req.GetDisk().GetDiskId()), ReadOnly: req.GetDisk().GetReadOnly(), MountPath: req.GetDisk().GetMountPath()}
	if err := s.machines.AttachDisk(ctx, id, attachment); err != nil {
		return nil, status(err)
	}
	m, err := s.view(ctx, id)
	return &v1alpha2.AttachDiskResponse{Machine: m}, err
}

func (s *Server) DetachDisk(ctx context.Context, req *v1alpha2.DetachDiskRequest) (*v1alpha2.DetachDiskResponse, error) {
	id, err := target(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	if req.GetDiskId() == "" {
		return nil, rejected("disk_id is empty")
	}
	if err := s.machines.DetachDisk(ctx, id, machine.DiskID(req.GetDiskId())); err != nil {
		return nil, status(err)
	}
	m, err := s.view(ctx, id)
	return &v1alpha2.DetachDiskResponse{Machine: m}, err
}

func (s *Server) SetResources(ctx context.Context, req *v1alpha2.SetResourcesRequest) (*v1alpha2.SetResourcesResponse, error) {
	id, err := target(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	if req.GetTarget() == nil {
		return nil, rejected("target is missing")
	}
	if err := s.machines.SetResources(ctx, id, resourcesOf(req.GetTarget()), resourcesOf(req.GetResourceCeiling())); err != nil {
		return nil, status(err)
	}
	m, err := s.view(ctx, id)
	if err != nil {
		return nil, err
	}
	return &v1alpha2.SetResourcesResponse{Resources: m.GetResources(), ResourceCeiling: m.GetResourceCeiling()}, nil
}

func (s *Server) SetNetworkPolicy(ctx context.Context, req *v1alpha2.SetNetworkPolicyRequest) (*v1alpha2.SetNetworkPolicyResponse, error) {
	id, err := target(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	policy, err := policyOf(req.GetPolicy())
	if err != nil {
		return nil, rejected("%v", err)
	}
	if err := s.machines.SetNetworkPolicy(ctx, id, policy); err != nil {
		return nil, status(err)
	}
	m, err := s.view(ctx, id)
	return &v1alpha2.SetNetworkPolicyResponse{Machine: m}, err
}

// policyOf is the wire policy as the inside holds it; a nil one is closed.
func policyOf(p *v1alpha2.NetworkPolicy) (machine.NetworkPolicy, error) {
	var policy machine.NetworkPolicy
	var err error
	if policy.Egress, err = rulesOf(p.GetEgress()); err != nil {
		return machine.NetworkPolicy{}, err
	}
	if policy.Ingress, err = rulesOf(p.GetIngress()); err != nil {
		return machine.NetworkPolicy{}, err
	}
	return policy, nil
}

func (s *Server) InspectMachine(ctx context.Context, req *v1alpha2.InspectMachineRequest) (*v1alpha2.InspectMachineResponse, error) {
	id, err := target(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	m, err := s.view(ctx, id)
	return &v1alpha2.InspectMachineResponse{Machine: m}, err
}

func (s *Server) ListMachines(ctx context.Context, _ *v1alpha2.ListMachinesRequest) (*v1alpha2.ListMachinesResponse, error) {
	all, err := s.machines.List(ctx)
	if err != nil {
		return nil, status(err)
	}
	resp := &v1alpha2.ListMachinesResponse{}
	for _, m := range all {
		resp.Machines = append(resp.Machines, machineToWire(m))
	}
	return resp, nil
}
