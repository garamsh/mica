package machine

import (
	"context"
	"errors"
	"fmt"
	"path"
	"reflect"
	"slices"
	"strings"
	"time"
)

// FeatureContainers is the Guest Agent's feature of the container calls and of
// the Pod form of Boot (guest.md §Hello; ADR 0193). An agent that does not
// serve it does not know either, so a Pod-form Machine is started and a
// container is created only on a guest that names it, and a Pod-form Machine
// whose agent lacks it is refused at its start.
const FeatureContainers = "containers/v1"

// MaxVolumes is the most volumes a Pod-form Machine has.
const MaxVolumes = 64

// MaxContainerMounts is the most mounts a container has.
const MaxContainerMounts = 64

// VolumeMedium is where a Pod-form Machine's volume keeps its data.
type VolumeMedium int

const (
	// VolumeDisk is a directory of the Machine's root disk.
	VolumeDisk VolumeMedium = iota + 1
	// VolumeMemory is a tmpfs of the guest.
	VolumeMemory
	// VolumeImage is a Kubernetes image volume (KEP-4639): the image named by
	// Volume.Image, attached read-only and bound read-only (ADR 0193 errata).
	VolumeImage
	// VolumeClaim is a disk the node keeps in the filesystem of a Kubernetes
	// PersistentVolumeClaim (ADR 0221). It outlives the Machine and is in no
	// snapshot.
	VolumeClaim
)

// Volume is a directory the containers of a Pod-form Machine share. It lives
// as long as the Machine and is in every snapshot of it, but for a claim's.
type Volume struct {
	Name   string
	Medium VolumeMedium
	// SizeBytes is the volume's bound; zero sets none, and an image volume has
	// none. A claim volume's is the claim's capacity.
	SizeBytes uint64
	// Image is the image of an image volume, pinned by digest; empty for every
	// other medium.
	Image ImageDigest
	// HostPath is where the filesystem of a claim volume is mounted on the node,
	// and FSGroup the group its top directory takes at a start, zero for none;
	// both are empty for every other medium.
	HostPath string
	FSGroup  uint32
}

// PodSpec is what a Pod-form Machine holds besides what every Machine does.
type PodSpec struct {
	Volumes []Volume
	// ShareProcessNamespace has every container run in one PID namespace of
	// the Pod.
	ShareProcessNamespace bool
}

func (p *PodSpec) clone() *PodSpec {
	if p == nil {
		return nil
	}
	return &PodSpec{Volumes: cloneNonEmpty(p.Volumes), ShareProcessNamespace: p.ShareProcessNamespace}
}

func (p *PodSpec) volume(name string) (Volume, bool) {
	if p == nil {
		return Volume{}, false
	}
	i := slices.IndexFunc(p.Volumes, func(v Volume) bool { return v.Name == name })
	if i < 0 {
		return Volume{}, false
	}
	return p.Volumes[i], true
}

// ContainerState is where a container of a Pod-form Machine is.
type ContainerState int

const (
	// ContainerCreated is a container whose process has not started.
	ContainerCreated ContainerState = iota + 1
	// ContainerRunning is a container whose process runs.
	ContainerRunning
	// ContainerExited is a container whose process ended or did not start.
	ContainerExited
)

// ContainerMount binds a volume of the Machine in a container.
type ContainerMount struct {
	Volume   string
	Path     string
	SubPath  string
	ReadOnly bool
}

// ContainerSpec is what Create container carries.
type ContainerSpec struct {
	Name           string
	KubernetesName string
	Image          ImageDigest
	Command        []string
	Args           []string
	Env            []EnvVar
	User           string
	// AdditionalGIDs are the process's supplementary groups beside those its
	// user's name brings.
	AdditionalGIDs []uint32
	Files          []PlacedFile
	WorkingDir     string
	Probes         []Probe
	// Capabilities are the names the container keeps when CapabilitiesSet,
	// none of them included; a container without CapabilitiesSet has the
	// guest's default set.
	Capabilities       []string
	CapabilitiesSet    bool
	CPUMillis          uint64
	MemoryBytes        uint64
	WritableLayerBytes uint64
	Terminal           *TerminalSize
	Stdin              bool
	Mounts             []ContainerMount
	NoNewPrivileges    bool
	ReadOnlyRoot       bool
}

func (c ContainerSpec) clone() ContainerSpec {
	c.Command = cloneNonEmpty(c.Command)
	c.Args = cloneNonEmpty(c.Args)
	c.Env = cloneNonEmpty(c.Env)
	c.Files = cloneFiles(c.Files)
	c.Probes = cloneProbes(c.Probes)
	c.AdditionalGIDs = cloneNonEmpty(c.AdditionalGIDs)
	c.Capabilities = cloneNonEmpty(c.Capabilities)
	c.Mounts = cloneNonEmpty(c.Mounts)
	if c.Terminal != nil {
		t := *c.Terminal
		c.Terminal = &t
	}
	return c
}

