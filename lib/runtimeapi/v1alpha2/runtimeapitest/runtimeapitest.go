// Package runtimeapitest is the conformance test of the runtime API, v1alpha2. It drives an
// implementation over gRPC alone, through the generated client, reaches into none, and fails it
// where it departs from docs/architecture/runtime-api.md. lib/runtimeapi/conformance.md maps each
// numbered requirement of that document to the scenario that checks it, and names what none does.
//
// Run runs every scenario; each is also exported, so an implementation that serves the API in
// parts runs the scenarios of the parts it has. Each scenario names its Machines, disks and
// snapshots uniquely and deletes them after, so the scenarios other than Deadline run again
// against the same node.
package runtimeapitest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// Config is what the scenarios need of the implementation under test. A scenario fails, and is
// never skipped, when a field it needs is not set.
type Config struct {
	// Conn reaches the implementation. The scenarios send requests lib/runtimeapi's client
	// would refuse before sending, so Conn must not check requests on the client's side.
	Conn grpc.ClientConnInterface
	// ImageDigest is the digest of an image the node holds whose entrypoint runs until the
	// Machine is stopped, such as one running "sleep infinity", booted with a Guest Agent that
	// serves the file calls, which Files sends under /tmp. The image holds the directory /tmp,
	// which ExecDefaults and CreateFields start a Machine in as its working directory.
	ImageDigest string
	// Resources are what each Machine the scenarios create is given; zero is 1 vCPU and 256 MiB.
	Resources *v1alpha2.Resources
	// RootDiskBytes is each Machine's root disk size; zero is 256 MiB.
	RootDiskBytes uint64
	// ExecPrefix is what comes before a program's name in each command Exec and ExecDefaults
	// run, nothing when the programs are found by name. They run eleven: "echo WORDS..." prints
	// the words joined by spaces and a newline on stdout and exits 0, "exit N" exits with code N,
	// "copy" writes what it reads on stdin to stdout and exits 0 at the end of its input, "wait"
	// runs until a signal ends it, "getenv NAME" prints the value of the environment variable
	// and a newline and exits 0, or exits 1 printing nothing where it is not set, "cwd" prints
	// the working directory and a newline and exits 0, and "id" prints "uid=U gid=G" and a
	// newline, its real user and group IDs, and exits 0. Four change a file in its place and exit 0:
	// "put FILE WORDS..." writes the words, joined by spaces, over its first bytes, "append FILE
	// WORDS..." adds them and a newline at its end, "cut FILE N" leaves its first N bytes, and "mode
	// FILE MODE" gives it the mode, in octal. Each ends by the default action of SIGTERM and
	// SIGKILL.
	ExecPrefix []string
	// ImageEnv is environment variables the config of ImageDigest sets, by name, at least one,
	// which ExecDefaults checks an exec has under the Machine's and the request's.
	ImageEnv map[string]string
	// PullImage is an image the node can pull from its registry and does not hold, which
	// PullImage pulls and removes.
	PullImage *v1alpha2.ImageRef
	// PullDockerImage is an image the node can pull from its registry and does not hold, whose
	// manifest, config and layers carry the Docker image manifest v2 schema 2 media types, which
	// PullDockerImage pulls and removes.
	PullDockerImage *v1alpha2.ImageRef
	// PullSchema1Image is a reference the node's registry answers with a Docker image manifest
	// schema 1, whose pull PullDockerImage checks fails.
	PullSchema1Image *v1alpha2.ImageRef
	// HostDirectory is a directory of the node's host below the root its host_directory section
	// names, owned by a user other than root, with no link in its path and that no Machine holds,
	// which HostDirectory gives a Machine. A node that reports no CAPABILITY_HOST_DIRECTORY needs
	// none: HostDirectory then checks that a Create naming one is refused.
	HostDirectory string
	// BootSet is the files of a boot set the node does not offer, which BootSets adds, boots an
	// OS-form Machine from and removes: a kernel and an initrd whose init runs until the Machine
	// is stopped.
	BootSet *BootSetFiles
	// ConsoleEchoes states that the console of a Running Machine of ImageDigest writes back what
	// a session sends it, as a terminal's echo does; Console then checks the bytes each way and
	// that a session is not given what was written before it opened. Without it Console checks
	// only the sessions, their refusals and their ends.
	ConsoleEchoes bool
	// Layers are two layers the node's layer directory holds, as the Machine reports each: its
	// digest, size and filesystem UUID. Layers attaches both to a Machine and applies a plugin
	// of them whose usr/ and etc/ the guest can merge. A node with no layer directory needs none:
	// Layers then checks that an attach is refused.
	Layers []*v1alpha2.Layer
	// CorruptLayer is the digest of a file the node's layer directory holds whose content does
	// not hash to it, which Layers checks an attach refuses. A node with Layers needs one.
	CorruptLayer string

	// Pods is set by a node that serves the Pod form of Create Machine and the container calls
	// (release 10). PodForm and Containers run only then, and are skipped on a node that does not
	// serve them yet.
	Pods bool
	// ClaimDirectory is an empty directory of the node's host that stands for the filesystem of a
	// claim, which Claims gives Machines and leaves the node's disk in. Without it Claims is
	// skipped.
	ClaimDirectory string
	// Timeout bounds each call and each wait for an event; zero is 5 minutes, room for a boot of
	// a real guest.
	Timeout time.Duration
}

