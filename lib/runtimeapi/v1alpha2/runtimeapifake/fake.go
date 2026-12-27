// Package runtimeapifake is an in-memory implementation of the runtime API, v1alpha2, for the
// tests of a client: a node with no VMM and no guest, whose Machines change state as
// docs/architecture/runtime-api.md says and whose answers runtimeapitest checks. It counts as the
// API's second implementation only while the version is below v1 (docs/convention/interfaces.md).
//
// It serves every call of the version: runtime info, the Machine lifecycle (create, start, stop,
// pause, resume, snapshot, restore, delete) in the image form and the OS form, inspect and list,
// the event stream, the deadline and each Machine's own fence, the disks a client creates with
// their attach, detach, resize, disk snapshots, reads as a stream and creation from one, Set
// resources, the snapshots, pulls of the images WithPullable offers, the list of the images it
// holds and their removal, a host directory below the root WithHostDirectoryRoot names, the boot
// sets a client adds, Set network policy, the file calls (read,
// write, patch, list, search) over an in-memory filesystem each Machine has while Running, exec
// with its companions (read output, write input, signal, resize terminal) running the programs of
// exec.go in place of a command, in the environment, working directory and user layered as the
// guest layers them, and a console that writes back what a session sends,
// as a terminal's echo does. It holds the latest DefaultEventRetention events, or as many as
// WithEventRetention says. A Machine runs no entrypoint, so it reports every probe as UNKNOWN.
// Without WithMachinePrefix the node has no network, so it states no Machine prefix, gives no
// Machine an address and refuses a request for an address or a routed prefix; with it, it serves
// IPv4 of that prefix (network.go).
package runtimeapifake

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"net/netip"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// Version is the API version the fake serves, as runtime info names it.
const Version = "mica.runtime.v1alpha2"

// DriverName and DriverVersion name the fake's one Driver in runtime info and on each Machine.
const (
	DriverName    = "runtimeapifake"
	DriverVersion = "1"
	// GuestAgentDigest is the Guest Agent initrd digest the fake's Driver reports pinned.
	GuestAgentDigest = "6a4e3c1d4f2a9e7b5d6c8a1f2e3d0b8f6a4e3c1d4f2a9e7b5d6c8a1f2e3d0b8f"
	cpuModel         = "runtimeapifake"
)

// MaxVCPUs is the most vCPUs the fake's Driver accepts for a Machine, its one limit.
const MaxVCPUs = 32

// The host the fake stands for, as runtime info reports its capacity: the state directory's
// filesystem has StateBytes, less the sizes of the disks the node holds.
const (
	HostCPUs        = 8
	HostMemoryBytes = 32 << 30
	StateBytes      = 1 << 40
)

// KernelName is the one kernel the fake offers, its default.
const KernelName = "default"

// KernelDigest is the SHA-256 in hex of the one kernel the fake offers: that of the bytes
// "runtimeapifake kernel", which the fake holds in place of a kernel file.
var KernelDigest = func() string {
	sum := sha256.Sum256([]byte("runtimeapifake kernel"))
	return hex.EncodeToString(sum[:])
}()

// Server is the fake node. The zero value is not usable; New makes one.
type Server struct {
	v1alpha2.UnimplementedRuntimeServiceServer

	capabilities []v1alpha2.Capability
	now          func() time.Time
	// hostRoot is the root WithHostDirectoryRoot names, and hostOwner the owner it gives each
	// directory below it; hostRoot is empty on a node that allows none.
	hostRoot  string
	hostOwner [2]uint32
	// prefix is the Machine prefix WithMachinePrefix names; the zero prefix on a node with no
	// network.
	prefix netip.Prefix

	mu     sync.Mutex
	images map[string]*v1alpha2.Image
	// imageConfigs are the run configurations of the images ProvideConfigured gave the node.
	imageConfigs  map[string]ImageConfig
	machines      map[string]*machine
	disks         map[string]*disk
	snapshots     map[string]*snapshot
	diskSnapshots map[string]*diskSnapshot
	// pullable are the images a pull fetches, by digest.
	pullable map[string]pullable
	// layers are the layers the node's layer directory holds, by digest; nil on a node with no
	// layer directory.
	layers map[string]layerFile
	// bootSets are the boot sets a client added, by name, with the Creates resolving each.
	bootSets map[string]*bootSet
	// claims are the disks the node keeps in the claims' filesystems, by host path.
	claims   map[string]*claimDisk
	deadline fence
	// events are the latest eventRetention events, oldest first, after the dropped ones.
	events         []*v1alpha2.WatchEventsResponse
	dropped        uint64
	eventRetention int
	// appended is closed and replaced each time an event is appended, waking every stream.
	appended chan struct{}
	stopped  chan struct{}
	stopOnce sync.Once
}

