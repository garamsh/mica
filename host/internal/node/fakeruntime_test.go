package node

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"net"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// fakeRuntime is an in-memory runtime API: machines change state as asked,
// an exec of "echo" writes its arguments and exits 0, an exec on a terminal
// echoes its input and exits 0 at the end-of-file character, and any other
// exec runs until it is signalled. Files are held by path, one filesystem
// for every machine.
type fakeRuntime struct {
	v1alpha2.UnimplementedRuntimeServiceServer

	mu sync.Mutex
	// silent holds the calls that answer nothing, each by its method and its
	// machine or, for DeleteSnapshot, its snapshot; asked counts the calls of each since it was last silenced.
	silent   map[string]chan struct{}
	asked    map[string]int
	pulled   []*v1alpha2.ImageRef
	created  map[string]*v1alpha2.CreateMachineRequest
	machines map[string]v1alpha2.MachineState
	inspect  map[string]*v1alpha2.Machine
	// inspectErr fails InspectMachine while it is set.
	inspectErr error
	// inspectHold, when set, keeps InspectMachine from answering until it is closed.
	inspectHold chan struct{}
	// inspected counts the calls of InspectMachine.
	inspected int
	// inspectFails fails InspectMachine of the machines it names.
	inspectFails map[string]error
	execs        map[string]*fakeExec
	// onExecRead, when set, runs at each read of an exec's output, and its
	// error is what the read answers. chunkBytes, when set, is the most bytes
	// of output one chunk carries.
	onExecRead func(machineID string) error
	chunkBytes int
	// entrypoints is each machine's entrypoint, as an exec its runtime ID
	// "entrypoint" reads, and ends the entrypoint end Inspect reports.
	entrypoints map[string]*fakeExec
	ends        map[string]*v1alpha2.ExecRecord
	// ctrs are each machine's containers, in the order they were created;
	// the machine's entrypoint is its first container started.
	ctrs map[string][]*fakeCtr
	// snapCtrs are the containers each snapshot held, which a restore of it
	// runs again.
	snapCtrs map[string][]*fakeCtr
	// vmms is the version of the VMM each machine runs in, where a test sets
	// it, beside the Driver's, fakeVMM.
	vmms map[string]string
	// restoredVMMs are the other VMM versions the node restores.
	restoredVMMs []string
	release      uint32
	files        map[string][]byte
	patches      []*v1alpha2.PatchFileRequest
	// patchErr, when set, is what a patch of an existing file answers, after
	// onPatch runs.
	patchErr error
	onPatch  func()
	removes  []string
	resizes  []*v1alpha2.TerminalSize
	calls    []string
	// snapshots holds each snapshot's machine by id; restores the requests
	// that restored a machine, by its id.
	snapshots map[string]string
	restores  map[string]*v1alpha2.RestoreMachineRequest
	policies  map[string]*v1alpha2.NetworkPolicy
	// annotations are each machine's and each snapshot's annotations, by
	// "machine/" or "snapshot/" and its id: a snapshot keeps its machine's,
	// and a restore takes its snapshot's.
	annotations map[string]map[string]string
	// snapshotErr, when set, answers every SnapshotMachine; onSnapshot,
	// when set, is called with each SnapshotMachine's snapshot id first.
	snapshotErr error
	onSnapshot  func(id string)
	// snapshotting is the id of a snapshot a SnapshotMachine is still
	// writing, as micad's of a caller that stopped waiting is: unlisted, and
	// its DeleteSnapshot refused.
	snapshotting string
	// onPull, onStart and onRestore, when set, are called first by each
	// PullImage with its repository and each StartMachine and RestoreMachine
	// with its machine, outside mu, so a test holds the call where it wants.
	onPull func(repository string)
	// holdPull, when set, holds each PullImage until it is closed or the call
	// ends; imagePull is what GetImagePull reports meanwhile.
	holdPull  chan struct{}
	imagePull *v1alpha2.ImagePull
	// pullCreds are the registry credentials of each PullImage, in order.
	pullCreds []map[string]*v1alpha2.RegistryCredential
	onStart   func(id string)
	onRestore func(id string)
	// onPause, when set, is called first by PauseMachine and may refuse it.
	onPause func(id string) error
	// onDetach, when set, is called first by DetachSharedMemory and may refuse it.
	onDetach func(ctx context.Context) error
	// onDelete, onExec and onSignal, when set, are called first by each
	// DeleteMachine, Exec and SignalExec with its machine, outside mu;
	// onDeleteSnapshot by each DeleteSnapshot with its snapshot.
	onDelete func(id string)
	onExec   func(id string)
	onSignal func(id string)
	// ignoresTerm names the containers whose processes run on after any
	// signal but SIGKILL.
	ignoresTerm map[string]bool
	// outlives, when set, has a command run on after its signal.
	outlives         bool
	onDeleteSnapshot func(id string)
	// onRemove, when set, is called first by each RemoveFile with its path,
	// outside mu; removeUnsupported answers each RemoveFile unsupported.
	onRemove          func(path string)
	removeUnsupported bool
	// infoCalls counts GetRuntimeInfo's calls.
	infoCalls int
	// onRead, when set, is called first by each ReadExecOutput with its
	// machine, outside mu.
	onRead func(machineID string)
	// onReadFile, when set, is called first by each ReadFile with its path,
	// outside mu.
	onReadFile func(path string)
	// readEnd, when set, ends each ReadFile after readBytes of the file.
	readEnd   error
	readBytes int
	// takeInput, when set, answers how much of the bytes a WriteExecInput
	// brings the command takes, or the call's failure, under mu.
	takeInput func(data []byte) (int, error)
	// outputGone, by machine, is the earliest offset of its entrypoint's
	// output micad still holds: a read from before it is answered gone.
	outputGone map[string]uint64
	// layerDir is the node's layer directory, where AttachLayer finds the
	// file of a digest; layers are each machine's attached layers and the
	// file each was found at, hardware what its last start that named one
	// gave it, merged the plugins its guest merged last, applies how many
	// times ApplyPlugins merged a list, and noPlugins the machines whose
	// Guest Agent lacks plugins/v1. A plugin whose base names the OS
	// "refuse" is refused by the guest.
	layerDir string
	layers   map[string][]fakeLayer
	// snapLayers and snapMerged are what each snapshot recorded of its
	// machine's layers and merged plugins; a restore takes them back.
	snapLayers map[string][]fakeLayer
	snapMerged map[string][]*v1alpha2.Plugin
	hardware   map[string]*v1alpha2.Hardware
	merged     map[string][]*v1alpha2.Plugin
	applies    map[string]int
	// mergedIn is merged by machine and container, as "pod-1/ctr-1", by the
	// plugins' names; cutApplies has each ApplyPlugins of a list with one of
	// them merge it and answer a failure.
	mergedIn   map[string][]string
	cutApplies map[string]bool
	noPlugins  map[string]bool
	// noNested, when set, makes the Driver refuse nested virtualization.
	noNested bool
	// restoreErr, when set, is what every RestoreMachine answers.
	restoreErr error
	// graces is the grace period of each machine's last stop, and claimed the
	// machines with a claim volume, whose snapshot needs them paused.
	graces  map[string]time.Duration
	claimed map[string]bool
	// prefixes are the Machine prefixes runtime info reports.
	prefixes []string
	// drivers are the drivers of the guests' devices, for the calls that reach
	// them.
	drivers *fakeDrivers
}

