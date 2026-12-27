package snapshotstore

import (
	"fmt"
	"time"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// The types below are a Pod-form Machine's (ADR 0193) as a snapshot's record
// holds them: its volumes and its containers as they stood. They are absent
// from a record of any other Machine and from one written before the Pod form
// existed.

type recordPod struct {
	Volumes               []recordVolume `json:"volumes,omitempty"`
	ShareProcessNamespace bool           `json:"share_process_namespace,omitempty"`
}

type recordVolume struct {
	Name      string `json:"name"`
	Medium    string `json:"medium"`
	SizeBytes uint64 `json:"size_bytes,omitempty"`
	Image     string `json:"image,omitempty"`
	HostPath  string `json:"host_path,omitempty"`
	FSGroup   uint32 `json:"fs_group,omitempty"`
}

// recordClaim is the state of the disk of a claim volume (ADR 0221).
type recordClaim struct {
	Volume     string `json:"volume"`
	Disk       string `json:"disk"`
	Generation string `json:"generation"`
}

type recordMount struct {
	Volume   string `json:"volume"`
	Path     string `json:"path"`
	SubPath  string `json:"sub_path,omitempty"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

type recordExit struct {
	Status        string `json:"status"`
	Reason        string `json:"reason,omitempty"`
	ExitCode      int32  `json:"exit_code,omitempty"`
	TermSignal    int32  `json:"term_signal,omitempty"`
	EndedUnixNano int64  `json:"ended_unix_nano,omitempty"`
}

type recordContainer struct {
	Name               string        `json:"name"`
	KubernetesName     string        `json:"kubernetes_name,omitempty"`
	Image              string        `json:"image"`
	Command            []string      `json:"command,omitempty"`
	Args               []string      `json:"args,omitempty"`
	Env                []recordEnv   `json:"env,omitempty"`
	User               string        `json:"user,omitempty"`
	Files              []recordFile  `json:"files,omitempty"`
	WorkingDir         string        `json:"working_dir,omitempty"`
	AdditionalGIDs     []uint32      `json:"additional_gids,omitempty"`
	Probes             []recordProbe `json:"probes,omitempty"`
	Capabilities       []string      `json:"capabilities,omitempty"`
	CapabilitiesSet    bool          `json:"capabilities_set,omitempty"`
	CPUMillis          uint64        `json:"cpu_millis,omitempty"`
	MemoryBytes        uint64        `json:"memory_bytes,omitempty"`
	WritableLayerBytes uint64        `json:"writable_layer_bytes,omitempty"`
	TerminalRows       uint32        `json:"terminal_rows,omitempty"`
	TerminalColumns    uint32        `json:"terminal_columns,omitempty"`
	Stdin              bool          `json:"stdin,omitempty"`
	Mounts             []recordMount `json:"mounts,omitempty"`
	NoNewPrivileges    bool          `json:"no_new_privileges,omitempty"`
	ReadOnlyRoot       bool          `json:"read_only_root,omitempty"`
	Request            string        `json:"request"`
	State              string        `json:"state"`
	Exit               *recordExit   `json:"exit,omitempty"`
	StartedUnixNano    int64         `json:"started_unix_nano,omitempty"`
	EndedUnixNano      int64         `json:"ended_unix_nano,omitempty"`
}

var (
	mediumNames         = map[machine.VolumeMedium]string{machine.VolumeDisk: "disk", machine.VolumeMemory: "memory", machine.VolumeImage: "image", machine.VolumeClaim: "claim"}
	containerStateNames = map[machine.ContainerState]string{machine.ContainerCreated: "created", machine.ContainerRunning: "running", machine.ContainerExited: "exited"}
	statusNames         = map[machine.ExecStatus]string{machine.ExecNotStarted: "not-started", machine.ExecStarted: "started", machine.ExecExited: "exited", machine.ExecCutShort: "cut-short"}
)

func nameOf[T comparable](names map[T]string, v T, what string) (string, error) {
	n, ok := names[v]
	if !ok {
		return "", fmt.Errorf("%s %v has no recorded name", what, v)
	}
	return n, nil
}

func valueOf[T comparable](names map[T]string, name, what string) (T, error) {
	for v, n := range names {
		if n == name {
			return v, nil
		}
	}
	var zero T
	return zero, fmt.Errorf("the record names the unknown %s %q", what, name)
}

func unixNano(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func fromUnixNano(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n)
}

func encodePod(p *machine.PodSpec) (*recordPod, error) {
	if p == nil {
		return nil, nil
	}
	out := &recordPod{ShareProcessNamespace: p.ShareProcessNamespace}
	for _, v := range p.Volumes {
		medium, err := nameOf(mediumNames, v.Medium, "volume medium")
		if err != nil {
			return nil, err
		}
		out.Volumes = append(out.Volumes, recordVolume{Name: v.Name, Medium: medium, SizeBytes: v.SizeBytes, Image: string(v.Image), HostPath: v.HostPath, FSGroup: v.FSGroup})
	}
	return out, nil
}

func decodePod(p *recordPod) (*machine.PodSpec, error) {
	if p == nil {
		return nil, nil
	}
	out := &machine.PodSpec{ShareProcessNamespace: p.ShareProcessNamespace}
	for _, v := range p.Volumes {
		medium, err := valueOf(mediumNames, v.Medium, "volume medium")
		if err != nil {
			return nil, err
		}
		out.Volumes = append(out.Volumes, machine.Volume{Name: v.Name, Medium: medium, SizeBytes: v.SizeBytes, Image: machine.ImageDigest(v.Image), HostPath: v.HostPath, FSGroup: v.FSGroup})
	}
	return out, nil
}

func encodeContainers(in []machine.Container) ([]recordContainer, error) {
	var out []recordContainer
	for _, c := range in {
		rc := recordContainer{
			Name: c.Name, KubernetesName: c.KubernetesName, Image: string(c.Image), Command: c.Command, Args: c.Args, User: c.User, AdditionalGIDs: c.AdditionalGIDs,
			WorkingDir: c.WorkingDir, Capabilities: c.Capabilities, CapabilitiesSet: c.CapabilitiesSet, CPUMillis: c.CPUMillis, MemoryBytes: c.MemoryBytes,
			WritableLayerBytes: c.WritableLayerBytes, Stdin: c.Stdin, NoNewPrivileges: c.NoNewPrivileges, ReadOnlyRoot: c.ReadOnlyRoot,
			Request: string(c.Request), StartedUnixNano: unixNano(c.StartedAt), EndedUnixNano: unixNano(c.EndedAt),
		}
		for _, e := range c.Env {
			rc.Env = append(rc.Env, recordEnv{Name: e.Name, Value: e.Value})
		}
		for _, f := range c.Files {
			rc.Files = append(rc.Files, recordFile{Path: f.Path, Content: f.Content, Mode: f.Mode, UID: f.UID, GID: f.GID})
		}
		for _, p := range c.Probes {
			probe, err := encodeProbe(p)
			if err != nil {
				return nil, err
			}
			rc.Probes = append(rc.Probes, probe)
		}
		for _, m := range c.Mounts {
			rc.Mounts = append(rc.Mounts, recordMount{Volume: m.Volume, Path: m.Path, SubPath: m.SubPath, ReadOnly: m.ReadOnly})
		}
		if c.Terminal != nil {
			rc.TerminalRows, rc.TerminalColumns = c.Terminal.Rows, c.Terminal.Columns
		}
		var err error
		if rc.State, err = nameOf(containerStateNames, c.State, "container state"); err != nil {
			return nil, err
		}
		if c.Exit != nil {
			status, err := nameOf(statusNames, c.Exit.Status, "exec status")
			if err != nil {
				return nil, err
			}
			rc.Exit = &recordExit{Status: status, Reason: c.Exit.Reason, ExitCode: c.Exit.ExitCode, TermSignal: c.Exit.TermSignal, EndedUnixNano: unixNano(c.Exit.EndedAt)}
		}
		out = append(out, rc)
	}
	return out, nil
}

func decodeContainers(in []recordContainer) ([]machine.Container, error) {
	var out []machine.Container
	for _, rc := range in {
		c := machine.Container{
			ContainerSpec: machine.ContainerSpec{
				Name: rc.Name, KubernetesName: rc.KubernetesName, Image: machine.ImageDigest(rc.Image), Command: rc.Command, Args: rc.Args, User: rc.User, AdditionalGIDs: rc.AdditionalGIDs,
				WorkingDir: rc.WorkingDir, Capabilities: rc.Capabilities, CapabilitiesSet: rc.CapabilitiesSet, CPUMillis: rc.CPUMillis, MemoryBytes: rc.MemoryBytes,
				WritableLayerBytes: rc.WritableLayerBytes, Stdin: rc.Stdin, NoNewPrivileges: rc.NoNewPrivileges, ReadOnlyRoot: rc.ReadOnlyRoot,
			},
			Request: machine.RequestID(rc.Request), StartedAt: fromUnixNano(rc.StartedUnixNano), EndedAt: fromUnixNano(rc.EndedUnixNano),
		}
		for _, e := range rc.Env {
			c.Env = append(c.Env, machine.EnvVar{Name: e.Name, Value: e.Value})
		}
		for _, f := range rc.Files {
			c.Files = append(c.Files, machine.PlacedFile{Path: f.Path, Content: f.Content, Mode: f.Mode, UID: f.UID, GID: f.GID})
		}
		for _, p := range rc.Probes {
			probe, err := decodeProbe(p)
			if err != nil {
				return nil, err
			}
			c.Probes = append(c.Probes, probe)
		}
		for _, m := range rc.Mounts {
			c.Mounts = append(c.Mounts, machine.ContainerMount{Volume: m.Volume, Path: m.Path, SubPath: m.SubPath, ReadOnly: m.ReadOnly})
		}
		if rc.TerminalRows != 0 || rc.TerminalColumns != 0 {
			c.Terminal = &machine.TerminalSize{Rows: rc.TerminalRows, Columns: rc.TerminalColumns}
		}
		var err error
		if c.State, err = valueOf(containerStateNames, rc.State, "container state"); err != nil {
			return nil, err
		}
		if rc.Exit != nil {
			status, err := valueOf(statusNames, rc.Exit.Status, "exec status")
			if err != nil {
				return nil, err
			}
			c.Exit = &machine.ExecRecord{ID: "entrypoint", Status: status, Reason: rc.Exit.Reason, ExitCode: rc.Exit.ExitCode, TermSignal: rc.Exit.TermSignal, EndedAt: fromUnixNano(rc.Exit.EndedUnixNano)}
		}
		out = append(out, c)
	}
	return out, nil
}