// Option sets what the fake node offers.
type Option func(*Server)

// WithCapabilities sets the Driver's capabilities. Without it the Driver has the snapshot, the
// disk hotplug, the CPU, memory and disk resize, the console, the nested virtualization and the
// shared memory capabilities.
func WithCapabilities(capabilities ...v1alpha2.Capability) Option {
	return func(s *Server) { s.capabilities = slices.Clone(capabilities) }
}

// DefaultEventRetention is how many of its latest events the fake holds unless
// WithEventRetention says otherwise, the figure the daemon holds.
const DefaultEventRetention = 1024

// WithEventRetention sets how many of its latest events the fake holds for a stream that resumes;
// a figure below one is one.
func WithEventRetention(n int) Option {
	return func(s *Server) { s.eventRetention = max(n, 1) }
}

// New returns a fake node holding no image, Machine, disk or snapshot, its deadline not armed.
func New(options ...Option) *Server {
	s := &Server{
		capabilities: []v1alpha2.Capability{
			v1alpha2.Capability_CAPABILITY_SNAPSHOT, v1alpha2.Capability_CAPABILITY_DISK_HOTPLUG, v1alpha2.Capability_CAPABILITY_CPU_RESIZE,
			v1alpha2.Capability_CAPABILITY_MEMORY_RESIZE, v1alpha2.Capability_CAPABILITY_DISK_RESIZE, v1alpha2.Capability_CAPABILITY_CONSOLE,
			v1alpha2.Capability_CAPABILITY_NESTED_VIRTUALIZATION, v1alpha2.Capability_CAPABILITY_SHARED_MEMORY,
		},
		now:            time.Now,
		images:         map[string]*v1alpha2.Image{},
		imageConfigs:   map[string]ImageConfig{},
		machines:       map[string]*machine{},
		disks:          map[string]*disk{},
		snapshots:      map[string]*snapshot{},
		claims:         map[string]*claimDisk{},
		diskSnapshots:  map[string]*diskSnapshot{},
		pullable:       map[string]pullable{},
		bootSets:       map[string]*bootSet{},
		appended:       make(chan struct{}),
		stopped:        make(chan struct{}),
		eventRetention: DefaultEventRetention,
	}
	s.deadline.machineID = ""
	for _, o := range options {
		o(s)
	}
	return s
}

// Provide makes the node hold an image of the digest, of the size, stored now, as a pull would.
func (s *Server) Provide(digest string, sizeBytes uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.images[digest] = &v1alpha2.Image{Digest: digest, SizeBytes: sizeBytes, CreatedAt: timestamppb.New(s.now())}
}

// ImageConfig is the run part of an image's config that an exec takes its defaults from, under the
// Machine's: the environment, the working directory and the user in the OCI form.
type ImageConfig struct {
	Env        map[string]string
	WorkingDir string
	User       string
}

// ProvideConfigured is Provide for an image whose config sets the environment, working directory
// and user an exec on its Machines starts from.
func (s *Server) ProvideConfigured(digest string, sizeBytes uint64, config ImageConfig) {
	s.Provide(digest, sizeBytes)
	s.mu.Lock()
	defer s.mu.Unlock()
	config.Env = maps.Clone(config.Env)
	s.imageConfigs[digest] = config
}

// WithPullable makes the image of the digest, of the size, one a pull of any repository fetches,
// served as an OCI image manifest. A pull of another digest fails as a registry that does not
// hold it does.
func WithPullable(digest string, sizeBytes uint64) Option {
	return WithPullableManifest(digest, sizeBytes, MediaTypeOCIManifest)
}

// The manifest media types a pull reads (runtime-api.md, Images): the OCI image manifest and
// index, and the Docker image manifest v2 schema 2 and manifest list, which it reads as the OCI
// ones. The Docker schema 1 types, and any other, fail the pull.
const (
	MediaTypeOCIManifest      = "application/vnd.oci.image.manifest.v1+json"
	MediaTypeOCIIndex         = "application/vnd.oci.image.index.v1+json"
	MediaTypeDockerManifest   = "application/vnd.docker.distribution.manifest.v2+json"
	MediaTypeDockerList       = "application/vnd.docker.distribution.manifest.list.v2+json"
	MediaTypeDockerSchema1    = "application/vnd.docker.distribution.manifest.v1+prettyjws"
	MediaTypeDockerSchema1Raw = "application/vnd.docker.distribution.manifest.v1+json"
)