// fakeMemory is every fake machine's memory.
const fakeMemory = 512 << 20

// fakeCtr is a container of a fake Pod-form machine: its create, and the
// entrypoint exec once it is started.
type fakeCtr struct {
	req   *v1alpha2.CreateContainerRequest
	exec  *fakeExec
	state v1alpha2.ContainerState
}

type fakeExec struct {
	req    *v1alpha2.ExecRequest
	output []byte
	input  []byte
	// inputClosed is whether the input was closed.
	inputClosed bool
	record      *v1alpha2.ExecRecord
	done        chan struct{}
}

func newFakeRuntime() *fakeRuntime {
	return &fakeRuntime{
		silent: map[string]chan struct{}{}, asked: map[string]int{}, mergedIn: map[string][]string{}, cutApplies: map[string]bool{},
		created: map[string]*v1alpha2.CreateMachineRequest{}, machines: map[string]v1alpha2.MachineState{},
		inspect: map[string]*v1alpha2.Machine{}, execs: map[string]*fakeExec{}, files: map[string][]byte{},
		entrypoints: map[string]*fakeExec{}, ctrs: map[string][]*fakeCtr{}, snapCtrs: map[string][]*fakeCtr{}, ends: map[string]*v1alpha2.ExecRecord{}, release: v1alpha2.Release,
		snapshots: map[string]string{}, restores: map[string]*v1alpha2.RestoreMachineRequest{}, policies: map[string]*v1alpha2.NetworkPolicy{},
		annotations: map[string]map[string]string{},
		layers:      map[string][]fakeLayer{}, hardware: map[string]*v1alpha2.Hardware{}, merged: map[string][]*v1alpha2.Plugin{},
		applies: map[string]int{}, noPlugins: map[string]bool{},
		graces: map[string]time.Duration{}, claimed: map[string]bool{},
		snapLayers: map[string][]fakeLayer{}, snapMerged: map[string][]*v1alpha2.Plugin{},
	}
}

// fakeLayer is a layer a machine attached and the file it was found at.
type fakeLayer struct {
	digest, path string
}

// serve serves f in-process and answers a client of it.
func (f *fakeRuntime) serve(t *testing.T) v1alpha2.RuntimeServiceClient {
	t.Helper()
	return serveRuntime(t, f, grpc.UnaryInterceptor(f.answers))
}