// BootSetFiles are a boot set's kernel and initrd.
type BootSetFiles struct {
	Kernel, Initrd []byte
}

// Run runs every scenario against the node cfg.Conn reaches. It needs a node whose deadline has
// never been armed, as one started on an empty state directory, since Deadline checks what an
// unarmed node refuses; it leaves the deadline armed for six hours.
func Run(t *testing.T, cfg Config) {
	t.Run("Version", func(t *testing.T) { Version(t, cfg) })
	t.Run("Info", func(t *testing.T) { Info(t, cfg) })
	t.Run("Deadline", func(t *testing.T) { Deadline(t, cfg) })
	t.Run("MachineIdentifier", func(t *testing.T) { MachineIdentifier(t, cfg) })
	t.Run("CreateRepeat", func(t *testing.T) { CreateRepeat(t, cfg) })
	t.Run("Cgroup", func(t *testing.T) { Cgroup(t, cfg) })
	t.Run("Lifecycle", func(t *testing.T) { Lifecycle(t, cfg) })
	t.Run("Events", func(t *testing.T) { Events(t, cfg) })
	t.Run("EventRetention", func(t *testing.T) { EventRetention(t, cfg) })
	t.Run("NetworkPolicy", func(t *testing.T) { NetworkPolicy(t, cfg) })
	t.Run("DeadlineLength", func(t *testing.T) { DeadlineLength(t, cfg) })
	t.Run("Disks", func(t *testing.T) { Disks(t, cfg) })
	t.Run("Snapshots", func(t *testing.T) { Snapshots(t, cfg) })
	t.Run("RestoreCgroup", func(t *testing.T) { RestoreCgroup(t, cfg) })
	t.Run("RestoredCommands", func(t *testing.T) { RestoredCommands(t, cfg) })
	t.Run("RestoreHostname", func(t *testing.T) { RestoreHostname(t, cfg) })
	t.Run("Images", func(t *testing.T) { Images(t, cfg) })
	t.Run("RemoveImage", func(t *testing.T) { RemoveImage(t, cfg) })
	t.Run("DiskSnapshots", func(t *testing.T) { DiskSnapshots(t, cfg) })
	t.Run("DiskResize", func(t *testing.T) { DiskResize(t, cfg) })
	t.Run("Resources", func(t *testing.T) { Resources(t, cfg) })
	t.Run("MachineFence", func(t *testing.T) { MachineFence(t, cfg) })
	t.Run("Files", func(t *testing.T) { Files(t, cfg) })
	t.Run("WholeRead", func(t *testing.T) { WholeRead(t, cfg) })
	t.Run("RemoveFile", func(t *testing.T) { RemoveFile(t, cfg) })
	t.Run("Exec", func(t *testing.T) { Exec(t, cfg) })
	t.Run("ExecDefaults", func(t *testing.T) { ExecDefaults(t, cfg) })
	t.Run("RuntimeFigures", func(t *testing.T) { RuntimeFigures(t, cfg) })
	t.Run("CreateFields", func(t *testing.T) { CreateFields(t, cfg) })
	t.Run("Probes", func(t *testing.T) { Probes(t, cfg) })
	t.Run("DiskStreams", func(t *testing.T) { DiskStreams(t, cfg) })
	t.Run("Console", func(t *testing.T) { Console(t, cfg) })
	t.Run("GuestPort", func(t *testing.T) { GuestPort(t, cfg) })
	t.Run("SharedMemory", func(t *testing.T) { SharedMemory(t, cfg) })
	t.Run("PullImage", func(t *testing.T) { PullImage(t, cfg) })
	t.Run("PullDockerImage", func(t *testing.T) { PullDockerImage(t, cfg) })
	t.Run("RunningDisks", func(t *testing.T) { RunningDisks(t, cfg) })
	t.Run("SnapshotDisks", func(t *testing.T) { SnapshotDisks(t, cfg) })
	t.Run("RestorePolicy", func(t *testing.T) { RestorePolicy(t, cfg) })
	t.Run("HostDirectory", func(t *testing.T) { HostDirectory(t, cfg) })
	t.Run("BootSets", func(t *testing.T) { BootSets(t, cfg) })
	t.Run("Layers", func(t *testing.T) { Layers(t, cfg) })
	t.Run("Hardware", func(t *testing.T) { Hardware(t, cfg) })
	t.Run("PodForm", func(t *testing.T) { PodForm(t, cfg) })
	t.Run("Containers", func(t *testing.T) { Containers(t, cfg) })
	t.Run("Claims", func(t *testing.T) { Claims(t, cfg) })
}

