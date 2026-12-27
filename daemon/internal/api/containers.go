package api

import (
	"context"

	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

var volumeMedia = map[v1alpha2.VolumeMedium]machine.VolumeMedium{
	v1alpha2.VolumeMedium_VOLUME_MEDIUM_DISK:   machine.VolumeDisk,
	v1alpha2.VolumeMedium_VOLUME_MEDIUM_MEMORY: machine.VolumeMemory,
	v1alpha2.VolumeMedium_VOLUME_MEDIUM_IMAGE:  machine.VolumeImage,
	v1alpha2.VolumeMedium_VOLUME_MEDIUM_CLAIM:  machine.VolumeClaim,
}

var containerStates = map[machine.ContainerState]v1alpha2.ContainerState{
	machine.ContainerCreated: v1alpha2.ContainerState_CONTAINER_STATE_CREATED,
	machine.ContainerRunning: v1alpha2.ContainerState_CONTAINER_STATE_RUNNING,
	machine.ContainerExited:  v1alpha2.ContainerState_CONTAINER_STATE_EXITED,
}

// podOf is the Pod form of a request, nil for the image form.
func podOf(in *v1alpha2.PodForm) *machine.PodSpec {
	if in == nil {
		return nil
	}
	pod := &machine.PodSpec{ShareProcessNamespace: in.GetShareProcessNamespace()}
	for _, v := range in.GetVolumes() {
		medium := volumeMedia[v.GetMedium()]
		if v.GetMedium() == v1alpha2.VolumeMedium_VOLUME_MEDIUM_UNSPECIFIED {
			medium = machine.VolumeDisk // the medium left out is the root disk's
		}
		pod.Volumes = append(pod.Volumes, machine.Volume{
			Name: v.GetName(), Medium: medium, SizeBytes: v.GetSizeBytes(), Image: machine.ImageDigest(v.GetImageDigest()),
			HostPath: v.GetHostPath(), FSGroup: v.GetFsGroup(),
		})
	}
	return pod
}

// podToWire is a Pod-form Machine's volumes as the runtime API reports them.
func podToWire(p *machine.PodSpec) *v1alpha2.PodForm {
	out := &v1alpha2.PodForm{ShareProcessNamespace: p.ShareProcessNamespace}
	for _, v := range p.Volumes {
		wire := &v1alpha2.Volume{Name: v.Name, SizeBytes: v.SizeBytes, ImageDigest: string(v.Image), HostPath: v.HostPath, FsGroup: v.FSGroup}
		for w, m := range volumeMedia {
			if m == v.Medium {
				wire.Medium = w
			}
		}
		out.Volumes = append(out.Volumes, wire)
	}
	return out
}

// containerSpecOf is the container a Create container request asks for.
func containerSpecOf(req *v1alpha2.CreateContainerRequest) machine.ContainerSpec {
	spec := machine.ContainerSpec{
		Name:               req.GetName(),
		KubernetesName:     req.GetKubernetesName(),
		Image:              machine.ImageDigest(req.GetImageDigest()),
		Command:            req.GetCommand(),
		Args:               req.GetArgs(),
		Env:                envOf(req.GetEnv()),
		User:               req.GetUser(),
		AdditionalGIDs:     req.GetAdditionalGids(),
		Files:              filesOf(req.GetFiles()),
		WorkingDir:         req.GetWorkingDir(),
		Probes:             probesOf(req.GetProbes()),
		Capabilities:       req.GetCapabilities(),
		CapabilitiesSet:    req.GetCapabilitiesSet() || len(req.GetCapabilities()) > 0,
		CPUMillis:          req.GetCpuLimitMillis(),
		MemoryBytes:        req.GetMemoryLimitBytes(),
		WritableLayerBytes: req.GetWritableLayerBytes(),
		Stdin:              req.GetStdin(),
		NoNewPrivileges:    req.GetNoNewPrivileges(),
		ReadOnlyRoot:       req.GetReadOnlyRoot(),
	}
	if t := req.GetTerminal(); t != nil {
		spec.Terminal = &machine.TerminalSize{Rows: t.GetRows(), Columns: t.GetColumns()}
	}
	for _, m := range req.GetMounts() {
		spec.Mounts = append(spec.Mounts, machine.ContainerMount{Volume: m.GetVolume(), Path: m.GetPath(), SubPath: m.GetSubPath(), ReadOnly: m.GetReadOnly()})
	}
	return spec
}

// containerToWire is a container as the runtime API reports it.
func containerToWire(c machine.Container) *v1alpha2.Container {
	out := &v1alpha2.Container{
		Name:           c.Name,
		KubernetesName: c.KubernetesName,
		ImageDigest:    string(c.Image),
		State:          containerStates[c.State],
		StartedAt:      timeToWire(c.StartedAt),
		EndedAt:        timeToWire(c.EndedAt),
	}
	if c.Exit != nil {
		out.Exit = execRecordToWire(*c.Exit)
	}
	return out
}

// CreateContainer implements v1alpha2.RuntimeServiceServer.
func (s *Server) CreateContainer(ctx context.Context, req *v1alpha2.CreateContainerRequest) (*v1alpha2.CreateContainerResponse, error) {
	id, err := target(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	if err := s.machines.CreateContainer(ctx, id, machine.RequestID(req.GetRequestId()), containerSpecOf(req)); err != nil {
		return nil, status(err)
	}
	m, err := s.view(ctx, id)
	return &v1alpha2.CreateContainerResponse{Machine: m}, err
}

// StartContainer implements v1alpha2.RuntimeServiceServer.
func (s *Server) StartContainer(ctx context.Context, req *v1alpha2.StartContainerRequest) (*v1alpha2.StartContainerResponse, error) {
	id, err := target(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	if err := s.machines.StartContainer(ctx, id, req.GetName()); err != nil {
		return nil, status(err)
	}
	m, err := s.view(ctx, id)
	return &v1alpha2.StartContainerResponse{Machine: m}, err
}

// StopContainer implements v1alpha2.RuntimeServiceServer.
func (s *Server) StopContainer(ctx context.Context, req *v1alpha2.StopContainerRequest) (*v1alpha2.StopContainerResponse, error) {
	id, err := target(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	if err := s.machines.StopContainer(ctx, id, req.GetName(), req.GetSignal(), req.GetGracePeriod().AsDuration()); err != nil {
		return nil, status(err)
	}
	m, err := s.view(ctx, id)
	return &v1alpha2.StopContainerResponse{Machine: m}, err
}

// DeleteContainer implements v1alpha2.RuntimeServiceServer.
func (s *Server) DeleteContainer(ctx context.Context, req *v1alpha2.DeleteContainerRequest) (*v1alpha2.DeleteContainerResponse, error) {
	id, err := target(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	if err := s.machines.DeleteContainer(ctx, id, req.GetName()); err != nil {
		return nil, status(err)
	}
	m, err := s.view(ctx, id)
	return &v1alpha2.DeleteContainerResponse{Machine: m}, err
}