// Container is a container of a Pod-form Machine as the Machine records it.
type Container struct {
	ContainerSpec
	// Request is the request the container was created under, which a repeat
	// is compared by.
	Request RequestID
	State   ContainerState
	// Exit is the process's end as the exec record "entrypoint" of its own
	// root: Exited with its code or signal, NotStarted with the reason, or
	// CutShort with 255 for a VM that ended under it. Nil until it exits.
	Exit      *ExecRecord
	StartedAt time.Time
	EndedAt   time.Time
}

func (c Container) clone() Container {
	c.ContainerSpec = c.ContainerSpec.clone()
	if c.Exit != nil {
		e := *c.Exit
		c.Exit = &e
	}
	return c
}

func cloneContainers(in []Container) []Container {
	if len(in) == 0 {
		return nil
	}
	out := make([]Container, len(in))
	for i, c := range in {
		out[i] = c.clone()
	}
	return out
}

func (m Machine) container(name string) (Container, bool) {
	i := slices.IndexFunc(m.Containers, func(c Container) bool { return c.Name == name })
	if i < 0 {
		return Container{}, false
	}
	return m.Containers[i], true
}

// ExitUnderneath is the exit code of a container whose VM ended under it
// (runtime-api.md, RA-181).
const ExitUnderneath = 255

// The reasons of the end a container's Machine's end gives it, which tell it from an end of the
// container's own: a container so ended is the one a restart of the Machine starts again.
const (
	reasonEndedUnderneath = "the Machine ended under the container"
	reasonEndedUnstarted  = "the Machine ended before the container started"
)

// cutShort is whether the container's end is the one its Machine's end gave it.
func (c Container) cutShort() bool {
	return c.State == ContainerExited && c.Exit != nil && (c.Exit.Reason == reasonEndedUnderneath || c.Exit.Reason == reasonEndedUnstarted)
}

// ContainerScope is a call's container, carried in its context: the guest
// calls of a Machine act on the guest's own root, or on a container's.
type containerKey struct{}

// WithContainer returns a context whose guest calls act on the container of a
// Pod-form Machine. An empty name is the guest's own root.
func WithContainer(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, containerKey{}, name)
}

// ContainerOf is the container a call acts on, empty for the guest's own root.
func ContainerOf(ctx context.Context) string {
	name, _ := ctx.Value(containerKey{}).(string)
	return name
}

// GuestPod is what a Pod-form guest is booted with besides its root disk.
type GuestPod struct {
	Volumes               []GuestVolume
	ShareProcessNamespace bool
}

// GuestVolume is a volume as the guest takes it: an image volume by the
// filesystem UUID of its attached EROFS, a claim volume by that of the ext4 of
// its disk, with the group its top directory takes.
type GuestVolume struct {
	Name      string
	Medium    VolumeMedium
	SizeBytes uint64
	ImageUUID string
	DiskUUID  string
	FSGroup   uint32
}

// HasClaims reports whether the Pod has a claim volume, which needs a guest that
// serves FeatureClaims.
func (p *GuestPod) HasClaims() bool {
	return p != nil && slices.ContainsFunc(p.Volumes, func(v GuestVolume) bool { return v.Medium == VolumeClaim })
}

// GuestContainer is a container as the guest takes it: its image by the
// filesystem UUID of the attached EROFS.
type GuestContainer struct {
	ContainerSpec
	ImageUUID string
	// Run is the command line, environment, user and working directory the
	// container's spec and its image make together.
	Run ExecSpec
}

// GuestContainerStatus is what the guest answers of a container.
type GuestContainerStatus struct {
	State ContainerState
	// Process is the exec record of the container's process, nil while
	// Created.
	Process *ExecRecord
}

// imageDisk is the disk ID an attached image's drive and its guest device go
// by: no disk ID can be it, since a disk ID holds no "/".
func imageDisk(digest ImageDigest) DiskID { return DiskID("image/" + string(digest)) }

func imageDevice(digest ImageDigest, located LocatedImage) BlockDevice {
	return BlockDevice{Disk: imageDisk(digest), Path: located.Path, ReadOnly: true}
}

func imageAttachment(digest ImageDigest) DiskAttachment {
	return DiskAttachment{Disk: imageDisk(digest), ReadOnly: true}
}

func (m Machine) image(digest ImageDigest) (Layer, bool) {
	i := slices.IndexFunc(m.Images, func(l Layer) bool { return l.Digest == string(digest) })
	if i < 0 {
		return Layer{}, false
	}
	return m.Images[i], true
}

// imageUsed reports whether a volume or a container of the Machine, but for
// the container named but, uses the image.
func (m Machine) imageUsed(digest ImageDigest, but string) bool {
	if m.Pod != nil {
		for _, v := range m.Pod.Volumes {
			if v.Medium == VolumeImage && v.Image == digest {
				return true
			}
		}
	}
	for _, c := range m.Containers {
		if c.Name != but && c.Image == digest {
			return true
		}
	}
	return false
}