// answers has a call wait while silence holds it.
func (f *fakeRuntime) answers(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	of := ""
	switch r := req.(type) {
	case interface{ GetMachineId() string }:
		of = r.GetMachineId()
	case *v1alpha2.DeleteSnapshotRequest:
		of = r.GetSnapshotId()
	}
	if of != "" {
		call := path.Base(info.FullMethod) + " " + of
		f.mu.Lock()
		f.asked[call]++
		silent := f.silent[call]
		f.mu.Unlock()
		if silent != nil {
			select {
			case <-silent:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	return handler(ctx, req)
}

// silence has a call, such as "AttachLayer pod-1", answer nothing until its
// context ends or speak is called.
func (f *fakeRuntime) silence(call string) (speak func()) {
	silent := make(chan struct{})
	f.set(func() { f.silent[call], f.asked[call] = silent, 0 })
	return func() {
		f.set(func() { delete(f.silent, call) })
		close(silent)
	}
}

// askedOf answers how often a call was made.
func (f *fakeRuntime) askedOf(call string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.asked[call]
}

func serveRuntime(t *testing.T, server v1alpha2.RuntimeServiceServer, opts ...grpc.ServerOption) v1alpha2.RuntimeServiceClient {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer(opts...)
	v1alpha2.RegisterRuntimeServiceServer(srv, server)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///fake", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }))
	if err != nil {
		t.Fatalf("dial fake runtime: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return v1alpha2.NewRuntimeServiceClient(conn)
}

// set has change write what f answers, under f's lock: a call f serves may be reading it.
func (f *fakeRuntime) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

// current reads a field of f under f's lock, for what a call reads before it takes the lock.
func current[T any](f *fakeRuntime, field *T) T {
	f.mu.Lock()
	defer f.mu.Unlock()
	return *field
}

func (f *fakeRuntime) record(call string) {
	f.calls = append(f.calls, call)
}

func (f *fakeRuntime) state(id string) v1alpha2.MachineState {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.machines[id]
}

func (f *fakeRuntime) setState(id string, s v1alpha2.MachineState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.machines[id] = s
	if s != v1alpha2.MachineState_MACHINE_STATE_RUNNING && s != v1alpha2.MachineState_MACHINE_STATE_PAUSED {
		f.endContainers(id)
	}
}

// The reasons micad gives the end of a container whose Machine ended, by which it starts one again.
const (
	endedUnder     = "the Machine ended under the container"
	endedUnstarted = "the Machine ended before the container started"
)

// endContainers ends the containers of a machine that went down, as micad does:
// a running one exits 255, and a created one did not start.
func (f *fakeRuntime) endContainers(id string) {
	for _, c := range f.ctrs[id] {
		switch {
		case c.exec == nil:
			c.exec = &fakeExec{req: &v1alpha2.ExecRequest{MachineId: id, ExecId: entrypointExec, Container: c.req.GetName()}, done: make(chan struct{})}
			c.exec.finish(&v1alpha2.ExecRecord{ExecId: entrypointExec, Status: v1alpha2.ExecStatus_EXEC_STATUS_NOT_STARTED, Reason: endedUnstarted})
		case c.exec.record == nil:
			c.exec.finish(&v1alpha2.ExecRecord{ExecId: entrypointExec, Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED, ExitCode: exitVMFaulted, Reason: endedUnder})
		}
	}
}

// container answers a machine's container by name. The caller holds f.mu.
func (f *fakeRuntime) container(machine, name string) *fakeCtr {
	for _, c := range f.ctrs[machine] {
		if c.req.GetName() == name {
			return c
		}
	}
	return nil
}

func (f *fakeRuntime) CreateContainer(_ context.Context, req *v1alpha2.CreateContainerRequest) (*v1alpha2.CreateContainerResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("CreateContainer " + req.GetMachineId() + " " + req.GetName())
	if _, ok := f.machines[req.GetMachineId()]; !ok {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "machine "+req.GetMachineId())
	}
	if err := f.running(req.GetMachineId()); err != nil {
		return nil, err
	}
	if f.container(req.GetMachineId(), req.GetName()) != nil {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "container exists")
	}
	f.ctrs[req.GetMachineId()] = append(f.ctrs[req.GetMachineId()], &fakeCtr{req: req, state: v1alpha2.ContainerState_CONTAINER_STATE_CREATED})
	return &v1alpha2.CreateContainerResponse{}, nil
}

func (f *fakeRuntime) StartContainer(_ context.Context, req *v1alpha2.StartContainerRequest) (*v1alpha2.StartContainerResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("StartContainer " + req.GetMachineId() + " " + req.GetName())
	c := f.container(req.GetMachineId(), req.GetName())
	if c == nil {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "container "+req.GetName())
	}
	if err := f.running(req.GetMachineId()); err != nil {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "container not startable")
	}
	// A container the Machine's end cut short starts again on its kept layer (RA-195).
	if c.exec != nil && (c.exec.record.GetReason() == endedUnder || c.exec.record.GetReason() == endedUnstarted) {
		c.exec = nil
	}
	if c.exec != nil {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "container not startable")
	}
	c.exec = &fakeExec{req: &v1alpha2.ExecRequest{MachineId: req.GetMachineId(), ExecId: entrypointExec, Container: req.GetName()}, done: make(chan struct{})}
	if f.entrypoints[req.GetMachineId()] == nil || f.entrypoints[req.GetMachineId()].record != nil {
		f.entrypoints[req.GetMachineId()] = c.exec
	}
	return &v1alpha2.StartContainerResponse{}, nil
}

func (f *fakeRuntime) StopContainer(_ context.Context, req *v1alpha2.StopContainerRequest) (*v1alpha2.StopContainerResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("StopContainer " + req.GetMachineId() + " " + req.GetName())
	c := f.container(req.GetMachineId(), req.GetName())
	if c == nil {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "container "+req.GetName())
	}
	if c.exec != nil && c.exec.record == nil {
		c.exec.finish(&v1alpha2.ExecRecord{ExecId: entrypointExec, Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED, TermSignal: req.GetSignal()})
	}
	return &v1alpha2.StopContainerResponse{}, nil
}

func (f *fakeRuntime) DeleteContainer(_ context.Context, req *v1alpha2.DeleteContainerRequest) (*v1alpha2.DeleteContainerResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("DeleteContainer " + req.GetMachineId() + " " + req.GetName())
	c := f.container(req.GetMachineId(), req.GetName())
	if c == nil {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "container "+req.GetName())
	}
	if c.exec != nil && c.exec.record == nil {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "container running")
	}
	f.ctrs[req.GetMachineId()] = slices.DeleteFunc(f.ctrs[req.GetMachineId()], func(o *fakeCtr) bool { return o == c })
	return &v1alpha2.DeleteContainerResponse{}, nil
}

func (f *fakeRuntime) callsMade() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeRuntime) PullImage(ctx context.Context, req *v1alpha2.PullImageRequest) (*v1alpha2.PullImageResponse, error) {
	if hook := current(f, &f.onPull); hook != nil {
		hook(req.GetImage().GetRepository())
	}
	if hold := current(f, &f.holdPull); hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("PullImage " + req.GetImage().GetRepository() + "@" + req.GetImage().GetDigest())
	f.pulled = append(f.pulled, req.GetImage())
	f.pullCreds = append(f.pullCreds, req.GetRegistryCredentials())
	return &v1alpha2.PullImageResponse{}, nil
}

func (f *fakeRuntime) GetImagePull(context.Context, *v1alpha2.GetImagePullRequest) (*v1alpha2.GetImagePullResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &v1alpha2.GetImagePullResponse{Pull: f.imagePull}, nil
}

func (f *fakeRuntime) CreateMachine(_ context.Context, req *v1alpha2.CreateMachineRequest) (*v1alpha2.CreateMachineResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("CreateMachine " + req.GetMachineId())
	if _, ok := f.machines[req.GetMachineId()]; ok {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "machine exists")
	}
	// micad refuses these (daemon/internal/machine/lifecycle.go validateCreate).
	switch {
	case req.GetResources().GetCpuCount() == 0 || req.GetResources().GetMemoryBytes() == 0:
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "the Machine needs at least one vCPU and some memory")
	case req.GetRootDiskBytes() == 0:
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "the root disk size is zero")
	}
	f.created[req.GetMachineId()] = req
	f.claimed[req.GetMachineId()] = slices.ContainsFunc(req.GetPod().GetVolumes(), func(v *v1alpha2.Volume) bool {
		return v.GetMedium() == v1alpha2.VolumeMedium_VOLUME_MEDIUM_CLAIM
	})
	f.annotations["machine/"+req.GetMachineId()] = req.GetAnnotations()
	f.machines[req.GetMachineId()] = v1alpha2.MachineState_MACHINE_STATE_CREATED
	return &v1alpha2.CreateMachineResponse{Machine: &v1alpha2.Machine{Id: req.GetMachineId(), State: v1alpha2.MachineState_MACHINE_STATE_CREATED}}, nil
}

