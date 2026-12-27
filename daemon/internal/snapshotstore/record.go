package snapshotstore

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"time"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// recordVersion is the form of the record this package writes, as a
// snapshot's config blob. legacyRecordVersion is the record.json of a snapshot
// directory from before snapshots were OCI artifacts, which New reads once to
// take the snapshot into the layout.
const (
	recordVersion       = 2
	legacyRecordVersion = 1
)

// record is the form a snapshot's record takes on disk. It is this package's:
// every field is named by a tag, so a change in package machine cannot change
// what an existing record means (a renamed field stops this file compiling).
// machine.Snapshot has no field for a network policy, so none is stored.
type record struct {
	Version     int    `json:"version"`
	ID          string `json:"id"`
	Machine     string `json:"machine"`
	Request     string `json:"request"`
	Image       string `json:"image"`
	VCPUs       uint32 `json:"vcpus"`
	MemoryBytes uint64 `json:"memory_bytes"`
	// The ceiling and the boot memory are zero in a record written before
	// they existed.
	CeilingVCPUs       uint32 `json:"ceiling_vcpus"`
	CeilingMemoryBytes uint64 `json:"ceiling_memory_bytes"`
	BootMemoryBytes    uint64 `json:"boot_memory_bytes"`
	RootDiskBytes      uint64 `json:"root_disk_bytes"`
	RootDiskUUID       string `json:"root_disk_uuid"`
	MAC                string `json:"mac"`
	Driver             string `json:"driver"`
	DriverVersion      string `json:"driver_version"`
	CPUModel           string `json:"cpu_model"`
	KernelDigest       string `json:"kernel_digest"`
	// KernelName is empty in a record written before kernels had names.
	KernelName string   `json:"kernel_name"`
	State      []string `json:"state"`
	// Disks is absent from a record written before disks were recorded.
	Disks []recordDisk `json:"disks,omitempty"`
	// Layers is absent from a record written before layers were recorded, and
	// from one whose Machine attached none (ADR 0184).
	Layers []recordLayer `json:"layers,omitempty"`
	// SharedMemoryBytes is absent from a record written before it existed, and
	// from one whose Machine shared no memory with the host.
	SharedMemoryBytes uint64 `json:"shared_memory_bytes,omitempty"`
	// Pod, Images and Containers are absent from a record written before the
	// Pod form existed (ADR 0193), and from one of any other Machine: its
	// volumes, the images it attached, and its containers as they stood.
	Pod        *recordPod        `json:"pod,omitempty"`
	Images     []recordLayer     `json:"images,omitempty"`
	Containers []recordContainer `json:"containers,omitempty"`
	// Claims is absent from a record written before claim volumes existed (ADR
	// 0221), and from one whose Machine had none.
	Claims []recordClaim `json:"claims,omitempty"`
	// CreatedUnixNano is when the snapshot was stored, in nanoseconds since the
	// Unix epoch. It is absent from a record written before it was recorded.
	CreatedUnixNano int64 `json:"created_unix_nano,omitempty"`
	// The run configuration is absent from a record written before it was
	// recorded, and the restored Machine then boots with the image's own. Env
	// values and file content may be secret: they are held in this file, which
	// only the daemon reads.
	Command []string     `json:"command,omitempty"`
	Args    []string     `json:"args,omitempty"`
	Env     []recordEnv  `json:"env,omitempty"`
	RunUser string       `json:"run_user,omitempty"`
	Files   []recordFile `json:"files,omitempty"`
	// WorkingDir is absent from a record written before it was recorded, and
	// from one whose Machine ran in the image's.
	WorkingDir string `json:"working_dir,omitempty"`
	// Probes is absent from a record written before they were recorded, and
	// from one whose Machine had none.
	Probes []recordProbe `json:"probes,omitempty"`
	// Annotations is absent from a record written before they existed (ADR
	// 0073), and from one whose Machine had none.
	Annotations map[string]string `json:"annotations,omitempty"`
	// Entrypoint is absent from a record written before it existed (ADR 0075),
	// and from one whose Machine's guest had not reported it.
	Entrypoint *recordIDs `json:"entrypoint,omitempty"`
	// GuestAgent is absent from a record written before it existed, and from
	// one whose Machine's agent had not said what it serves (ADR 0118 item 12).
	GuestAgent *recordAgent `json:"guest_agent,omitempty"`
	// Contents are the files the snapshot's chunks make up, absent from a
	// legacy record.
	Contents []recordContent `json:"contents,omitempty"`
}