// ImagesOf are the images a Machine holds: those of its image volumes and of
// its containers. It is what the catalog protects from removal.
func (m Machine) ImagesOf() []ImageDigest {
	var out []ImageDigest
	add := func(d ImageDigest) {
		if d != "" && !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	if m.Pod != nil {
		for _, v := range m.Pod.Volumes {
			add(v.Image)
		}
	}
	for _, c := range m.Containers {
		add(c.Image)
	}
	return out
}

// validatePod refuses a Pod-form spec that sets a field of the image form or
// the OS form, and volumes that are not valid.
func (s Spec) validatePod() error {
	switch {
	case s.OS != nil:
		return fail(ErrInvalid, "os_boot: a Pod-form Machine has none")
	case s.Image != "":
		return fail(ErrInvalid, "image_digest: a Pod-form Machine has none")
	case len(s.Command) > 0 || len(s.Args) > 0 || len(s.Env) > 0 || s.User != "" || len(s.Files) > 0 || s.WorkingDir != "" || len(s.Probes) > 0:
		return fail(ErrInvalid, "a Pod-form Machine runs nothing of its own: its command, args, env, user, files, working_dir and probes are those of its containers")
	case s.RootDiskBytes == 0:
		return fail(ErrInvalid, "the root disk size is zero")
	case len(s.Pod.Volumes) > MaxVolumes:
		return fail(ErrInvalid, "volumes: %d volumes, at most %d", len(s.Pod.Volumes), MaxVolumes)
	}
	names := make(map[string]bool, len(s.Pod.Volumes))
	for _, v := range s.Pod.Volumes {
		switch {
		case !validVolumeName(v.Name):
			return fail(ErrInvalid, "volumes: name %q is not a DNS label", v.Name)
		case names[v.Name]:
			return fail(ErrInvalid, "volumes: name %q is given twice", v.Name)
		case v.Medium < VolumeDisk || v.Medium > VolumeClaim:
			return fail(ErrInvalid, "volumes: volume %q has a medium that is none", v.Name)
		case v.Medium == VolumeImage && v.Image == "":
			return fail(ErrInvalid, "volumes: image volume %q names no image", v.Name)
		case v.Medium == VolumeImage && v.SizeBytes != 0:
			return fail(ErrInvalid, "volumes: image volume %q has a size", v.Name)
		case v.Medium != VolumeImage && v.Image != "":
			return fail(ErrInvalid, "volumes: volume %q is not an image volume and names an image", v.Name)
		case v.Medium == VolumeClaim && (!absoluteClean(v.HostPath) || v.HostPath == "/"):
			return fail(ErrInvalid, "volumes: claim volume %q has the host path %q, which is not absolute, clean and below /", v.Name, v.HostPath)
		case v.Medium == VolumeClaim && v.SizeBytes == 0:
			return fail(ErrInvalid, "volumes: claim volume %q names no capacity", v.Name)
		case v.Medium != VolumeClaim && (v.HostPath != "" || v.FSGroup != 0):
			return fail(ErrInvalid, "volumes: volume %q is not a claim volume and names a host path or a group", v.Name)
		}
		names[v.Name] = true
	}
	return nil
}

// validVolumeName reports whether name is a DNS label of 1 to 63 lowercase
// letters, digits and '-', neither starting nor ending with '-'.
func validVolumeName(name string) bool {
	if name == "" || len(name) > 63 || name[0] == '-' || name[len(name)-1] == '-' {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

// validateContainer refuses a container spec that is not within its rules.
func (m Machine) validateContainer(c ContainerSpec) error {
	if c.Name == "" || len(c.Name) > 128 || strings.HasPrefix(c.Name, ".") {
		return fail(ErrInvalid, "the container name %q is not 1 to 128 letters, digits, '-', '_' and '.', not starting with '.'", c.Name)
	}
	for _, r := range c.Name {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			return fail(ErrInvalid, "the container name %q is not 1 to 128 letters, digits, '-', '_' and '.'", c.Name)
		}
	}
	if c.Image == "" {
		return fail(ErrInvalid, "the container's image digest is empty")
	}
	if len(c.Mounts) > MaxContainerMounts {
		return fail(ErrInvalid, "mounts: %d mounts, at most %d", len(c.Mounts), MaxContainerMounts)
	}
	paths := make(map[string]bool, len(c.Mounts))
	for _, mount := range c.Mounts {
		v, ok := m.Pod.volume(mount.Volume)
		switch {
		case !ok:
			return fail(ErrInvalid, "mounts: the Machine has no volume %q", mount.Volume)
		case !absoluteClean(mount.Path) || mount.Path == "/" || reservedMountPath(mount.Path):
			return fail(ErrInvalid, "mounts: path %q is not absolute, clean, and outside /, /proc, /sys and /dev", mount.Path)
		case paths[mount.Path]:
			return fail(ErrInvalid, "mounts: path %q is mounted twice", mount.Path)
		case mount.SubPath != "" && (path.IsAbs(mount.SubPath) || path.Clean(mount.SubPath) != mount.SubPath || mount.SubPath == ".." || strings.HasPrefix(mount.SubPath, "../")):
			return fail(ErrInvalid, "mounts: sub_path %q is not relative and clean, or leaves the volume", mount.SubPath)
		case v.Medium == VolumeImage && !mount.ReadOnly:
			// An image volume is bound read-only wherever it is mounted; the
			// guest binds it so, whatever the mount says.
		}
		paths[mount.Path] = true
	}
	return c.checkRun()
}

// reservedMountPath is a path a container's mount may not be at or below.
func reservedMountPath(p string) bool {
	for _, dir := range []string{"/proc", "/sys", "/dev"} {
		if p == dir || strings.HasPrefix(p, dir+"/") {
			return true
		}
	}
	return false
}

// checkRun refuses the run fields of a container as a Machine's are refused.
func (c ContainerSpec) checkRun() error {
	return Spec{Command: c.Command, Args: c.Args, Env: c.Env, User: c.User, Files: c.Files, WorkingDir: c.WorkingDir, Probes: c.Probes}.validateRun()
}

// requirePod is the Machine of a call that needs a Pod-form one in the state.
func (s *service) podMachine(id MachineID, call string) (*Record, Machine, error) {
	rec, err := s.machine(id)
	if err != nil {
		return nil, Machine{}, err
	}
	s.mu.Lock()
	m := rec.Machine.clone()
	s.mu.Unlock()
	if m.Pod == nil {
		return nil, Machine{}, fail(ErrPreconditionFailed, "Machine %q is not of the Pod form; %s needs one", id, call)
	}
	return rec, m, nil
}

// requirePodRunning is podMachine for a call that needs the Machine Running
// with an agent that serves the container calls.
func (s *service) podRunning(id MachineID, call string) (*Record, Machine, error) {
	rec, m, err := s.podMachine(id, call)
	if err != nil {
		return nil, Machine{}, err
	}
	if m.State != StateRunning {
		return nil, Machine{}, fail(ErrPreconditionFailed, "Machine %q is %s; %s needs Running", id, m.State, call)
	}
	if !m.Agent.Serves(FeatureContainers) {
		return nil, Machine{}, fail(ErrPreconditionFailed, "Machine %q's guest does not serve %q, so %s is refused", id, FeatureContainers, call)
	}
	return rec, m, nil
}

// guestContainer is the container as the guest takes it, with the command line
// its spec and the image's run configuration make.
func (s *service) guestContainer(c ContainerSpec, located LocatedImage, uuid string) (GuestContainer, error) {
	run, user, err := Spec{Command: c.Command, Args: c.Args, Env: c.Env, User: c.User, WorkingDir: c.WorkingDir}.runOn(c.Image, located.Run)
	if err != nil {
		return GuestContainer{}, err
	}
	run.User, run.AdditionalGIDs = user, c.AdditionalGIDs
	return GuestContainer{ContainerSpec: c, ImageUUID: uuid, Run: run}, nil
}

func (s *service) locateImage(ctx context.Context, digest ImageDigest) (LocatedImage, error) {
	located, err := s.images.Locate(ctx, digest)
	switch {
	case errors.Is(err, ErrImageAbsent):
		return LocatedImage{}, fail(ErrNotFound, "image %s is not on the node", digest)
	case err != nil:
		return LocatedImage{}, fail(ErrFailed, "locate image %s: %v", digest, err)
	}
	return located, nil
}

// CreateContainer creates a container in the Running Pod-form Machine, at
// most once per request ID. The image is attached to the Machine read-only,
// once however many containers use it, before the agent is asked.
func (s *service) CreateContainer(ctx context.Context, id MachineID, request RequestID, spec ContainerSpec) error {
	if request == "" {
		return fail(ErrInvalid, "the request ID is empty")
	}
	spec = spec.clone()
	defer s.lock(id)()
	ctx, cancel := s.accepted(ctx, 0)
	defer cancel()
	rec, m, err := s.podMachine(id, "create container")
	if err != nil {
		return err
	}
	if held, ok := m.container(spec.Name); ok {
		if held.Request == request && reflect.DeepEqual(held.ContainerSpec, spec) {
			return nil
		}
		return fail(ErrConflict, "container %q exists under another request ID or other parameters", spec.Name)
	}
	if m.State != StateRunning {
		return fail(ErrPreconditionFailed, "Machine %q is %s; create container needs Running", id, m.State)
	}
	if !m.Agent.Serves(FeatureContainers) {
		return fail(ErrPreconditionFailed, "Machine %q's guest does not serve %q, so create container is refused", id, FeatureContainers)
	}
	if err := m.validateContainer(spec); err != nil {
		return err
	}
	// Shared from locating the image until the record is set, so Remove image
	// cannot pass between the two.
	defer s.catalog.HoldImage(spec.Image)()
	located, err := s.locateImage(ctx, spec.Image)
	if err != nil {
		return err
	}
	attached := m
	if _, ok := m.image(spec.Image); !ok {
		if len(m.Images) >= MaxLayers {
			return fail(ErrPreconditionFailed, "Machine %q has %d images, the most it attaches", id, MaxLayers)
		}
		if !s.driver.Info().has(CapabilityDiskHotplug) {
			return fail(ErrUnsupported, "the Driver cannot hot-plug, so it cannot attach an image to a Running Machine")
		}
		attached = m.clone()
		attached.Images = append(attached.Images, Layer{Digest: string(spec.Image), UUID: located.UUID})
		if err := s.commit(ctx, rec, attached); err != nil {
			return fail(ErrFailed, "record image %s: %v", spec.Image, err)
		}
		if err := s.plugImage(ctx, rec, spec.Image, located, m); err != nil {
			return err
		}
	}
	uuid := located.UUID
	if l, ok := attached.image(spec.Image); ok && l.UUID != "" {
		uuid = l.UUID
	}
	gc, err := s.guestContainer(spec, located, uuid)
	if err != nil {
		return s.unplugUnused(ctx, rec, attached, m, spec.Image, err)
	}
	status, err := s.guestCreates(ctx, id, gc)
	if err != nil {
		return s.unplugUnused(ctx, rec, attached, m, spec.Image, guestFailure(err, "create container"))
	}
	next := attached.clone()
	next.Containers = append(next.Containers, Container{ContainerSpec: spec, Request: request, State: stateOf(status.State)})
	slices.SortFunc(next.Containers, func(a, b Container) int { return strings.Compare(a.Name, b.Name) })
	if err := s.commit(ctx, rec, next); err != nil {
		return s.unrecorded(rec, err)
	}
	return nil
}

// guestCreates, guestStarts and guestStops have the guest act on a container,
// giving way to a stop of the Machine, whose lock the caller holds.
func (s *service) guestCreates(ctx context.Context, id MachineID, c GuestContainer) (status GuestContainerStatus, err error) {
	err = s.givingWay(ctx, id, func(ctx context.Context) error {
		status, err = s.guest.CreateContainer(ctx, id, c)
		return err
	})
	return status, err
}

func (s *service) guestStarts(ctx context.Context, id MachineID, name string) (status GuestContainerStatus, err error) {
	err = s.givingWay(ctx, id, func(ctx context.Context) error {
		status, err = s.guest.StartContainer(ctx, id, name)
		return err
	})
	return status, err
}

func (s *service) guestStops(ctx context.Context, id MachineID, name string, signal int32, grace time.Duration) (status GuestContainerStatus, err error) {
	err = s.givingWay(ctx, id, func(ctx context.Context) error {
		status, err = s.guest.StopContainer(ctx, id, name, signal, grace)
		return err
	})
	return status, err
}

// stateOf is the state a guest answered, Created for one that said none.
func stateOf(state ContainerState) ContainerState {
	if state == 0 {
		return ContainerCreated
	}
	return state
}

// unplugUnused ends a failed Create container: the image this call attached,
// if no other container uses it, is detached and the record set back, and the
// failure returned.
func (s *service) unplugUnused(ctx context.Context, rec *Record, attached, without Machine, digest ImageDigest, failure error) error {
	if len(attached.Images) == len(without.Images) {
		return failure
	}
	ctx, cancel := s.compensating(ctx)
	defer cancel()
	if err := s.unplugImage(ctx, rec, digest, without); err != nil {
		return err
	}
	return failure
}

// plugImage puts an image the record lists on the running VMM and has the
// guest find it. A step that fails is undone and the record set back to
// without.
func (s *service) plugImage(ctx context.Context, rec *Record, digest ImageDigest, located LocatedImage, without Machine) error {
	id, dev := rec.ID, imageDevice(digest, located)
	if err := s.driver.AttachDisk(ctx, id, dev); err != nil {
		ctx, cancel := s.compensating(ctx)
		defer cancel()
		if cerr := s.commit(ctx, rec, without); cerr != nil {
			return s.unrecorded(rec, cerr)
		}
		return fail(ErrFailed, "attach image %s: %v", digest, err)
	}
	if err := s.guestFindsDisk(ctx, id, imageAttachment(digest)); err != nil {
		ctx, cancel := s.compensating(ctx)
		defer cancel()
		if derr := s.driver.DetachDisk(ctx, id, dev.Disk); derr != nil {
			return s.diverged(rec, "image %s is on the VMM, the guest could not find it (%v) and the Driver could not detach it: %v", digest, err, derr)
		}
		if cerr := s.commit(ctx, rec, without); cerr != nil {
			return s.unrecorded(rec, cerr)
		}
		return fail(ErrFailed, "the guest could not find image %s: %v", digest, err)
	}
	return nil
}

// unplugImage has the guest release the image and the VMM drop it, then
// records the Machine as without. A guest that never found the image has
// nothing to release.
func (s *service) unplugImage(ctx context.Context, rec *Record, digest ImageDigest, without Machine) error {
	id, disk := rec.ID, imageDisk(digest)
	if err := s.guestReleasesDisk(ctx, id, disk, true); err != nil && !errors.Is(err, ErrDiskUnknown) {
		return fail(ErrFailed, "the guest could not release image %s: %v", digest, err)
	}
	if err := s.driver.DetachDisk(ctx, id, disk); err != nil {
		return fail(ErrFailed, "detach image %s: %v", digest, err)
	}
	if err := s.commit(ctx, rec, without); err != nil {
		return s.unrecorded(rec, err)
	}
	return nil
}

// plugImagesAtStart puts each image the Machine names on the VMM Start has
// booted, after its disks, and has the guest find it. Each is located anew: the
// node's file of an image is where the image is now.
func (s *service) plugImagesAtStart(ctx context.Context, m Machine) (Machine, error) {
	next := m
	for i, l := range m.Images {
		digest := ImageDigest(l.Digest)
		located, err := s.images.Locate(ctx, digest)
		if err != nil {
			return m, fmt.Errorf("locate image %s: %w", digest, err)
		}
		if err := s.driver.AttachDisk(ctx, m.ID, imageDevice(digest, located)); err != nil {
			return m, fmt.Errorf("attach image %s: %w", digest, err)
		}
		if err := s.guest.FindDisk(ctx, m.ID, imageAttachment(digest)); err != nil {
			return m, fmt.Errorf("the guest could not find image %s: %w", digest, err)
		}
		if located.UUID != l.UUID {
			if &next.Images[0] == &m.Images[0] {
				next.Images = slices.Clone(m.Images)
			}
			next.Images[i].UUID = located.UUID
		}
	}
	return next, nil
}

// guestPod is the Pod the guest is booted with: the volumes, an image volume
// by the filesystem UUID of its image and a claim volume by that of its disk.
func (m Machine) guestPod(claims heldClaims) (*GuestPod, error) {
	pod := &GuestPod{ShareProcessNamespace: m.Pod.ShareProcessNamespace}
	for _, v := range m.Pod.Volumes {
		gv := GuestVolume{Name: v.Name, Medium: v.Medium, SizeBytes: v.SizeBytes}
		if v.Medium == VolumeImage {
			l, ok := m.image(v.Image)
			if !ok {
				return nil, fmt.Errorf("image volume %q: the Machine has not attached image %s", v.Name, v.Image)
			}
			gv.ImageUUID = l.UUID
		}
		if v.Medium == VolumeClaim {
			gv.DiskUUID, gv.FSGroup = claims.uuid(v.Name), v.FSGroup
		}
		pod.Volumes = append(pod.Volumes, gv)
	}
	return pod, nil
}

// StartContainer starts the process of a Created container; a Running one is a
// success. An Exited one the guest still holds is ErrPreconditionFailed: a
// restart is a new container. An Exited one the guest no longer holds, because
// the Machine ended and has started again, is made again in the guest over the
// writable layer the root disk kept, and started.
func (s *service) StartContainer(ctx context.Context, id MachineID, name string) error {
	defer s.lock(id)()
	ctx, cancel := s.accepted(ctx, 0)
	defer cancel()
	rec, m, err := s.podRunning(id, "start container")
	if err != nil {
		return err
	}
	c, ok := m.container(name)
	if !ok {
		return fail(ErrNotFound, "Machine %q has no container %q", id, name)
	}
	switch c.State {
	case ContainerRunning:
		return nil
	case ContainerExited:
		return s.restartContainer(ctx, rec, m, c)
	}
	status, err := s.guestStarts(ctx, id, name)
	if err != nil {
		return guestFailure(err, "start container")
	}
	next := m.clone()
	i := slices.IndexFunc(next.Containers, func(x Container) bool { return x.Name == name })
	next.Containers[i].StartedAt = s.clock.Now()
	next.Containers[i].applyStatus(status, s.clock.Now())
	if err := s.commit(ctx, rec, next); err != nil {
		return s.unrecorded(rec, err)
	}
	return nil
}

// restartContainer starts an Exited container again on the writable layer its
// Machine's root disk kept. The guest answers a container it still holds as it
// stands, Exited: its process ended in a guest that kept running, and that is a
// new container, not a restart. One it does not hold is Created over the layer
// its name has on the root disk.
func (s *service) restartContainer(ctx context.Context, rec *Record, m Machine, c Container) error {
	refused := fail(ErrPreconditionFailed, "container %q has exited; a restart is a new container", c.Name)
	if !c.cutShort() {
		// Its process ended of itself, as an init container's does.
		return refused
	}
	defer s.catalog.HoldImage(c.Image)()
	located, err := s.locateImage(ctx, c.Image)
	if err != nil {
		return err
	}
	l, ok := m.image(c.Image)
	if !ok {
		return refused
	}
	gc, err := s.guestContainer(c.ContainerSpec, located, l.UUID)
	if err != nil {
		return err
	}
	status, err := s.guestCreates(ctx, m.ID, gc)
	if err != nil {
		return guestFailure(err, "restart container")
	}
	if status.State != ContainerCreated {
		return refused
	}
	status, err = s.guestStarts(ctx, m.ID, c.Name)
	if err != nil {
		return guestFailure(err, "start container")
	}
	next := m.clone()
	i := slices.IndexFunc(next.Containers, func(x Container) bool { return x.Name == c.Name })
	now := s.clock.Now()
	next.Containers[i].State, next.Containers[i].Exit, next.Containers[i].EndedAt = ContainerCreated, nil, time.Time{}
	next.Containers[i].StartedAt = now
	next.Containers[i].applyStatus(status, now)
	if err := s.commit(ctx, rec, next); err != nil {
		return s.unrecorded(rec, err)
	}
	return nil
}

// applyStatus records what the guest answered of the container.
func (c *Container) applyStatus(status GuestContainerStatus, now time.Time) {
	if status.State != 0 {
		c.State = status.State
	}
	if c.State == ContainerExited && status.Process != nil {
		exit := *status.Process
		exit.ID = entrypointExec
		c.Exit = &exit
		c.EndedAt = exit.EndedAt
		if c.EndedAt.IsZero() {
			c.EndedAt = now
		}
		if c.StartedAt.IsZero() && exit.Status != ExecNotStarted {
			c.StartedAt = now
		}
	}
}

// sigKill is the number of SIGKILL in the guest.
const sigKill = 9

// StopContainer signals the container's process and kills it, every process of
// its cgroup included, if it has not ended when the grace period ends. A
// container that does not run is a success with no change.
func (s *service) StopContainer(ctx context.Context, id MachineID, name string, signal int32, grace time.Duration) error {
	switch {
	case signal < 0 || signal > 64:
		return fail(ErrInvalid, "%d is not a signal number from 1 to 64", signal)
	case grace < 0:
		return fail(ErrInvalid, "the grace period is negative")
	}
	defer s.lock(id)()
	// The grace period is part of the call.
	ctx, cancel := s.accepted(ctx, grace)
	defer cancel()
	rec, m, err := s.podRunning(id, "stop container")
	if err != nil {
		return err
	}
	c, ok := m.container(name)
	if !ok {
		return fail(ErrNotFound, "Machine %q has no container %q", id, name)
	}
	if c.State == ContainerExited && signal == sigKill {
		// Its process has ended, and what that process started may not have:
		// SIGKILL ends all of its cgroup (ADR 0245). The record stands.
		if _, err := s.guestStops(ctx, id, name, signal, 0); err != nil && !errors.Is(err, ErrContainerAbsent) {
			return guestFailure(err, "stop container")
		}
		return nil
	}
	if c.State != ContainerRunning {
		return nil
	}
	status, err := s.guestStops(ctx, id, name, signal, grace)
	if err != nil {
		return guestFailure(err, "stop container")
	}
	next := m.clone()
	i := slices.IndexFunc(next.Containers, func(x Container) bool { return x.Name == name })
	next.Containers[i].applyStatus(status, s.clock.Now())
	if err := s.commit(ctx, rec, next); err != nil {
		return s.unrecorded(rec, err)
	}
	return nil
}

// DeleteContainer deletes a container that does not run, with its writable
// layer, and the image it was the last to use. A container the Machine does
// not have is a success.
func (s *service) DeleteContainer(ctx context.Context, id MachineID, name string) error {
	defer s.lock(id)()
	ctx, cancel := s.accepted(ctx, 0)
	defer cancel()
	rec, m, err := s.podMachine(id, "delete container")
	if err != nil {
		return err
	}
	c, ok := m.container(name)
	if !ok {
		return nil
	}
	if c.State == ContainerRunning {
		return fail(ErrPreconditionFailed, "container %q is running; stop it first", name)
	}
	if m.State == StatePaused {
		// The VMM holds the container's image disk and the guest cannot
		// release it while the Machine is paused, so the record would drop an
		// image the VMM still has.
		return fail(ErrPreconditionFailed, "Machine %q is Paused and its guest cannot release the image; resume it first", id)
	}
	running := m.State == StateRunning && m.Agent.Serves(FeatureContainers)
	if running {
		// A guest that restarted under the record has no such container: its
		// writable layer is on the root disk, and the call is a success.
		err := s.givingWay(ctx, id, func(ctx context.Context) error {
			return s.guest.DeleteContainer(ctx, id, name)
		})
		if err != nil && !errors.Is(err, ErrContainerAbsent) {
			return guestFailure(err, "delete container")
		}
	}
	next := m.clone()
	next.Containers = slices.DeleteFunc(next.Containers, func(x Container) bool { return x.Name == name })
	if !running && !slices.Contains(next.DeletedLayers, name) {
		// The guest is not there to remove the layer: the next boot does.
		next.DeletedLayers = append(next.DeletedLayers, name)
	}
	s.unfollowContainerProbes(id, name)
	if !next.imageUsed(c.Image, "") {
		if _, attached := next.image(c.Image); attached {
			next.Images = slices.DeleteFunc(slices.Clone(next.Images), func(l Layer) bool { return l.Digest == string(c.Image) })
			if running {
				return s.unplugImage(ctx, rec, c.Image, next)
			}
		}
	}
	if err := s.commit(ctx, rec, next); err != nil {
		return s.unrecorded(rec, err)
	}
	return nil
}

// containersAnswer is how long a guest may take to say how the containers of
// its Machine are, after which they are reported as they are recorded.
const containersAnswer = 5 * time.Second

// settleContainers records the end of each running container whose process
// has ended since it was last read. It does nothing when a call holds the
// Machine.
func (s *service) settleContainers(ctx context.Context, id MachineID) {
	rec, ok := s.lookup(id)
	if !ok {
		return
	}
	s.mu.Lock()
	m := rec.Machine
	running := m != nil && m.State == StateRunning && m.Pod != nil && slices.ContainsFunc(m.Containers, func(c Container) bool { return c.State == ContainerRunning })
	s.mu.Unlock()
	if !running {
		return
	}
	unlock, ok := s.tryLock(id)
	if !ok {
		return
	}
	defer unlock()
	s.mu.Lock()
	cur := rec.Machine.clone()
	s.mu.Unlock()
	if cur.State != StateRunning {
		return
	}
	next := cur.clone()
	changed := false
	asking, cancel := context.WithTimeout(ctx, s.containersAnswer)
	defer cancel()
	for i, c := range cur.Containers {
		if c.State != ContainerRunning {
			continue
		}
		// A repeated start of a started container answers it as it is and
		// starts nothing (guest.proto, StartContainer). Reading its process's
		// output would not do: that stream follows the output and ends only
		// when the process does.
		status, err := s.guest.StartContainer(asking, id, c.Name)
		if err != nil || status.State != ContainerExited {
			continue
		}
		next.Containers[i].applyStatus(status, s.clock.Now())
		changed = true
	}
	if changed {
		_ = s.commit(ctx, rec, next)
	}
}

// endContainers is the Machine whose VM ended with each running container
// ended as a VM that ended under it ends one: Exited with 255.
func (m Machine) endContainers(now time.Time) Machine {
	if !slices.ContainsFunc(m.Containers, func(c Container) bool { return c.State != ContainerExited }) {
		return m
	}
	m.Containers = cloneContainers(m.Containers)
	for i, c := range m.Containers {
		switch c.State {
		case ContainerRunning:
			m.Containers[i].State = ContainerExited
			m.Containers[i].Exit = &ExecRecord{ID: entrypointExec, Status: ExecExited, ExitCode: ExitUnderneath, Reason: reasonEndedUnderneath}
			m.Containers[i].EndedAt = now
		case ContainerCreated:
			m.Containers[i].State = ContainerExited
			m.Containers[i].Exit = &ExecRecord{ID: entrypointExec, Status: ExecNotStarted, Reason: reasonEndedUnstarted}
		}
	}
	return m
}

// containerRunning refuses a guest call that names a container the Machine
// does not have, or one that does not run, as the call's container.
func (s *service) containerRunning(ctx context.Context, id MachineID, call string) error {
	name := ContainerOf(ctx)
	if name == "" {
		return nil
	}
	rec, err := s.machine(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	m := rec.Machine.clone()
	s.mu.Unlock()
	if m.Pod == nil {
		return fail(ErrInvalid, "Machine %q is not of the Pod form and takes no container, which %s names as %q", id, call, name)
	}
	c, ok := m.container(name)
	if !ok {
		return fail(ErrNotFound, "Machine %q has no container %q", id, name)
	}
	if c.State != ContainerRunning {
		return fail(ErrPreconditionFailed, "container %q of Machine %q is not running", name, id)
	}
	return nil
}

// containerKnown refuses a guest call that names a container the Machine does
// not have, whatever its state: a call that only reads what a container's
// process left.
func (s *service) containerKnown(ctx context.Context, id MachineID, call string) error {
	name := ContainerOf(ctx)
	if name == "" {
		return nil
	}
	rec, err := s.machine(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	m := rec.Machine.clone()
	s.mu.Unlock()
	if m.Pod == nil {
		return fail(ErrInvalid, "Machine %q is not of the Pod form and takes no container, which %s names as %q", id, call, name)
	}
	if _, ok := m.container(name); !ok {
		return fail(ErrNotFound, "Machine %q has no container %q", id, name)
	}
	return nil
}

// readContainerEntrypoint is ReadExecOutput of the exec "entrypoint" of a
// container: the container's process. While the VM runs, the guest answers it,
// for a container that has ended too: the guest holds its output until the
// container is deleted, and a process that ends at once is read only after its
// end is recorded. The end answered is then the record's, and the record alone
// answers where the guest no longer holds the process or cannot be reached, or
// the VM has ended.
func (s *service) readContainerEntrypoint(ctx context.Context, id MachineID, after, tail uint64, send func(OutputChunk) error) (ExecRecord, error) {
	if err := s.containerKnown(ctx, id, "read exec output"); err != nil {
		return ExecRecord{}, err
	}
	name := ContainerOf(ctx)
	rec, err := s.machine(id)
	if err != nil {
		return ExecRecord{}, err
	}
	read := func() (Machine, Container) {
		s.mu.Lock()
		defer s.mu.Unlock()
		m := rec.Machine.clone()
		c, _ := m.container(name)
		return m, c
	}
	m, c := read()
	if m.State == StateRunning && c.State == ContainerRunning {
		record, _, err := s.execs.readGuest(ctx, id, entrypointExec, OutputRead{After: after, Tail: tail}, send)
		if err != nil {
			return ExecRecord{}, err
		}
		if record.Status != ExecStarted {
			s.settleContainers(ctx, id)
		}
		return record, nil
	}
	switch c.State {
	case ContainerCreated:
		return ExecRecord{}, fail(ErrPreconditionFailed, "container %q of Machine %q is not running and has not started", name, id)
	}
	if c.Exit != nil {
		if m.State == StateRunning {
			if _, unreached, err := s.execs.readGuest(ctx, id, entrypointExec, OutputRead{After: after, Tail: tail}, send); err != nil && !unreached && !errors.Is(err, ErrNotFound) {
				return ExecRecord{}, err
			}
		}
		return *c.Exit, nil
	}
	return ExecRecord{ID: entrypointExec, Status: ExecCutShort, Reason: "the Machine ended and holds no end of the container's process"}, nil
}