// transition moves a held machine to state, recording the call.
func (f *fakeRuntime) transition(call, id string, state v1alpha2.MachineState) (*v1alpha2.Machine, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record(call + " " + id)
	if _, ok := f.machines[id]; !ok {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "machine "+id)
	}
	f.machines[id] = state
	if state == v1alpha2.MachineState_MACHINE_STATE_STOPPED {
		f.endContainers(id)
		for _, e := range f.execs {
			if e.req.GetMachineId() == id && e.record == nil {
				e.finish(&v1alpha2.ExecRecord{ExecId: e.req.GetExecId(), Status: v1alpha2.ExecStatus_EXEC_STATUS_CUT_SHORT})
			}
		}
	}
	return &v1alpha2.Machine{Id: id, State: state}, nil
}

func (f *fakeRuntime) StartMachine(_ context.Context, req *v1alpha2.StartMachineRequest) (*v1alpha2.StartMachineResponse, error) {
	if hook := current(f, &f.onStart); hook != nil {
		hook(req.GetMachineId())
	}
	f.mu.Lock()
	if h := req.GetHardware(); h != nil {
		if h.GetNestedVirtualization() && f.noNested {
			f.mu.Unlock()
			return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_UNSUPPORTED, "the Driver cannot give nested virtualization")
		}
		f.hardware[req.GetMachineId()] = h
	}
	// A boot merges nothing.
	delete(f.merged, req.GetMachineId())
	f.mu.Unlock()
	m, err := f.transition("StartMachine", req.GetMachineId(), v1alpha2.MachineState_MACHINE_STATE_RUNNING)
	return &v1alpha2.StartMachineResponse{Machine: m}, err
}

func (f *fakeRuntime) StopMachine(_ context.Context, req *v1alpha2.StopMachineRequest) (*v1alpha2.StopMachineResponse, error) {
	f.mu.Lock()
	f.graces[req.GetMachineId()] = req.GetGracePeriod().AsDuration()
	f.mu.Unlock()
	m, err := f.transition("StopMachine", req.GetMachineId(), v1alpha2.MachineState_MACHINE_STATE_STOPPED)
	return &v1alpha2.StopMachineResponse{Machine: m}, err
}

func (f *fakeRuntime) PauseMachine(_ context.Context, req *v1alpha2.PauseMachineRequest) (*v1alpha2.PauseMachineResponse, error) {
	if hook := current(f, &f.onPause); hook != nil {
		if err := hook(req.GetMachineId()); err != nil {
			return nil, err
		}
	}
	m, err := f.transition("PauseMachine", req.GetMachineId(), v1alpha2.MachineState_MACHINE_STATE_PAUSED)
	return &v1alpha2.PauseMachineResponse{Machine: m}, err
}

func (f *fakeRuntime) ResumeMachine(_ context.Context, req *v1alpha2.ResumeMachineRequest) (*v1alpha2.ResumeMachineResponse, error) {
	m, err := f.transition("ResumeMachine", req.GetMachineId(), v1alpha2.MachineState_MACHINE_STATE_RUNNING)
	return &v1alpha2.ResumeMachineResponse{Machine: m}, err
}

// fakeVMM is the version of the fake's Driver.
const fakeVMM = "2"

// runIn has a machine run in a VMM of version, as one an upgrade left running.
func (f *fakeRuntime) runIn(id, version string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.vmms == nil {
		f.vmms = map[string]string{}
	}
	f.vmms[id] = version
}

func (f *fakeRuntime) InspectMachine(ctx context.Context, req *v1alpha2.InspectMachineRequest) (*v1alpha2.InspectMachineResponse, error) {
	f.mu.Lock()
	hold := f.inspectHold
	f.inspected++
	f.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.inspectErr != nil {
		return nil, f.inspectErr
	}
	if err := f.inspectFails[req.GetMachineId()]; err != nil {
		return nil, err
	}
	s, ok := f.machines[req.GetMachineId()]
	if !ok {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "machine "+req.GetMachineId())
	}
	m := &v1alpha2.Machine{
		Id: req.GetMachineId(), State: s, EntrypointEnd: f.ends[req.GetMachineId()],
		Resources: &v1alpha2.Resources{CpuCount: 1, MemoryBytes: fakeMemory}, NetworkPolicy: f.policies[req.GetMachineId()],
		GuestAgent: &v1alpha2.GuestAgent{Version: "fake", Features: []string{"terminal/v1"}},
		Driver:     &v1alpha2.Driver{Name: "firecracker", Version: fakeVMM, Restores: f.restoredVMMs}, VmmVersion: f.vmms[req.GetMachineId()],
	}
	for _, c := range f.ctrs[req.GetMachineId()] {
		held := &v1alpha2.Container{Name: c.req.GetName(), KubernetesName: c.req.GetKubernetesName(), ImageDigest: c.req.GetImageDigest(), State: v1alpha2.ContainerState_CONTAINER_STATE_CREATED}
		if c.exec != nil {
			held.State = v1alpha2.ContainerState_CONTAINER_STATE_RUNNING
			if c.exec.record != nil {
				held.State, held.Exit = v1alpha2.ContainerState_CONTAINER_STATE_EXITED, c.exec.record
			}
		}
		m.Containers = append(m.Containers, held)
	}
	if !f.noPlugins[req.GetMachineId()] {
		m.GuestAgent.Features = append(m.GuestAgent.Features, "plugins/v1")
	}
	if h := f.hardware[req.GetMachineId()]; h.GetNestedVirtualization() {
		m.Hardware = h
	}
	for _, l := range f.layers[req.GetMachineId()] {
		m.Layers = append(m.Layers, &v1alpha2.Layer{Digest: l.digest})
	}
	// A probe the guest has sent no result for is UNKNOWN, as micad reports it
	// (RA-42).
	var probes []*v1alpha2.Probe
	for _, c := range f.ctrs[req.GetMachineId()] {
		probes = append(probes, c.req.GetProbes()...)
	}
	if f.drivers != nil {
		m.SharedMemoryBytes = f.drivers.memory[req.GetMachineId()]
	}
	for _, p := range probes {
		m.Probes = append(m.Probes, &v1alpha2.ProbeResult{Name: p.GetName(), Status: v1alpha2.ProbeStatus_PROBE_STATUS_UNKNOWN})
	}
	if extra, ok := f.inspect[req.GetMachineId()]; ok {
		if extra.GetGuestAgent() != nil {
			m.GuestAgent = extra.GetGuestAgent()
		}
		m.Addresses = extra.GetAddresses()
		if extra.GetProbes() != nil {
			m.Probes = extra.GetProbes()
		}
	}
	return &v1alpha2.InspectMachineResponse{Machine: m}, nil
}