// armedFor is the length the scenarios renew the deadline to: longer than any run of them.
const armedFor = 6 * time.Hour

// grace is the grace period of every Stop the scenarios send.
const grace = 10 * time.Second

// run is one scenario's view of the implementation.
type run struct {
	t   *testing.T
	cfg Config
	c   v1alpha2.RuntimeServiceClient
}

func begin(t *testing.T, cfg Config) *run {
	t.Helper()
	require.NotNil(t, cfg.Conn, "Config.Conn is required")
	require.NotEmpty(t, cfg.ImageDigest, "Config.ImageDigest is required")
	return &run{t: t, cfg: cfg, c: v1alpha2.NewRuntimeServiceClient(cfg.Conn)}
}

// ctx is a context bounded by the configured timeout.
func (r *run) ctx() context.Context {
	timeout := r.cfg.Timeout
	if timeout == 0 {
		timeout = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	r.t.Cleanup(cancel)
	return ctx
}

// name is base followed by a suffix no other run of the scenarios takes.
func (r *run) name(base string) string {
	b := make([]byte, 4)
	_, err := rand.Read(b)
	require.NoError(r.t, err)
	return base + "-" + hex.EncodeToString(b)
}

// kind requires err to end a call in the outcome kind want.
func (r *run) kind(err error, want v1alpha2.OutcomeKind, call string) {
	r.t.Helper()
	require.Equal(r.t, want.String(), v1alpha2.KindOf(err).String(), "%s: %v", call, err)
}

func (r *run) request(id string) *v1alpha2.CreateMachineRequest {
	res := r.cfg.Resources
	if res == nil {
		res = &v1alpha2.Resources{CpuCount: 1, MemoryBytes: 256 << 20}
	}
	root := r.cfg.RootDiskBytes
	if root == 0 {
		root = 256 << 20
	}
	return &v1alpha2.CreateMachineRequest{
		MachineId: id, RequestId: "req-" + id, ImageDigest: r.cfg.ImageDigest,
		Resources: res, RootDiskBytes: root,
	}
}

// create creates a Machine of the configured image and deletes it when the scenario ends.
func (r *run) create(id string) *v1alpha2.Machine {
	r.t.Helper()
	resp, err := r.c.CreateMachine(r.ctx(), r.request(id))
	require.NoError(r.t, err, "create %s", id)
	r.t.Cleanup(func() { r.remove(id) })
	return resp.GetMachine()
}

// remove stops and deletes a Machine, whatever state it is in or whether it exists.
func (r *run) remove(id string) {
	ctx := r.ctx()
	_, _ = r.c.StopMachine(ctx, &v1alpha2.StopMachineRequest{MachineId: id, GracePeriod: durationpb.New(grace)})
	_, err := r.c.DeleteMachine(ctx, &v1alpha2.DeleteMachineRequest{MachineId: id})
	if err != nil {
		r.t.Errorf("clean up: delete Machine %s: %v", id, err)
	}
}

func (r *run) inspect(id string) *v1alpha2.Machine {
	r.t.Helper()
	resp, err := r.c.InspectMachine(r.ctx(), &v1alpha2.InspectMachineRequest{MachineId: id})
	require.NoError(r.t, err, "inspect %s", id)
	return resp.GetMachine()
}

func (r *run) state(id string, want v1alpha2.MachineState, after string) {
	r.t.Helper()
	require.Equal(r.t, want.String(), r.inspect(id).GetState().String(), "the state of %s after %s", id, after)
}

func (r *run) start(id string) *v1alpha2.Machine {
	r.t.Helper()
	resp, err := r.c.StartMachine(r.ctx(), &v1alpha2.StartMachineRequest{MachineId: id})
	require.NoError(r.t, err, "start %s", id)
	return resp.GetMachine()
}

func (r *run) stop(id string) *v1alpha2.Machine {
	r.t.Helper()
	resp, err := r.c.StopMachine(r.ctx(), &v1alpha2.StopMachineRequest{MachineId: id, GracePeriod: durationpb.New(grace)})
	require.NoError(r.t, err, "stop %s", id)
	return resp.GetMachine()
}

func (r *run) info() *v1alpha2.GetRuntimeInfoResponse {
	r.t.Helper()
	resp, err := r.c.GetRuntimeInfo(r.ctx(), &v1alpha2.GetRuntimeInfoRequest{})
	require.NoError(r.t, err, "runtime info")
	return resp
}

// capable reports whether the node's Driver has the capability.
func (r *run) capable(c v1alpha2.Capability) bool {
	r.t.Helper()
	drivers := r.info().GetDrivers()
	require.Len(r.t, drivers, 1, "runtime info names the one Driver in service")
	return slices.Contains(drivers[0].GetCapabilities(), c)
}

// arm makes sure the node's deadline is armed, renewing it above the last renewal number when
// it is not, so a scenario run alone can start a Machine.
func (r *run) arm() {
	r.t.Helper()
	got, err := r.c.InspectDeadline(r.ctx(), &v1alpha2.InspectDeadlineRequest{})
	require.NoError(r.t, err, "inspect the deadline")
	if got.GetStatus().GetPhase() == v1alpha2.DeadlinePhase_DEADLINE_PHASE_ARMED {
		return
	}
	_, err = r.c.RenewDeadline(r.ctx(), &v1alpha2.RenewDeadlineRequest{
		Length: durationpb.New(armedFor), RenewalNumber: got.GetStatus().GetLastRenewalNumber() + 1,
	})
	require.NoError(r.t, err, "arm the deadline")
}
