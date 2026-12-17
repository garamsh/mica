// Package runtimeapifake is an in-memory implementation of the runtime API, v1alpha2, for the
// tests of a client: a node with no VMM and no guest, whose Machines change state as
// docs/architecture/runtime-api.md says and whose answers runtimeapitest checks. It counts as the
// API's second implementation only while the version is below v1 (docs/convention/interfaces.md).
//
// It serves runtime info, the Machine lifecycle (create, start, stop, pause, resume, snapshot,
// restore, delete), inspect and list, the event stream, the deadline and each Machine's own fence,
// the disks a client creates with their attach, detach, resize and disk snapshots, Set resources,
// the snapshots, the list of the images it was given and their removal, Set network policy, and
// the file calls (read, write, patch, list, search) over an in-memory filesystem each Machine has
// while Running, and exec with its companions (read output, write input, signal, resize terminal)
// running the four programs of exec.go in place of a command. It holds the latest
// DefaultEventRetention events, or as many as WithEventRetention says. A Machine runs no
// entrypoint, so it reports no addresses and every probe as UNKNOWN. Every other call, the
// console, pulls, boot sets and the disk streams, is answered UNIMPLEMENTED, as the generated
// server answers a method it lacks.
package runtimeapifake

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// Version is the API version the fake serves, as runtime info names it.
const Version = "mvmd.runtime.v1alpha2"

// DriverName and DriverVersion name the fake's one Driver in runtime info and on each Machine.
const (
	DriverName    = "runtimeapifake"
	DriverVersion = "1"
	cpuModel      = "runtimeapifake"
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

	mu            sync.Mutex
	images        map[string]*v1alpha2.Image
	machines      map[string]*machine
	disks         map[string]*disk
	snapshots     map[string]*snapshot
	diskSnapshots map[string]*diskSnapshot
	deadline      fence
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
// disk hotplug, and the CPU, memory and disk resize capabilities.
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
			v1alpha2.Capability_CAPABILITY_MEMORY_RESIZE, v1alpha2.Capability_CAPABILITY_DISK_RESIZE,
		},
		now:            time.Now,
		images:         map[string]*v1alpha2.Image{},
		machines:       map[string]*machine{},
		disks:          map[string]*disk{},
		snapshots:      map[string]*snapshot{},
		diskSnapshots:  map[string]*diskSnapshot{},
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
	return &v1alpha2.GetRuntimeInfoResponse{
		ApiVersions:    []string{Version},
		Release:        v1alpha2.Release,
		EventRetention: uint32(s.eventRetention),
		Drivers: []*v1alpha2.DriverInfo{{
			Driver:       &v1alpha2.Driver{Name: DriverName, Version: DriverVersion},
			Capabilities: slices.Clone(s.capabilities),
			CpuModel:     cpuModel,
		}},
		Capacity: &v1alpha2.NodeCapacity{Machines: uint32(len(s.machines))},
		Kernels:  []*v1alpha2.NodeKernel{{Name: KernelName, Digest: KernelDigest, IsDefault: true}},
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