// pullable is an image a pull fetches: its size and the media type of the manifest the registry
// serves for it.
type pullable struct {
	sizeBytes uint64
	mediaType string
}

// WithPullableManifest is WithPullable for an image whose registry serves its manifest with the
// media type, which a pull of it reads as a pull does.
func WithPullableManifest(digest string, sizeBytes uint64, mediaType string) Option {
	return func(s *Server) { s.pullable[digest] = pullable{sizeBytes: sizeBytes, mediaType: mediaType} }
}

// WithHostDirectoryRoot makes the node allow a Machine one directory strictly below root, as a
// node whose configuration has a host_directory section does, and gives the Driver
// CAPABILITY_HOST_DIRECTORY. The fake has no host filesystem: every absolute, clean path below
// root names a directory, with no link in it, owned by uid and gid.
func WithHostDirectoryRoot(root string, uid, gid uint32) Option {
	return func(s *Server) {
		s.hostRoot, s.hostOwner = root, [2]uint32{uid, gid}
		s.capabilities = append(s.capabilities, v1alpha2.Capability_CAPABILITY_HOST_DIRECTORY)
	}
}

// Stop ends every event stream, as a node that stops does, and every timer of a deadline.
func (s *Server) Stop() {
	s.stopOnce.Do(func() {
		close(s.stopped)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.deadline.cancel()
		for _, m := range s.machines {
			if m.fence != nil {
				m.fence.cancel()
			}
		}
	})
}

func (s *Server) capable(c v1alpha2.Capability) bool { return slices.Contains(s.capabilities, c) }

// GetRuntimeInfo implements v1alpha2.RuntimeServiceServer.
func (s *Server) GetRuntimeInfo(context.Context, *v1alpha2.GetRuntimeInfoRequest) (*v1alpha2.GetRuntimeInfoResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var used uint64
	for _, d := range s.disks {
		used += d.pb.GetSizeBytes()
	}
	sets := make([]*v1alpha2.BootSet, 0, len(s.bootSets))
	for _, b := range sortedValues(s.bootSets) {
		sets = append(sets, proto.CloneOf(b.pb))
	}
	return &v1alpha2.GetRuntimeInfoResponse{
		ApiVersions:    []string{Version},
		Release:        v1alpha2.Release,
		EventRetention: uint32(s.eventRetention),
		Drivers: []*v1alpha2.DriverInfo{{
			Driver:           &v1alpha2.Driver{Name: DriverName, Version: DriverVersion},
			Capabilities:     slices.Clone(s.capabilities),
			CpuModel:         cpuModel,
			Limits:           &v1alpha2.DriverLimits{MaxVcpus: MaxVCPUs},
			GuestAgentDigest: GuestAgentDigest,
		}},
		Capacity: &v1alpha2.NodeCapacity{
			Cpus: HostCPUs, MemoryBytes: HostMemoryBytes, StateTotalBytes: StateBytes, StateAvailableBytes: StateBytes - min(used, StateBytes),
			Machines: uint32(len(s.machines)),
		},
		Kernels:         []*v1alpha2.NodeKernel{{Name: KernelName, Digest: KernelDigest, IsDefault: true}},
		BootSets:        sets,
		MachinePrefixes: s.machinePrefixes(),
	}, nil
}

// ListImages implements v1alpha2.RuntimeServiceServer.
func (s *Server) ListImages(context.Context, *v1alpha2.ListImagesRequest) (*v1alpha2.ListImagesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	resp := &v1alpha2.ListImagesResponse{}
	for _, digest := range slices.Sorted(maps.Keys(s.images)) {
		resp.Images = append(resp.Images, proto.CloneOf(s.images[digest]))
	}
	return resp, nil
}

// sortedValues returns the values of m ordered by key.
func sortedValues[V any](m map[string]V) []V {
	out := make([]V, 0, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		out = append(out, m[k])
	}
	return out
}

func byID[T interface{ GetId() string }](a, b T) int { return cmp.Compare(a.GetId(), b.GetId()) }

func fail(kind v1alpha2.OutcomeKind, format string) error { return v1alpha2.NewError(kind, format) }

// invalid is the refusal of a request the node rejects as not valid.
func invalid(reason string) error { return fail(v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, reason) }