// recordContent is a file of the snapshot: a state file by its name, or the
// root disk, and its length.
type recordContent struct {
	Name      string `json:"name"`
	MediaType string `json:"media_type"`
	SizeBytes int64  `json:"size_bytes"`
}

// recordAgent is what a Machine's Guest Agent said of itself at its boot.
type recordAgent struct {
	Version  string   `json:"version"`
	Features []string `json:"features,omitempty"`
}

// recordIDs is a uid and a gid as the record holds them.
type recordIDs struct {
	UID uint32 `json:"uid"`
	GID uint32 `json:"gid"`
}

// recordProbe is a probe as the record holds it: the kind by name, the
// durations in nanoseconds. A zero duration or threshold is one the Machine's
// request left unset.
type recordProbe struct {
	Name             string   `json:"name"`
	Kind             string   `json:"kind"`
	Argv             []string `json:"argv,omitempty"`
	Port             uint32   `json:"port,omitempty"`
	Path             string   `json:"path,omitempty"`
	Scheme           string   `json:"scheme,omitempty"`
	InitialDelay     int64    `json:"initial_delay_nanos,omitempty"`
	Period           int64    `json:"period_nanos,omitempty"`
	Timeout          int64    `json:"timeout_nanos,omitempty"`
	SuccessThreshold uint32   `json:"success_threshold,omitempty"`
	FailureThreshold uint32   `json:"failure_threshold,omitempty"`
}

var probeKindNames = map[machine.ProbeKind]string{
	machine.ProbeExec:    "exec",
	machine.ProbeTCP:     "tcp",
	machine.ProbeHTTPGet: "http_get",
}

func encodeProbe(p machine.Probe) (recordProbe, error) {
	kind, ok := probeKindNames[p.Kind]
	if !ok {
		return recordProbe{}, fmt.Errorf("probe %q has no recorded kind", p.Name)
	}
	return recordProbe{
		Name: p.Name, Kind: kind, Argv: p.Argv, Port: p.Port, Path: p.Path, Scheme: p.Scheme,
		InitialDelay: int64(p.InitialDelay), Period: int64(p.Period), Timeout: int64(p.Timeout),
		SuccessThreshold: p.SuccessThreshold, FailureThreshold: p.FailureThreshold,
	}, nil
}

func decodeProbe(r recordProbe) (machine.Probe, error) {
	for kind, name := range probeKindNames {
		if name == r.Kind {
			return machine.Probe{
				Name: r.Name, Kind: kind, Argv: r.Argv, Port: r.Port, Path: r.Path, Scheme: r.Scheme,
				InitialDelay: time.Duration(r.InitialDelay), Period: time.Duration(r.Period), Timeout: time.Duration(r.Timeout),
				SuccessThreshold: r.SuccessThreshold, FailureThreshold: r.FailureThreshold,
			}, nil
		}
	}
	return machine.Probe{}, fmt.Errorf("probe %q has the unknown kind %q", r.Name, r.Kind)
}

type recordEnv struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type recordFile struct {
	Path    string `json:"path"`
	Content []byte `json:"content,omitempty"`
	Mode    uint32 `json:"mode"`
	UID     uint32 `json:"uid"`
	GID     uint32 `json:"gid"`
}

// recordDisk is an attached disk and what its file showed at capture; the
// modification time is in nanoseconds since the Unix epoch.
type recordDisk struct {
	ID          string `json:"id"`
	ReadOnly    bool   `json:"read_only"`
	MountPath   string `json:"mount_path,omitempty"`
	SizeBytes   uint64 `json:"size_bytes"`
	ModUnixNano int64  `json:"mod_unix_nano"`
}

// recordLayer is a plugin layer the Machine had attached: its digest, its
// size and the filesystem UUID of its superblock.
type recordLayer struct {
	Digest    string `json:"digest"`
	SizeBytes uint64 `json:"size_bytes"`
	UUID      string `json:"uuid"`
}