// setGuest sets what Inspect answers of a machine's Guest Agent and probes.
func (f *fakeRuntime) setGuest(id string, agent *v1alpha2.GuestAgent, probes ...*v1alpha2.ProbeResult) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inspect[id] = &v1alpha2.Machine{GuestAgent: agent, Probes: probes}
}

func (f *fakeRuntime) DeleteMachine(_ context.Context, req *v1alpha2.DeleteMachineRequest) (*v1alpha2.DeleteMachineResponse, error) {
	if hook := current(f, &f.onDelete); hook != nil {
		hook(req.GetMachineId())
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("DeleteMachine " + req.GetMachineId())
	if _, ok := f.machines[req.GetMachineId()]; !ok {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "machine "+req.GetMachineId())
	}
	delete(f.machines, req.GetMachineId())
	delete(f.ctrs, req.GetMachineId())
	return &v1alpha2.DeleteMachineResponse{}, nil
}

// fakeDigest is a snapshot's manifest digest, made of its id.
func fakeDigest(snapshotID string) string {
	sum := sha256.Sum256([]byte(snapshotID))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (f *fakeRuntime) SnapshotMachine(_ context.Context, req *v1alpha2.SnapshotMachineRequest) (*v1alpha2.SnapshotMachineResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("SnapshotMachine " + req.GetMachineId() + " " + req.GetSnapshotId())
	if f.onSnapshot != nil {
		f.onSnapshot(req.GetSnapshotId())
	}
	if f.snapshotErr != nil {
		return nil, f.snapshotErr
	}
	switch f.machines[req.GetMachineId()] {
	case v1alpha2.MachineState_MACHINE_STATE_RUNNING, v1alpha2.MachineState_MACHINE_STATE_PAUSED:
	default:
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "machine not running or paused")
	}
	if f.claimed[req.GetMachineId()] && f.machines[req.GetMachineId()] != v1alpha2.MachineState_MACHINE_STATE_PAUSED {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "machine with a claim not paused")
	}
	if len(f.layers[req.GetMachineId()]) > 0 && f.release < 9 {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "machine holds layers")
	}
	if _, ok := f.snapshots[req.GetSnapshotId()]; ok {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "snapshot "+req.GetSnapshotId()+" exists")
	}
	f.snapshots[req.GetSnapshotId()] = req.GetMachineId()
	f.annotations["snapshot/"+req.GetSnapshotId()] = f.annotations["machine/"+req.GetMachineId()]
	for _, c := range f.ctrs[req.GetMachineId()] {
		held := &fakeCtr{req: c.req, state: c.state}
		if c.exec != nil && c.exec.record == nil {
			held.exec = &fakeExec{output: c.exec.output}
		}
		f.snapCtrs[req.GetSnapshotId()] = append(f.snapCtrs[req.GetSnapshotId()], held)
	}
	f.snapLayers[req.GetSnapshotId()] = slices.Clone(f.layers[req.GetMachineId()])
	f.snapMerged[req.GetSnapshotId()] = slices.Clone(f.merged[req.GetMachineId()])
	return &v1alpha2.SnapshotMachineResponse{SnapshotId: req.GetSnapshotId(), Digest: fakeDigest(req.GetSnapshotId())}, nil
}

// RestoreMachine makes a running machine of a held snapshot, its entrypoint
// the snapshotted machine's, with the output it had, and answers it with the
// addresses Inspect would.
func (f *fakeRuntime) RestoreMachine(_ context.Context, req *v1alpha2.RestoreMachineRequest) (*v1alpha2.RestoreMachineResponse, error) {
	if hook := current(f, &f.onRestore); hook != nil {
		hook(req.GetMachineId())
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("RestoreMachine " + req.GetMachineId() + " " + req.GetSnapshotId())
	if f.restoreErr != nil {
		return nil, f.restoreErr
	}
	_, ok := f.snapshots[req.GetSnapshotId()]
	if !ok || req.GetSnapshotDigest() != fakeDigest(req.GetSnapshotId()) {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "snapshot "+req.GetSnapshotId())
	}
	if _, ok := f.machines[req.GetMachineId()]; ok {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "machine exists")
	}
	for _, l := range f.snapLayers[req.GetSnapshotId()] {
		if _, err := os.Stat(l.path); err != nil {
			return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "the node's layer directory holds no layer "+l.digest)
		}
	}
	id := req.GetMachineId()
	f.restores[id] = req
	f.claimed[id] = len(req.GetClaims()) > 0
	f.layers[id] = slices.Clone(f.snapLayers[req.GetSnapshotId()])
	f.merged[id] = slices.Clone(f.snapMerged[req.GetSnapshotId()])
	f.annotations["machine/"+id] = f.annotations["snapshot/"+req.GetSnapshotId()]
	f.policies[id] = req.GetNetworkPolicy()
	f.machines[id] = v1alpha2.MachineState_MACHINE_STATE_RUNNING
	delete(f.entrypoints, id)
	f.ctrs[id] = nil
	for _, held := range f.snapCtrs[req.GetSnapshotId()] {
		c := &fakeCtr{req: held.req, state: held.state}
		if held.exec != nil {
			c.exec = &fakeExec{req: &v1alpha2.ExecRequest{MachineId: id, ExecId: entrypointExec, Container: c.req.GetName()}, output: held.exec.output, done: make(chan struct{})}
			if f.entrypoints[id] == nil {
				f.entrypoints[id] = c.exec
			}
		}
		f.ctrs[id] = append(f.ctrs[id], c)
	}
	m := &v1alpha2.Machine{Id: id, State: v1alpha2.MachineState_MACHINE_STATE_RUNNING}
	if extra, ok := f.inspect[id]; ok {
		m.Addresses = extra.GetAddresses()
	}
	return &v1alpha2.RestoreMachineResponse{Machine: m}, nil
}

