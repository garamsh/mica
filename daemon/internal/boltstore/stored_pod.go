package boltstore

import (
	"encoding/json"
	"time"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// The types below are a Pod-form Machine's (ADR 0193): its volumes, and its
// containers with what each is. They are absent from a record of any other
// Machine and from one written before the Pod form existed.

var (
	volumeMedia = enum[machine.VolumeMedium]{
		what: "volume medium",
		names: map[machine.VolumeMedium]string{
			machine.VolumeDisk:   "disk",
			machine.VolumeMemory: "memory",
			machine.VolumeImage:  "image",
			machine.VolumeClaim:  "claim",
		},
	}
	containerStates = enum[machine.ContainerState]{
		what: "container state",
		names: map[machine.ContainerState]string{
			machine.ContainerCreated: "created",
			machine.ContainerRunning: "running",
			machine.ContainerExited:  "exited",
		},
	}
)

type storedPod struct {
	Volumes               []storedVolume `json:"Volumes,omitempty"`
	ShareProcessNamespace bool           `json:"ShareProcessNamespace,omitempty"`
}

type storedVolume struct {
	Name      string              `json:"Name"`
	Medium    json.RawMessage     `json:"Medium"`
	SizeBytes uint64              `json:"SizeBytes,omitempty"`
	Image     machine.ImageDigest `json:"Image,omitempty"`
	HostPath  string              `json:"HostPath,omitempty"`
	FSGroup   uint32              `json:"FSGroup,omitempty"`
}

// storedClaimPath is a claim's path of a restoring request (ADR 0221).
type storedClaimPath struct {
	Volume   string `json:"Volume"`
	HostPath string `json:"HostPath"`
}

type storedMount struct {
	Volume   string `json:"Volume"`
	Path     string `json:"Path"`
	SubPath  string `json:"SubPath,omitempty"`
	ReadOnly bool   `json:"ReadOnly,omitempty"`
}

type storedContainer struct {
	Name               string              `json:"Name"`
	KubernetesName     string              `json:"KubernetesName,omitempty"`
	Image              machine.ImageDigest `json:"Image"`
	Command            []string            `json:"Command,omitempty"`
	Args               []string            `json:"Args,omitempty"`
	Env                []storedEnv         `json:"Env,omitempty"`
	User               string              `json:"User,omitempty"`
	AdditionalGIDs     []uint32            `json:"AdditionalGIDs,omitempty"`
	Files              []storedFile        `json:"Files,omitempty"`
	WorkingDir         string              `json:"WorkingDir,omitempty"`
	Probes             []storedProbe       `json:"Probes,omitempty"`
	Capabilities       []string            `json:"Capabilities,omitempty"`
	CapabilitiesSet    bool                `json:"CapabilitiesSet,omitempty"`
	CPUMillis          uint64              `json:"CPUMillis,omitempty"`
	MemoryBytes        uint64              `json:"MemoryBytes,omitempty"`
	WritableLayerBytes uint64              `json:"WritableLayerBytes,omitempty"`
	Terminal           *storedTerminal     `json:"Terminal,omitempty"`
	Stdin              bool                `json:"Stdin,omitempty"`
	Mounts             []storedMount       `json:"Mounts,omitempty"`
	NoNewPrivileges    bool                `json:"NoNewPrivileges,omitempty"`
	ReadOnlyRoot       bool                `json:"ReadOnlyRoot,omitempty"`
	Request            machine.RequestID   `json:"Request"`
	State              json.RawMessage     `json:"State"`
	Exit               *storedExecRecord   `json:"Exit,omitempty"`
	StartedAt          time.Time           `json:"StartedAt,omitzero"`
	EndedAt            time.Time           `json:"EndedAt,omitzero"`
}

func storePod(p *machine.PodSpec) (*storedPod, error) {
	if p == nil {
		return nil, nil
	}
	volumes, err := mapSlice(p.Volumes, func(v machine.Volume) (storedVolume, error) {
		medium, err := volumeMedia.encode(v.Medium)
		return storedVolume{Name: v.Name, Medium: medium, SizeBytes: v.SizeBytes, Image: v.Image, HostPath: v.HostPath, FSGroup: v.FSGroup}, err
	})
	return &storedPod{Volumes: volumes, ShareProcessNamespace: p.ShareProcessNamespace}, err
}

func (p *storedPod) load() (*machine.PodSpec, error) {
	if p == nil {
		return nil, nil
	}
	volumes, err := mapSlice(p.Volumes, func(v storedVolume) (machine.Volume, error) {
		medium, err := volumeMedia.decode(v.Medium)
		return machine.Volume{Name: v.Name, Medium: medium, SizeBytes: v.SizeBytes, Image: v.Image, HostPath: v.HostPath, FSGroup: v.FSGroup}, err
	})
	return &machine.PodSpec{Volumes: volumes, ShareProcessNamespace: p.ShareProcessNamespace}, err
}

func storeContainers(in []machine.Container) ([]storedContainer, error) {
	return mapSlice(in, func(c machine.Container) (storedContainer, error) {
		env, _ := mapSlice(c.Env, infallible(func(e machine.EnvVar) storedEnv { return storedEnv{Name: e.Name, Value: e.Value} }))
		files, _ := mapSlice(c.Files, infallible(func(f machine.PlacedFile) storedFile {
			return storedFile{Path: f.Path, Content: f.Content, Mode: f.Mode, UID: f.UID, GID: f.GID}
		}))
		mounts, _ := mapSlice(c.Mounts, infallible(func(m machine.ContainerMount) storedMount {
			return storedMount{Volume: m.Volume, Path: m.Path, SubPath: m.SubPath, ReadOnly: m.ReadOnly}
		}))
		probes, err := mapSlice(c.Probes, storeProbe)
		if err != nil {
			return storedContainer{}, err
		}
		state, err := containerStates.encode(c.State)
		if err != nil {
			return storedContainer{}, err
		}
		var exit *storedExecRecord
		if c.Exit != nil {
			r, err := storeExecRecord(*c.Exit)
			if err != nil {
				return storedContainer{}, err
			}
			exit = &r
		}
		return storedContainer{
			Name: c.Name, KubernetesName: c.KubernetesName, Image: c.Image, Command: c.Command, Args: c.Args, Env: env, User: c.User,
			AdditionalGIDs: c.AdditionalGIDs, Files: files, WorkingDir: c.WorkingDir, Probes: probes, Capabilities: c.Capabilities, CapabilitiesSet: c.CapabilitiesSet, CPUMillis: c.CPUMillis,
			MemoryBytes: c.MemoryBytes, WritableLayerBytes: c.WritableLayerBytes, Terminal: storeTerminal(c.Terminal), Stdin: c.Stdin,
			Mounts: mounts, NoNewPrivileges: c.NoNewPrivileges, ReadOnlyRoot: c.ReadOnlyRoot,
			Request: c.Request, State: state, Exit: exit, StartedAt: c.StartedAt, EndedAt: c.EndedAt,
		}, nil
	})
}

func loadContainers(in []storedContainer) ([]machine.Container, error) {
	return mapSlice(in, func(c storedContainer) (machine.Container, error) {
		env, _ := mapSlice(c.Env, infallible(func(e storedEnv) machine.EnvVar { return machine.EnvVar{Name: e.Name, Value: e.Value} }))
		files, _ := mapSlice(c.Files, infallible(func(f storedFile) machine.PlacedFile {
			return machine.PlacedFile{Path: f.Path, Content: f.Content, Mode: f.Mode, UID: f.UID, GID: f.GID}
		}))
		mounts, _ := mapSlice(c.Mounts, infallible(func(m storedMount) machine.ContainerMount {
			return machine.ContainerMount{Volume: m.Volume, Path: m.Path, SubPath: m.SubPath, ReadOnly: m.ReadOnly}
		}))
		probes, err := mapSlice(c.Probes, loadProbe)
		if err != nil {
			return machine.Container{}, err
		}
		state, err := containerStates.decode(c.State)
		if err != nil {
			return machine.Container{}, err
		}
		var exit *machine.ExecRecord
		if c.Exit != nil {
			r, err := c.Exit.load()
			if err != nil {
				return machine.Container{}, err
			}
			exit = &r
		}
		return machine.Container{
			ContainerSpec: machine.ContainerSpec{
				Name: c.Name, KubernetesName: c.KubernetesName, Image: c.Image, Command: c.Command, Args: c.Args, Env: env, User: c.User,
				AdditionalGIDs: c.AdditionalGIDs, Files: files, WorkingDir: c.WorkingDir, Probes: probes, Capabilities: c.Capabilities, CapabilitiesSet: c.CapabilitiesSet, CPUMillis: c.CPUMillis,
				MemoryBytes: c.MemoryBytes, WritableLayerBytes: c.WritableLayerBytes, Terminal: c.Terminal.size(), Stdin: c.Stdin,
				Mounts: mounts, NoNewPrivileges: c.NoNewPrivileges, ReadOnlyRoot: c.ReadOnlyRoot,
			},
			Request: c.Request, State: state, Exit: exit, StartedAt: c.StartedAt.UTC(), EndedAt: c.EndedAt.UTC(),
		}, nil
	})
}