func encodeRecord(s machine.Snapshot, state []string, contents []recordContent) ([]byte, error) {
	var disks []recordDisk
	for _, d := range s.Disks {
		disks = append(disks, recordDisk{ID: string(d.Disk), ReadOnly: d.ReadOnly, MountPath: d.MountPath, SizeBytes: d.SizeBytes, ModUnixNano: d.ModTime.UnixNano()})
	}
	var layers []recordLayer
	for _, l := range s.Layers {
		layers = append(layers, recordLayer{Digest: l.Digest, SizeBytes: l.SizeBytes, UUID: l.UUID})
	}
	var images []recordLayer
	for _, l := range s.Images {
		images = append(images, recordLayer{Digest: l.Digest, SizeBytes: l.SizeBytes, UUID: l.UUID})
	}
	var claims []recordClaim
	for _, c := range s.Claims {
		claims = append(claims, recordClaim{Volume: c.Volume, Disk: c.Mark.Disk, Generation: c.Mark.Generation})
	}
	pod, err := encodePod(s.Spec.Pod)
	if err != nil {
		return nil, err
	}
	containers, err := encodeContainers(s.Containers)
	if err != nil {
		return nil, err
	}
	var env []recordEnv
	for _, e := range s.Spec.Env {
		env = append(env, recordEnv{Name: e.Name, Value: e.Value})
	}
	var files []recordFile
	for _, f := range s.Spec.Files {
		files = append(files, recordFile{Path: f.Path, Content: f.Content, Mode: f.Mode, UID: f.UID, GID: f.GID})
	}
	var entrypoint *recordIDs
	if e := s.Entrypoint; e != nil {
		entrypoint = &recordIDs{UID: e.UID, GID: e.GID}
	}
	var agent *recordAgent
	if a := s.Agent; a != nil {
		agent = &recordAgent{Version: a.Version, Features: a.Features}
	}
	var probes []recordProbe
	for _, p := range s.Spec.Probes {
		probe, err := encodeProbe(p)
		if err != nil {
			return nil, err
		}
		probes = append(probes, probe)
	}
	var created int64
	if !s.CreatedAt.IsZero() {
		created = s.CreatedAt.UnixNano()
	}
	return json.Marshal(record{
		Version:            recordVersion,
		ID:                 string(s.ID),
		Machine:            string(s.Machine),
		Request:            string(s.Request),
		Image:              string(s.Spec.Image),
		VCPUs:              s.Spec.Resources.VCPUs,
		MemoryBytes:        s.Spec.Resources.MemoryBytes,
		CeilingVCPUs:       s.Spec.Ceiling.VCPUs,
		CeilingMemoryBytes: s.Spec.Ceiling.MemoryBytes,
		BootMemoryBytes:    s.Spec.BootMemoryBytes,
		RootDiskBytes:      s.Spec.RootDiskBytes,
		RootDiskUUID:       s.RootDiskUUID,
		MAC:                s.MAC,
		Driver:             s.Compat.Driver,
		DriverVersion:      s.Compat.Version,
		CPUModel:           s.Compat.CPUModel,
		KernelDigest:       s.Compat.KernelDigest,
		KernelName:         s.Compat.KernelName,
		State:              state,
		Disks:              disks,
		Layers:             layers,
		SharedMemoryBytes:  s.SharedMemoryBytes,
		Pod:                pod,
		Images:             images,
		Containers:         containers,
		Claims:             claims,
		CreatedUnixNano:    created,
		Command:            s.Spec.Command,
		Args:               s.Spec.Args,
		Env:                env,
		RunUser:            s.Spec.User,
		Files:              files,
		WorkingDir:         s.Spec.WorkingDir,
		Probes:             probes,
		Annotations:        s.Spec.Annotations,
		Entrypoint:         entrypoint,
		GuestAgent:         agent,
		Contents:           contents,
	})
}