func (f *fakeRuntime) DeleteSnapshot(_ context.Context, req *v1alpha2.DeleteSnapshotRequest) (*v1alpha2.DeleteSnapshotResponse, error) {
	if hook := current(f, &f.onDeleteSnapshot); hook != nil {
		hook(req.GetSnapshotId())
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("DeleteSnapshot " + req.GetSnapshotId())
	if req.GetSnapshotId() == f.snapshotting {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "snapshot "+req.GetSnapshotId()+" is in use by a snapshot call")
	}
	delete(f.snapshots, req.GetSnapshotId())
	delete(f.snapLayers, req.GetSnapshotId())
	delete(f.snapMerged, req.GetSnapshotId())
	delete(f.snapCtrs, req.GetSnapshotId())
	return &v1alpha2.DeleteSnapshotResponse{}, nil
}

// ListSnapshots lists the snapshots held, each with the image of the
// machine it was taken from.
func (f *fakeRuntime) ListSnapshots(context.Context, *v1alpha2.ListSnapshotsRequest) (*v1alpha2.ListSnapshotsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	resp := &v1alpha2.ListSnapshotsResponse{}
	for _, id := range slices.Sorted(maps.Keys(f.snapshots)) {
		machine := f.snapshots[id]
		resp.Snapshots = append(resp.Snapshots, &v1alpha2.Snapshot{
			Id: id, MachineId: machine, Digest: fakeDigest(id), SizeBytes: fakeMemory,
			ImageDigest: f.snapshotImage(id),
		})
	}
	return resp, nil
}

// fakeRootDisk is every fake machine's root disk size.
const fakeRootDisk = 1 << 30

// ListMachines lists the machines held, each with its annotations and root
// disk.
func (f *fakeRuntime) ListMachines(context.Context, *v1alpha2.ListMachinesRequest) (*v1alpha2.ListMachinesResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	resp := &v1alpha2.ListMachinesResponse{}
	for _, id := range slices.Sorted(maps.Keys(f.machines)) {
		resp.Machines = append(resp.Machines, &v1alpha2.Machine{Id: id, State: f.machines[id], Annotations: f.annotations["machine/"+id], RootDiskBytes: fakeRootDisk})
	}
	return resp, nil
}

// heldSnapshots answers the ids of the snapshots held.
func (f *fakeRuntime) heldSnapshots() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Sorted(maps.Keys(f.snapshots))
}

// exists answers whether a machine id is held.
func (f *fakeRuntime) exists(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.machines[id]
	return ok
}

func (e *fakeExec) finish(r *v1alpha2.ExecRecord) {
	e.record = r
	close(e.done)
}

func (f *fakeRuntime) Exec(_ context.Context, req *v1alpha2.ExecRequest) (*v1alpha2.ExecResponse, error) {
	if hook := current(f, &f.onExec); hook != nil {
		hook(req.GetMachineId())
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("Exec " + req.GetMachineId() + " " + strings.Join(req.GetCommand(), " "))
	if f.machines[req.GetMachineId()] != v1alpha2.MachineState_MACHINE_STATE_RUNNING {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "machine not running")
	}
	e := &fakeExec{req: req, done: make(chan struct{})}
	f.execs[req.GetExecId()] = e
	if req.GetCommand()[0] == "echo" && req.GetTerminal() == nil {
		e.output = []byte(strings.Join(req.GetCommand()[1:], " ") + "\n")
		e.finish(&v1alpha2.ExecRecord{ExecId: req.GetExecId(), Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED})
	}
	return &v1alpha2.ExecResponse{Record: &v1alpha2.ExecRecord{ExecId: req.GetExecId(), Status: v1alpha2.ExecStatus_EXEC_STATUS_STARTED}}, nil
}

func (f *fakeRuntime) ReadExecOutput(req *v1alpha2.ReadExecOutputRequest, stream grpc.ServerStreamingServer[v1alpha2.ReadExecOutputResponse]) error {
	if hook := current(f, &f.onRead); hook != nil {
		hook(req.GetMachineId())
	}
	if hook := current(f, &f.onExecRead); req.GetExecId() != entrypointExec && hook != nil {
		if err := hook(req.GetMachineId()); err != nil {
			return err
		}
	}
	f.mu.Lock()
	e, ok := f.execs[req.GetExecId()]
	earliest, gone := uint64(0), false
	if req.GetExecId() == entrypointExec {
		earliest, gone = f.outputGone[req.GetMachineId()]
		e, ok = f.entrypoints[req.GetMachineId()]
		if c := f.container(req.GetMachineId(), req.GetContainer()); c != nil {
			e, ok = c.exec, c.exec != nil
		}
	} else if ok {
		earliest, gone = f.outputGone[req.GetExecId()]
	}
	f.mu.Unlock()
	if gone && req.GetAfterOffset() < earliest {
		return v1alpha2.NewOutputGone("the output before it was dropped", earliest)
	}
	if !ok {
		return v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "exec "+req.GetExecId())
	}
	select {
	case <-e.done:
	case <-stream.Context().Done():
		return stream.Context().Err()
	}
	size := uint64(cmp.Or(current(f, &f.chunkBytes), len(e.output)))
	for after := req.GetAfterOffset(); after < uint64(len(e.output)); after += size {
		chunk := &v1alpha2.OutputChunk{Stream: v1alpha2.OutputStream_OUTPUT_STREAM_STDOUT, Offset: after, Data: e.output[after:min(after+size, uint64(len(e.output)))]}
		if err := stream.Send(&v1alpha2.ReadExecOutputResponse{Part: &v1alpha2.ReadExecOutputResponse_Chunk{Chunk: chunk}}); err != nil {
			return err
		}
	}
	return stream.Send(&v1alpha2.ReadExecOutputResponse{Part: &v1alpha2.ReadExecOutputResponse_Record{Record: e.record}})
}

func (f *fakeRuntime) SignalExec(_ context.Context, req *v1alpha2.SignalExecRequest) (*v1alpha2.SignalExecResponse, error) {
	if hook := current(f, &f.onSignal); hook != nil {
		hook(req.GetMachineId())
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("SignalExec " + req.GetExecId())
	e, ok := f.execs[req.GetExecId()]
	if req.GetExecId() == entrypointExec {
		c := f.container(req.GetMachineId(), req.GetContainer())
		if ok = c != nil && c.exec != nil; ok {
			e = c.exec
		}
		if f.ignoresTerm[req.GetContainer()] && req.GetSignal() != sigKill {
			return &v1alpha2.SignalExecResponse{}, nil
		}
	}
	if !ok || e.record != nil {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "exec "+req.GetExecId())
	}
	if f.outlives {
		return &v1alpha2.SignalExecResponse{}, nil
	}
	e.finish(&v1alpha2.ExecRecord{ExecId: req.GetExecId(), Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED, TermSignal: req.GetSignal()})
	return &v1alpha2.SignalExecResponse{}, nil
}

func (f *fakeRuntime) WriteExecInput(_ context.Context, req *v1alpha2.WriteExecInputRequest) (*v1alpha2.WriteExecInputResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.execs[req.GetExecId()]
	if !ok {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "exec "+req.GetExecId())
	}
	if f.takeInput != nil {
		if req.GetOffset() > uint64(len(e.input)) {
			return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "the offset is past the input taken")
		}
		fresh := req.GetData()[min(uint64(len(req.GetData())), uint64(len(e.input))-req.GetOffset()):]
		n, err := f.takeInput(fresh)
		if err != nil {
			return nil, err
		}
		e.input = append(e.input, fresh[:n]...)
		e.inputClosed = req.GetClose() && n == len(fresh)
	} else if req.GetOffset() == uint64(len(e.input)) {
		e.input = append(e.input, req.GetData()...)
		e.inputClosed = req.GetClose()
		if e.req.GetTerminal() != nil && e.record == nil {
			e.output = append(e.output, req.GetData()...)
			if bytes.IndexByte(req.GetData(), 0x04) >= 0 {
				e.finish(&v1alpha2.ExecRecord{ExecId: req.GetExecId(), Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED})
			}
		}
	}
	return &v1alpha2.WriteExecInputResponse{AcceptedOffset: uint64(len(e.input)), Closed: e.inputClosed}, nil
}

func (f *fakeRuntime) ResizeTerminal(_ context.Context, req *v1alpha2.ResizeTerminalRequest) (*v1alpha2.ResizeTerminalResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.execs[req.GetExecId()]; !ok {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "exec "+req.GetExecId())
	}
	f.resizes = append(f.resizes, req.GetSize())
	return &v1alpha2.ResizeTerminalResponse{}, nil
}

func (f *fakeRuntime) running(id string) error {
	if f.machines[id] != v1alpha2.MachineState_MACHINE_STATE_RUNNING {
		return v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "machine not running")
	}
	return nil
}

func (f *fakeRuntime) ReadFile(req *v1alpha2.ReadFileRequest, stream grpc.ServerStreamingServer[v1alpha2.ReadFileResponse]) error {
	if hook := current(f, &f.onReadFile); hook != nil {
		hook(req.GetPath())
	}
	f.mu.Lock()
	err := f.running(req.GetMachineId())
	data, ok := f.files[req.GetPath()]
	end := f.readEnd
	if end != nil {
		data = data[:min(f.readBytes, len(data))]
	}
	f.mu.Unlock()
	if err != nil {
		return err
	}
	if !ok {
		return v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "no file "+req.GetPath())
	}
	for len(data) > 0 {
		n := min(len(data), 3)
		if err := stream.Send(&v1alpha2.ReadFileResponse{Chunk: data[:n]}); err != nil {
			return err
		}
		data = data[n:]
	}
	return end
}

func (f *fakeRuntime) WriteFile(stream grpc.ClientStreamingServer[v1alpha2.WriteFileRequest, v1alpha2.WriteFileResponse]) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	start := first.GetStart()
	var data []byte
	for {
		part, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		data = append(data, part.GetChunk()...)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.running(start.GetMachineId()); err != nil {
		return err
	}
	f.files[start.GetPath()] = data
	return stream.SendAndClose(&v1alpha2.WriteFileResponse{})
}

func (f *fakeRuntime) PatchFile(_ context.Context, req *v1alpha2.PatchFileRequest) (*v1alpha2.PatchFileResponse, error) {
	if hook := current(f, &f.onPatch); hook != nil {
		hook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.running(req.GetMachineId()); err != nil {
		return nil, err
	}
	if _, ok := f.files[req.GetPath()]; !ok {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "no file "+req.GetPath())
	}
	if f.patchErr != nil {
		return nil, f.patchErr
	}
	f.patches = append(f.patches, req)
	return &v1alpha2.PatchFileResponse{}, nil
}

// RemoveFile removes a file, and refuses a path with files below it as a
// directory that is not empty; a path that names nothing succeeds.
func (f *fakeRuntime) RemoveFile(_ context.Context, req *v1alpha2.RemoveFileRequest) (*v1alpha2.RemoveFileResponse, error) {
	if hook := current(f, &f.onRemove); hook != nil {
		hook(req.GetPath())
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.removeUnsupported {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_UNSUPPORTED, "remove file")
	}
	if err := f.running(req.GetMachineId()); err != nil {
		return nil, err
	}
	f.removes = append(f.removes, req.GetPath())
	for p := range f.files {
		if strings.HasPrefix(p, req.GetPath()+"/") {
			return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, req.GetPath()+" is a directory that is not empty")
		}
	}
	delete(f.files, req.GetPath())
	return &v1alpha2.RemoveFileResponse{}, nil
}