// decodeRecord parses a record of the version given. The names of the state
// files and contents are checked to be plain file names, so no record leads a
// path out of its directory.
func decodeRecord(raw []byte, version int) (machine.Snapshot, record, error) {
	var r record
	if err := json.Unmarshal(raw, &r); err != nil {
		return machine.Snapshot{}, record{}, err
	}
	if r.Version != version {
		return machine.Snapshot{}, record{}, fmt.Errorf("record version %d, this store reads %d", r.Version, version)
	}
	for _, name := range r.State {
		if err := checkName(name); err != nil {
			return machine.Snapshot{}, record{}, err
		}
	}
	for _, c := range r.Contents {
		if err := checkName(c.Name); err != nil {
			return machine.Snapshot{}, record{}, err
		}
	}
	var entrypoint *machine.IDs
	if e := r.Entrypoint; e != nil {
		entrypoint = &machine.IDs{UID: e.UID, GID: e.GID}
	}
	var agent *machine.GuestAgent
	if a := r.GuestAgent; a != nil {
		agent = &machine.GuestAgent{Version: a.Version, Features: a.Features}
	}
	resources := machine.Resources{VCPUs: r.VCPUs, MemoryBytes: r.MemoryBytes}
	ceiling := machine.Resources{VCPUs: r.CeilingVCPUs, MemoryBytes: r.CeilingMemoryBytes}.OrElse(resources)
	if r.BootMemoryBytes == 0 {
		r.BootMemoryBytes = resources.MemoryBytes
	}
	var disks []machine.SnapshotDisk
	for _, d := range r.Disks {
		disks = append(disks, machine.SnapshotDisk{Disk: machine.DiskID(d.ID), ReadOnly: d.ReadOnly, MountPath: d.MountPath, SizeBytes: d.SizeBytes, ModTime: time.Unix(0, d.ModUnixNano)})
	}
	var layers []machine.Layer
	for _, l := range r.Layers {
		layers = append(layers, machine.Layer{Digest: l.Digest, SizeBytes: l.SizeBytes, UUID: l.UUID})
	}
	var images []machine.Layer
	for _, l := range r.Images {
		images = append(images, machine.Layer{Digest: l.Digest, SizeBytes: l.SizeBytes, UUID: l.UUID})
	}
	var claims []machine.SnapshotClaim
	for _, c := range r.Claims {
		claims = append(claims, machine.SnapshotClaim{Volume: c.Volume, Mark: machine.ClaimMark{Disk: c.Disk, Generation: c.Generation}})
	}
	pod, err := decodePod(r.Pod)
	if err != nil {
		return machine.Snapshot{}, record{}, err
	}
	containers, err := decodeContainers(r.Containers)
	if err != nil {
		return machine.Snapshot{}, record{}, err
	}
	var env []machine.EnvVar
	for _, e := range r.Env {
		env = append(env, machine.EnvVar{Name: e.Name, Value: e.Value})
	}
	var files []machine.PlacedFile
	for _, f := range r.Files {
		files = append(files, machine.PlacedFile{Path: f.Path, Content: f.Content, Mode: f.Mode, UID: f.UID, GID: f.GID})
	}
	var probes []machine.Probe
	for _, rp := range r.Probes {
		probe, err := decodeProbe(rp)
		if err != nil {
			return machine.Snapshot{}, record{}, err
		}
		probes = append(probes, probe)
	}
	var created time.Time
	if r.CreatedUnixNano != 0 {
		created = time.Unix(0, r.CreatedUnixNano)
	}
	return machine.Snapshot{
		CreatedAt: created,
		ID:        machine.SnapshotID(r.ID),
		Machine:   machine.MachineID(r.Machine),
		Request:   machine.RequestID(r.Request),
		Spec: machine.SnapshotSpec{
			Image:           machine.ImageDigest(r.Image),
			Resources:       resources,
			Ceiling:         ceiling,
			BootMemoryBytes: r.BootMemoryBytes,
			RootDiskBytes:   r.RootDiskBytes,
			Command:         r.Command,
			Args:            r.Args,
			Env:             env,
			User:            r.RunUser,
			Files:           files,
			WorkingDir:      r.WorkingDir,
			Probes:          probes,
			Annotations:     r.Annotations,
			Pod:             pod,
		},
		RootDiskUUID: r.RootDiskUUID,
		MAC:          r.MAC,
		Entrypoint:   entrypoint,
		Agent:        agent,
		Compat: machine.SnapshotCompat{
			Driver: r.Driver, Version: r.DriverVersion, CPUModel: r.CPUModel, KernelDigest: r.KernelDigest, KernelName: r.KernelName,
		},
		Disks:             disks,
		Layers:            layers,
		SharedMemoryBytes: r.SharedMemoryBytes,
		Images:            images, Containers: containers, Claims: claims,
	}, r, nil
}

// checkName rejects a name that is not one file name inside a directory.
func checkName(name string) error {
	if name == "" || name == "." || !filepath.IsLocal(name) || filepath.Base(name) != name {
		return fmt.Errorf("state file name %q is not a plain file name", name)
	}
	return nil
}