func (f *fakeRuntime) ListFiles(req *v1alpha2.ListFilesRequest, stream grpc.ServerStreamingServer[v1alpha2.ListFilesResponse]) error {
	f.mu.Lock()
	var entries []*v1alpha2.FileEntry
	for _, p := range slices.Sorted(maps.Keys(f.files)) {
		if path.Dir(p) == req.GetPath() {
			entries = append(entries, &v1alpha2.FileEntry{Path: p, Kind: v1alpha2.EntryKind_ENTRY_KIND_FILE, Size: uint64(len(f.files[p]))})
		}
	}
	f.mu.Unlock()
	for _, e := range entries {
		if err := stream.Send(&v1alpha2.ListFilesResponse{Entries: []*v1alpha2.FileEntry{e}}); err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeRuntime) SearchFiles(req *v1alpha2.SearchFilesRequest, stream grpc.ServerStreamingServer[v1alpha2.SearchFilesResponse]) error {
	f.mu.Lock()
	var matches []string
	for _, p := range slices.Sorted(maps.Keys(f.files)) {
		rel, ok := strings.CutPrefix(p, req.GetPath()+"/")
		if ok {
			if m, _ := path.Match(req.GetPattern(), rel); m {
				matches = append(matches, rel)
			}
		}
	}
	f.mu.Unlock()
	return stream.Send(&v1alpha2.SearchFilesResponse{Matches: matches})
}

func (f *fakeRuntime) GetRuntimeInfo(context.Context, *v1alpha2.GetRuntimeInfoRequest) (*v1alpha2.GetRuntimeInfoResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.infoCalls++
	return &v1alpha2.GetRuntimeInfoResponse{Release: f.release, MachinePrefixes: f.prefixes}, nil
}

// endEntrypoint ends a machine's first started container as its process
// would, with output written before it; the machine keeps running.
func (f *fakeRuntime) endEntrypoint(id string, output string, end *v1alpha2.ExecRecord) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e := f.entrypoints[id]
	e.output = []byte(output)
	end.ExecId = entrypointExec
	e.finish(end)
}

// endContainer ends the named container of a machine, as endEntrypoint does.
func (f *fakeRuntime) endContainer(id, name, output string, end *v1alpha2.ExecRecord) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e := f.container(id, name).exec
	e.output = []byte(output)
	end.ExecId = entrypointExec
	e.finish(end)
}

// ctrRequest answers the create of a machine's container.
func (f *fakeRuntime) ctrRequest(id, name string) *v1alpha2.CreateContainerRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c := f.container(id, name); c != nil {
		return c.req
	}
	return nil
}

func (f *fakeRuntime) AttachLayer(_ context.Context, req *v1alpha2.AttachLayerRequest) (*v1alpha2.AttachLayerResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := req.GetMachineId()
	f.record("AttachLayer " + id + " " + req.GetDigest())
	if _, ok := f.machines[id]; !ok {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "machine "+id)
	}
	if slices.ContainsFunc(f.layers[id], func(l fakeLayer) bool { return l.digest == req.GetDigest() }) {
		return &v1alpha2.AttachLayerResponse{}, nil
	}
	file := path.Join(f.layerDir, strings.TrimPrefix(req.GetDigest(), "sha256:"))
	if _, err := os.Stat(file); f.layerDir == "" || err != nil {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "the node's layer directory holds no layer "+req.GetDigest())
	}
	f.layers[id] = append(f.layers[id], fakeLayer{digest: req.GetDigest(), path: file})
	return &v1alpha2.AttachLayerResponse{}, nil
}

func (f *fakeRuntime) DetachLayer(_ context.Context, req *v1alpha2.DetachLayerRequest) (*v1alpha2.DetachLayerResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := req.GetMachineId()
	f.record("DetachLayer " + id + " " + req.GetDigest())
	for _, p := range f.merged[id] {
		if p.GetUsrLayer() == req.GetDigest() || p.GetEtcLayer() == req.GetDigest() {
			return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "the guest is using layer "+req.GetDigest())
		}
	}
	f.layers[id] = slices.DeleteFunc(f.layers[id], func(l fakeLayer) bool { return l.digest == req.GetDigest() })
	return &v1alpha2.DetachLayerResponse{}, nil
}

func (f *fakeRuntime) ApplyPlugins(_ context.Context, req *v1alpha2.ApplyPluginsRequest) (*v1alpha2.ApplyPluginsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := req.GetMachineId()
	f.record("ApplyPlugins " + id)
	if f.machines[id] != v1alpha2.MachineState_MACHINE_STATE_RUNNING {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "machine "+id+" is not running")
	}
	if f.noPlugins[id] {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "the Guest Agent lacks plugins/v1")
	}
	for _, p := range req.GetPlugins() {
		for _, d := range []string{p.GetUsrLayer(), p.GetEtcLayer()} {
			if d != "" && !slices.ContainsFunc(f.layers[id], func(l fakeLayer) bool { return l.digest == d }) {
				return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "machine "+id+" has not attached the layers "+d)
			}
		}
		if p.GetBase().GetOsId() == "refuse" {
			return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, `the guest refused plugin "`+p.GetName()+`": built for refuse`)
		}
	}
	f.merged[id] = req.GetPlugins()
	f.applies[id]++
	in, cut := id+"/"+req.GetContainer(), false
	f.mergedIn[in] = nil
	for _, p := range req.GetPlugins() {
		f.mergedIn[in] = append(f.mergedIn[in], p.GetName())
		cut = cut || f.cutApplies[p.GetName()]
	}
	if cut {
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_FAILED, "apply plugins: context deadline exceeded")
	}
	resp := &v1alpha2.ApplyPluginsResponse{}
	for _, p := range req.GetPlugins() {
		for _, s := range p.GetServices() {
			resp.Services = append(resp.Services, &v1alpha2.PluginServiceExec{Plugin: p.GetName(), Service: s.GetName(), ExecId: "service/" + p.GetName() + "/" + s.GetName() + "/1"})
		}
	}
	return resp, nil
}

// pluginState answers a machine's attached layers, as digest and file, and its guest's merged
// plugins by name.
func (f *fakeRuntime) pluginState(id string) ([]fakeLayer, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var names []string
	for _, p := range f.merged[id] {
		names = append(names, p.GetName())
	}
	return slices.Clone(f.layers[id]), names
}

// snapshotImage answers the image digest of the first container a snapshot
// held.
func (f *fakeRuntime) snapshotImage(id string) string {
	for _, c := range f.snapCtrs[id] {
		return c.req.GetImageDigest()
	}
	return ""
}
