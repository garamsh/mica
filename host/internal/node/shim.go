package node

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/garamsh/mvmd/lib/nodeapi"
	"github.com/garamsh/mvmd/lib/release"
	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mvmd/lib/shimapi"
	"github.com/garamsh/mvmd/lib/shimapi/v1alpha1"
)

// Runtimes maps each containerd runtime handler the node serves, such as
// mvmd-light, to the runtime API of the mvmd that runs its VMM (ADR 0155
// item 2).
type Runtimes map[string]v1alpha2.RuntimeServiceClient

// Version is the node agent's version, answered by Info for a reader: its
// release, or "dev" for a build that was not stamped.
var Version = cmp.Or(release.Version(), "dev")

// The signals the shim API's Kill takes that mean "end now".
const (
	sigKill = 9
	sigTerm = 15
)

// StopGrace is how long a VM is given to stop after a signal other than
// SIGKILL before mvmd ends its VMM.
const StopGrace = 30 * time.Second

// DefaultWatchInterval is how often a running container's VM is looked at to
// see whether it stopped by itself.
const DefaultWatchInterval = time.Second

// The exit statuses of a container whose VM ended with no exit of its
// workload to give, or an exec that did not run to its end (ADR 0155 item 4,
// ADR 0160).
const (
	exitVMFaulted    = 255
	exitNotStarted   = 127
	exitCutShort     = 128 + sigKill
	signalExitOffset = 128
)

// cgroupRelease is the release of the runtime API that added a Machine's
// cgroup and its entrypoint's end (runtime-api.md, RA-161 and RA-162), and
// restoreCgroupRelease the one that added a restore's cgroup (RA-170).
const (
	cgroupRelease        = 2
	restoreCgroupRelease = 5
)

// annotationSandboxID is on every Machine the node agent creates, naming the
// CRI sandbox of its Pod; a template's Machine carries it empty. A restored
// Machine keeps its snapshot's annotations, so it marks the node agent's
// Machines to the Reclaimer.
const annotationSandboxID = "mvmd.garam.sh/sandbox-id"

// Shim serves the shim API (ADR 0126) on the node's mvmd: a Pod's sandbox is
// a record of the node agent's, and the Pod's one container is a VM on the
// mvmd its handler names (ADR 0155).
type Shim struct {
	v1alpha1.UnimplementedShimServiceServer

	// window is the node agent's release window (ADR 0188).
	window *Window
	// defaults and pods size a container's VM (SetMachineSizing).
	defaults MachineDefaults
	pods     PodReader

	path          string
	runtimes      Runtimes
	log           *slog.Logger
	watchInterval time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu   sync.Mutex
	recs *records
	// done holds, per held process not yet stopped, a channel closed when it
	// stops.
	done map[procKey]chan struct{}
	// restarts counts the restarts the node agent made of each Machine, by
	// its id: odd while one runs, so the watch takes neither its stop nor a
	// state read across it as the container's end.
	restarts map[string]uint64
	// busy holds, per process, what a call does to it outside s.mu while it
	// waits on mvmd: a Start booting or restoring a container's VM or
	// starting an exec, or a Delete ending a container's VM. A second Start
	// or a Delete of that process is refused meanwhile.
	busy map[procKey]string

	// sleep keeps each VM's use and sleep, which has a lock of its own.
	sleep *sleepBook
	// deepen asks the DiskSleeper for a pass, after a wake from the node's
	// disk took memory from the wake reserve.
	deepen chan struct{}
	// metrics holds the wake and pause histograms once Instrument made them.
	metrics atomic.Pointer[shimMetrics]
	// restores answers the snapshot a new Pod's VM is restored from; nil
	// outside a cluster, where every VM boots.
	restores restoreSource
	// templates answers how a new Pod's VM starts from its template's
	// snapshot; nil outside a cluster.
	templates *Templates
	// suspends keeps the memory of a Suspended Sandbox's VM across its Pods;
	// nil outside a cluster.
	suspends *Suspender
	// reclaimer is the Reclaimer of the node's disk, whose last pass the
	// disk instruments read; nil outside a cluster.
	reclaimer atomic.Pointer[Reclaimer]
}

type procKey struct{ container, exec string }

// NewShim reads the records at statePath and serves them: a running
// container's VM is watched again and a running exec's output is relayed
// again from where it stopped, so the node agent's restart changes nothing a
// shim sees. watchInterval zero is DefaultWatchInterval.
func NewShim(statePath string, runtimes Runtimes, log *slog.Logger, watchInterval time.Duration) (*Shim, error) {
	recs, err := loadRecords(statePath)
	if err != nil {
		return nil, err
	}
	if watchInterval == 0 {
		watchInterval = DefaultWatchInterval
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Shim{window: NewWindow(release.Version()), defaults: DefaultMachineDefaults, path: statePath, runtimes: runtimes, log: log, watchInterval: watchInterval, ctx: ctx, cancel: cancel, recs: recs, done: map[procKey]chan struct{}{}, restarts: map[string]uint64{}, busy: map[procKey]string{}, sleep: newSleepBook(time.Now), deepen: make(chan struct{}, 1)}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range recs.Containers {
		if c.Proc.Status != statusStopped {
			s.done[procKey{c.ID, ""}] = make(chan struct{})
			if c.Kind == kindContainer && c.Proc.Status == statusRunning {
				s.watch(c.ID)
			}
		}
		for id, p := range c.Execs {
			if p.Status == statusStopped {
				continue
			}
			s.done[procKey{c.ID, id}] = make(chan struct{})
			if p.Status == statusRunning {
				s.relay(c.ID, id)
			}
		}
	}
	return s, nil
}

// Close stops the watches and relays. The VMs and the processes in them run
// on; a node agent started again on the same state file takes them up.
func (s *Shim) Close() {
	s.cancel()
	s.wg.Wait()
}

func invalid(err error) error { return status.Error(codes.InvalidArgument, err.Error()) }

func notFound(containerID, execID string) error {
	if execID == "" {
		return status.Errorf(codes.NotFound, "container %q not found", containerID)
	}
	return status.Errorf(codes.NotFound, "process %q of container %q not found", execID, containerID)
}

// runtimeError answers a runtime API failure with its own code, so a caller
// tells a refusal from an outage.
func runtimeError(op string, err error) error {
	code := status.Code(err)
	if code == codes.Unknown || code == codes.OK {
		code = codes.Internal
	}
	return status.Errorf(code, "%s: %v", op, err)
}

// save writes the records. The caller holds s.mu.
func (s *Shim) save() error {
	if err := s.recs.save(s.path); err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	return nil
}

// find answers the container and process an id pair names. The caller holds
// s.mu.
func (s *Shim) find(containerID, execID string) (*container, *process, error) {
	c, ok := s.recs.Containers[containerID]
	if !ok {
		return nil, nil, notFound(containerID, "")
	}
	if execID == "" {
		return c, c.Proc, nil
	}
	p, ok := c.Execs[execID]
	if !ok {
		return nil, nil, notFound(containerID, execID)
	}
	return c, p, nil
}

// podCgroup answers the cgroup a call that needs release needs of the runtime
// API names for the Machine of a container whose cgroup is path: path, to the
// handler's node of that release or later, and none to an older one, which
// drops the field and runs the VMM in its own parents, as before the field,
// saying so in the log as unplaced.
func (s *Shim) podCgroup(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, handler, path string, needs uint32, unplaced string) (string, error) {
	if path == "" {
		return "", nil
	}
	info, err := runtime.GetRuntimeInfo(ctx, &v1alpha2.GetRuntimeInfoRequest{})
	if err != nil {
		return "", err
	}
	if info.GetRelease() < needs {
		s.log.Warn(unplaced, "handler", handler, "release", info.GetRelease(), "needs", needs)
		return "", nil
	}
	return path, nil
}

// stop records that a process ended with status and releases its waiters. The
// caller holds s.mu and saves.
func (s *Shim) stop(containerID, execID string, p *process, exitStatus uint32) {
	if p.Status == statusStopped {
		return
	}
	p.Status = statusStopped
	p.Exit = &exit{Status: exitStatus, ExitedAt: time.Now().UTC()}
	s.release(procKey{containerID, execID})
}

// release wakes a process's waiters and forgets its channel. The caller
// holds s.mu.
func (s *Shim) release(k procKey) {
	if ch, ok := s.done[k]; ok {
		close(ch)
		delete(s.done, k)
	}
}

func protoStdio(io stdio) *v1alpha1.Stdio {
	return &v1alpha1.Stdio{Stdin: io.Stdin, Stdout: io.Stdout, Stderr: io.Stderr, Terminal: io.Terminal}
}

func fromProtoStdio(io *v1alpha1.Stdio) stdio {
	return stdio{Stdin: io.GetStdin(), Stdout: io.GetStdout(), Stderr: io.GetStderr(), Terminal: io.GetTerminal()}
}

func protoExit(e *exit) *v1alpha1.Exit {
	if e == nil {
		return nil
	}
	return &v1alpha1.Exit{Status: e.Status, ExitedAt: timestamppb.New(e.ExitedAt)}
}

// Info answers the shim API version and the release the node agent serves,
// refusing a shim of a release more than one minor from its own (ADR 0188).
func (s *Shim) Info(_ context.Context, req *v1alpha1.InfoRequest) (*v1alpha1.InfoResponse, error) {
	if err := s.window.Shim(req.GetRelease()); err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "%v: the shim of %s and the node agent of %s: %v; upgrade one to the other's minor release or the one before it (ADR 0188)", shimapi.ErrOutsideWindow, req.GetRelease(), s.window.self, err)
	}
	return &v1alpha1.InfoResponse{ApiVersions: []string{shimapi.Version}, NodeAgentVersion: Version, Release: s.window.self}, nil
}

// SetWindow has the node agent check its release window with w: the shim's at
// Info, and the controller's at Create. Without it the window is of the
// node agent's own release and the controller's is not known. It is called
// before the shim API is served.
func (s *Shim) SetWindow(w *Window) { s.window = w }

// Create holds a sandbox as a record, or creates a container's VM on the mvmd
// of its handler from the image its spec names, not started.
func (s *Shim) Create(ctx context.Context, req *v1alpha1.CreateRequest) (*v1alpha1.CreateResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, invalid(err)
	}
	spec, err := parseSpec(req.GetSpec())
	if err != nil {
		return nil, invalid(err)
	}
	runtime, ok := s.runtimes[req.GetRuntimeHandler()]
	if !ok {
		return nil, status.Errorf(codes.FailedPrecondition, "runtime handler %q is not served on this node", req.GetRuntimeHandler())
	}
	if err := s.window.Refusal(); err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	c := &container{
		ID:         req.GetContainerId(),
		SandboxID:  req.GetSandboxId(),
		Handler:    req.GetRuntimeHandler(),
		Bundle:     req.GetBundle(),
		CgroupPath: req.GetCgroupPath(),
		Proc:       &process{Status: statusCreated, Stdio: fromProtoStdio(req.GetStdio())},
	}
	if req.GetKind() == v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX {
		c.Kind = kindSandbox
		c.Pod = spec.pod()
		return s.hold(c)
	}
	c.Kind = kindContainer
	c.MachineID = c.ID
	if spec.Process == nil || len(spec.Process.Args) == 0 {
		return nil, invalid(errors.New("the spec has no process args"))
	}
	env, err := spec.Process.envMap()
	if err != nil {
		return nil, invalid(err)
	}
	repository, digest, err := spec.imageRef()
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	// The probes annotation is checked before the restore branch, so a
	// malformed one is refused the same way whether the VM is booted or
	// restored. A restored Machine keeps the probes its snapshot recorded:
	// RestoreMachineRequest takes none.
	probes, err := spec.probes()
	if err != nil {
		return nil, invalid(err)
	}
	from, err := s.restoredSnapshot(ctx, c, digest)
	if err != nil {
		return nil, err
	}
	if from != nil {
		// The VM is restored at the start, which makes it running; until
		// then the record alone is held.
		c.FromSnapshot = from
		return s.hold(c)
	}
	size, err := s.sizeOf(ctx, spec)
	switch {
	case errors.Is(err, errSizeNotRead):
		return nil, status.Error(codes.Unavailable, err.Error())
	case err != nil:
		return nil, invalid(err)
	}
	tmpl, err := s.templateStartFor(ctx, c, templateJob{handler: c.Handler, proc: spec.Process, env: env, probes: probes, size: size, repository: repository, digest: digest})
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	if tmpl != nil {
		// Restored, or put to wait on the node's disk, at the start.
		c.FromTemplate = tmpl
		return s.hold(c)
	}
	// The record is held before the VM is made, so a second create of the id
	// or a second container of the Pod is refused while the image is pulled.
	if _, err := s.hold(c); err != nil {
		return nil, err
	}
	err = s.createMachine(ctx, runtime, c, spec.Process, env, probes, size, repository, digest)
	s.mu.Lock()
	ours := s.recs.Containers[c.ID] == c
	if err != nil {
		var saveErr error
		if ours {
			delete(s.recs.Containers, c.ID)
			s.release(procKey{c.ID, ""})
			saveErr = s.save()
		}
		s.mu.Unlock()
		return nil, errors.Join(err, saveErr)
	}
	s.mu.Unlock()
	if !ours {
		// A Delete took the record while the image was pulled: the VM made
		// for it has no container, and goes.
		if _, err := runtime.DeleteMachine(context.WithoutCancel(ctx), &v1alpha2.DeleteMachineRequest{MachineId: c.MachineID}); err != nil && v1alpha2.KindOf(err) != v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND {
			s.log.Warn("delete the machine of a container deleted while it was created", "machine", c.MachineID, "error", err)
		}
		return nil, status.Errorf(codes.Aborted, "container %q was deleted while it was created", c.ID)
	}
	return &v1alpha1.CreateResponse{Pid: c.Proc.PID}, nil
}

// restoredSnapshot answers the snapshot a new container's VM is restored from,
// by the annotation on its Pod's Sandbox, or nil when it is booted.
func (s *Shim) restoredSnapshot(ctx context.Context, c *container, imageDigest string) (*snapshotRef, error) {
	s.mu.Lock()
	restores, suspends := s.restores, s.suspends
	sandbox, ok := s.recs.Containers[c.SandboxID]
	var p pod
	if ok {
		p = sandbox.Pod
	}
	s.mu.Unlock()
	if p.Namespace == "" || p.Name == "" {
		return nil, nil
	}
	ref := nodeapi.Sandbox{Namespace: p.Namespace, Name: p.Name}
	// The snapshot a Suspended Sandbox kept comes first: it is the Sandbox's
	// own state, later than any it was created from.
	if suspends != nil {
		from, err := suspends.toRestore(ctx, ref, c.Handler, imageDigest)
		if err != nil || from != nil {
			c.FromSuspend = from != nil
			return from, err
		}
	}
	if restores == nil {
		return nil, nil
	}
	return restores.snapshotToRestore(ctx, ref, c.Handler, imageDigest)
}

// hold records a new container, refusing an id held, a container whose
// sandbox is not held, and a second container of one Pod.
func (s *Shim) hold(c *container) (*v1alpha1.CreateResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.recs.Containers[c.ID]; ok {
		return nil, status.Errorf(codes.AlreadyExists, "container %q exists", c.ID)
	}
	if c.Kind == kindContainer {
		sandbox, ok := s.recs.Containers[c.SandboxID]
		if !ok || sandbox.Kind != kindSandbox {
			return nil, status.Errorf(codes.FailedPrecondition, "sandbox %q is not held", c.SandboxID)
		}
		if other := s.recs.sandboxContainer(c.SandboxID); other != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "the Pod of sandbox %q already runs container %q in its VM, and a Pod runs one", c.SandboxID, other.ID)
		}
		if sandbox.Handler != c.Handler {
			return nil, status.Errorf(codes.FailedPrecondition, "container %q runs under handler %q, its sandbox under %q", c.ID, c.Handler, sandbox.Handler)
		}
	}
	c.Proc.PID = s.recs.newPID()
	s.recs.Containers[c.ID] = c
	s.done[procKey{c.ID, ""}] = make(chan struct{})
	if err := s.save(); err != nil {
		return nil, err
	}
	return &v1alpha1.CreateResponse{Pid: c.Proc.PID}, nil
}

func (s *Shim) createMachine(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, c *container, proc *ociProcess, env map[string]string, probes []*v1alpha2.Probe, size machineSize, repository, digest string) error {
	if _, err := runtime.PullImage(ctx, &v1alpha2.PullImageRequest{Image: &v1alpha2.ImageRef{Repository: repository, Digest: digest}}); err != nil {
		return runtimeError("pull image "+repository+"@"+digest, err)
	}
	envVars := make([]*v1alpha2.EnvVar, 0, len(env))
	for _, name := range slices.Sorted(maps.Keys(env)) {
		envVars = append(envVars, &v1alpha2.EnvVar{Name: name, Value: env[name]})
	}
	req := &v1alpha2.CreateMachineRequest{
		MachineId:     c.MachineID,
		RequestId:     "create-" + c.ID,
		ImageDigest:   digest,
		Resources:     size.resources,
		RootDiskBytes: size.rootDiskBytes,
		Command:       proc.Args,
		Env:           envVars,
		User:          proc.user(),
		WorkingDir:    proc.Cwd,
		Probes:        probes,
		Annotations:   map[string]string{annotationSandboxID: c.SandboxID},
	}
	cgroup, err := s.podCgroup(ctx, runtime, c.Handler, c.CgroupPath, cgroupRelease, "the VM does not run in the Pod's cgroup: the handler's mvmd serves a release of the runtime API before the cgroup")
	if err != nil {
		return runtimeError("read runtime info", err)
	}
	req.Cgroup = cgroup
	if _, err := runtime.CreateMachine(ctx, req); err != nil {
		return runtimeError("create machine "+c.MachineID, err)
	}
	return nil
}

// Start runs a created sandbox, a created container's VM, or a registered
// exec in its container's VM, waking a VM that sleeps first.
func (s *Shim) Start(ctx context.Context, req *v1alpha1.StartRequest) (*v1alpha1.StartResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, invalid(err)
	}
	if req.GetExecId() != "" {
		// The start is a use of the VM, so it is not put to sleep between
		// its wake and the exec.
		defer s.sleep.use(req.GetContainerId())()
		if err := s.wakeFor(ctx, req.GetContainerId()); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, p, err := s.find(req.GetContainerId(), req.GetExecId())
	if err != nil {
		return nil, err
	}
	if req.GetExecId() != "" && c.Proc.Status != statusRunning {
		return nil, status.Errorf(codes.FailedPrecondition, "container %q is %s", c.ID, c.Proc.Status)
	}
	if what := s.busy[procKey{c.ID, req.GetExecId()}]; what != "" {
		return nil, status.Errorf(codes.FailedPrecondition, "process is %s", what)
	}
	if p.Status != statusCreated {
		return nil, status.Errorf(codes.FailedPrecondition, "process is %s, not created", p.Status)
	}
	switch {
	case req.GetExecId() != "":
		if err := s.startExec(ctx, c, req.GetExecId(), p); err != nil {
			return nil, err
		}
	case c.Kind == kindContainer && c.FromTemplate != nil && c.FromTemplate.Pooled:
		poolFromTemplate(c)
	case c.Kind == kindContainer:
		if err := s.bootOrRestore(ctx, c); err != nil {
			return nil, err
		}
		if c.FromSuspend && c.FromTemplate == nil {
			// The Suspender's next pass takes the Sandbox's annotation and pin
			// off and hands the snapshot to the container.
			s.restoredSuspend(c)
		}
		s.watch(c.ID)
	}
	p.Status = statusRunning
	if err := s.save(); err != nil {
		return nil, err
	}
	return &v1alpha1.StartResponse{Pid: p.PID}, nil
}

// bootOrRestore starts a created container's VM, restoring it from the
// template snapshot or the snapshot its record names, or booting it, outside
// s.mu, which the caller holds and holds again on return: a restore takes as
// long as its memory does, and no other container's call waits on it. A Kill
// of the container meanwhile is answered first; the VM started for it is
// stopped and the Start is refused. A Delete of the container is refused
// until the start returns.
func (s *Shim) bootOrRestore(ctx context.Context, c *container) error {
	runtime := s.runtimes[c.Handler]
	var restore *diskSleep
	var what string
	switch {
	case c.FromTemplate != nil:
		disk := templateDisk(c.FromTemplate)
		restore, what = &disk, "template snapshot "+disk.Snapshot.ID
	case c.FromSnapshot != nil:
		restore, what = &diskSleep{Snapshot: *c.FromSnapshot}, "snapshot "+c.FromSnapshot.ID
	}
	k := procKey{c.ID, ""}
	s.busy[k] = "starting"
	s.mu.Unlock()
	var err error
	if restore != nil {
		restore.Restoring = c.MachineID
		if _, err = s.restoreFrom(ctx, runtime, *restore, c.Handler, c.CgroupPath); err != nil {
			err = runtimeError("restore machine "+c.MachineID+" from "+what, err)
		}
	} else if _, err = runtime.StartMachine(ctx, &v1alpha2.StartMachineRequest{MachineId: c.MachineID}); err != nil {
		err = runtimeError("start machine "+c.MachineID, err)
	}
	s.mu.Lock()
	delete(s.busy, k)
	if err != nil {
		return err
	}
	if s.recs.Containers[c.ID] == c && c.Proc.Status == statusCreated {
		return nil
	}
	s.wg.Go(func() {
		if _, err := runtime.StopMachine(s.ctx, &v1alpha2.StopMachineRequest{MachineId: c.MachineID, GracePeriod: durationpb.New(0)}); err != nil {
			s.log.Warn("stop the machine of a container ended while it started", "machine", c.MachineID, "error", err)
		}
	})
	return status.Errorf(codes.FailedPrecondition, "container %q ended while it started", c.ID)
}

// endVM ends what a container being deleted holds on mvmd, its VM and its
// snapshots, outside s.mu, which the caller holds and holds again on return,
// so no other call waits on mvmd's answers. The container is busy meanwhile,
// and what was ended is recorded on return, an error's included.
func (s *Shim) endVM(ctx context.Context, c *container) error {
	k := procKey{c.ID, ""}
	s.busy[k] = "being deleted"
	runtime, machineID := s.runtimes[c.Handler], c.MachineID
	var disk *diskSleep
	if c.Disk != nil {
		d := *c.Disk
		disk = &d
	}
	stale := slices.Clone(c.StaleSnapshots)
	s.mu.Unlock()
	diskEnded, left, err := dropDiskSleep(ctx, runtime, machineID, disk, stale)
	if err == nil {
		_, err = runtime.DeleteMachine(ctx, &v1alpha2.DeleteMachineRequest{MachineId: machineID})
		if err != nil && v1alpha2.KindOf(err) != v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND {
			err = runtimeError("delete machine "+machineID, err)
		} else {
			err = nil
		}
	}
	s.mu.Lock()
	delete(s.busy, k)
	if diskEnded {
		c.Disk = nil
	}
	c.StaleSnapshots = left
	return err
}

// wakeFor wakes the VM of a running container that sleeps under its Pod,
// which the shim API answers as running (ADR 0118 item 2). It takes s.mu
// only to read the records, since a wake from the node's disk writes them; a
// container that is not a running one is left to the caller's checks.
func (s *Shim) wakeFor(ctx context.Context, containerID string) error {
	s.mu.Lock()
	c, ok := s.recs.Containers[containerID]
	if !ok || c.Kind != kindContainer || c.Proc.Status != statusRunning {
		s.mu.Unlock()
		return nil
	}
	target := s.vmLocked(c)
	s.mu.Unlock()
	if _, err := wakeVM(ctx, target); err != nil && !errors.Is(err, errNotAwake) {
		return runtimeError("wake machine "+target.machineID, err)
	}
	return nil
}

// startExec starts a registered exec in its container's VM outside s.mu,
// which the caller holds and holds again on return, so no other call waits on
// mvmd's answer. A Kill of the exec meanwhile is answered first: the command
// started for it is killed and the Start is refused. A second Start or a
// Delete of the exec is refused until the start returns.
func (s *Shim) startExec(ctx context.Context, c *container, execID string, p *process) error {
	if c.Kind != kindContainer {
		return status.Errorf(codes.FailedPrecondition, "container %q is a sandbox, which runs no process of its own", c.ID)
	}
	proc, err := parseProcess(p.Process)
	if err != nil {
		return invalid(err)
	}
	env, err := proc.envMap()
	if err != nil {
		return invalid(err)
	}
	// The runtime's exec id is new for each start, so an exec id containerd
	// uses again after a delete is a new command on mvmd too.
	p.RuntimeExecID = fmt.Sprintf("%s-%d", execID, p.PID)
	req := &v1alpha2.ExecRequest{
		ExecId:     p.RuntimeExecID,
		RequestId:  p.RuntimeExecID,
		MachineId:  c.MachineID,
		Command:    proc.Args,
		Env:        env,
		WorkingDir: proc.Cwd,
		User:       proc.user(),
		Stdin:      p.Stdio.Stdin != "",
	}
	if proc.Terminal {
		size := &v1alpha2.TerminalSize{Rows: 24, Columns: 80}
		if cs := proc.ConsoleSize; cs != nil && cs.Height > 0 && cs.Width > 0 {
			size = &v1alpha2.TerminalSize{Rows: cs.Height, Columns: cs.Width}
		}
		req.Terminal = size
	}
	runtime, k := s.runtimes[c.Handler], procKey{c.ID, execID}
	s.busy[k] = "starting"
	s.mu.Unlock()
	_, err = runtime.Exec(ctx, req)
	s.mu.Lock()
	delete(s.busy, k)
	if err != nil {
		return runtimeError("exec in machine "+c.MachineID, err)
	}
	if s.recs.Containers[c.ID] == c && c.Execs[execID] == p && p.Status == statusCreated {
		s.relay(c.ID, execID)
		return nil
	}
	s.wg.Go(func() {
		_, err := runtime.SignalExec(s.ctx, &v1alpha2.SignalExecRequest{MachineId: req.GetMachineId(), ExecId: req.GetExecId(), Signal: sigKill})
		if err != nil && v1alpha2.KindOf(err) != v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND {
			s.log.Warn("kill an exec ended while it started", "machine", req.GetMachineId(), "exec", req.GetExecId(), "error", err)
		}
	})
	return status.Errorf(codes.FailedPrecondition, "process %q of container %q ended while it started", execID, c.ID)
}

// Exec registers a process to run in a running container's VM.
func (s *Shim) Exec(_ context.Context, req *v1alpha1.ExecRequest) (*v1alpha1.ExecResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, invalid(err)
	}
	if _, err := parseProcess(req.GetProcess()); err != nil {
		return nil, invalid(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, _, err := s.find(req.GetContainerId(), "")
	if err != nil {
		return nil, err
	}
	if c.Proc.Status != statusRunning {
		return nil, status.Errorf(codes.FailedPrecondition, "container %q is %s", c.ID, c.Proc.Status)
	}
	if _, ok := c.Execs[req.GetExecId()]; ok {
		return nil, status.Errorf(codes.AlreadyExists, "process %q of container %q exists", req.GetExecId(), c.ID)
	}
	if c.Execs == nil {
		c.Execs = map[string]*process{}
	}
	c.Execs[req.GetExecId()] = &process{PID: s.recs.newPID(), Status: statusCreated, Stdio: fromProtoStdio(req.GetStdio()), Process: append([]byte(nil), req.GetProcess()...)}
	s.done[procKey{c.ID, req.GetExecId()}] = make(chan struct{})
	if err := s.save(); err != nil {
		return nil, err
	}
	return &v1alpha1.ExecResponse{}, nil
}

// Kill delivers a signal: a sandbox and a created process end with 128 plus
// it, a container's VM is stopped, an exec is signalled in the VM.
func (s *Shim) Kill(ctx context.Context, req *v1alpha1.KillRequest) (*v1alpha1.KillResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, invalid(err)
	}
	// A Suspended Sandbox's VM is written to its snapshot before it stops,
	// outside the records' lock, which the snapshot takes (ADR 0187).
	if req.GetExecId() == "" {
		release, err := s.suspendFirst(ctx, req.GetContainerId())
		if err != nil {
			return nil, err
		}
		defer release()
	}
	s.mu.Lock()
	c, p, err := s.find(req.GetContainerId(), req.GetExecId())
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if p.Status == statusStopped {
		s.mu.Unlock()
		return nil, status.Errorf(codes.NotFound, "process already finished")
	}
	var signals []func(context.Context) error
	if req.GetAll() {
		for id, e := range c.Execs {
			if signal := s.kill(c, id, e, req.GetSignal()); signal != nil {
				signals = append(signals, signal)
			}
		}
	}
	if signal := s.kill(c, req.GetExecId(), p, req.GetSignal()); signal != nil {
		signals = append(signals, signal)
	}
	err = s.save()
	s.mu.Unlock()
	// The signals to running execs are sent once the records' lock is let
	// go, so no other call waits on mvmd's answers.
	for _, signal := range signals {
		err = errors.Join(err, signal(ctx))
	}
	if err != nil {
		return nil, err
	}
	return &v1alpha1.KillResponse{}, nil
}

// kill delivers signal to one process, and answers the call that signals a
// running exec in its VM, for the caller to make once it lets go of s.mu.
// The caller holds s.mu and saves.
func (s *Shim) kill(c *container, execID string, p *process, signal uint32) func(context.Context) error {
	switch {
	case p.Status == statusStopped:
		return nil
	case p.Status == statusCreated || c.Kind == kindSandbox:
		s.stop(c.ID, execID, p, signalExitOffset+signal)
		return nil
	case execID != "":
		runtime, req := s.runtimes[c.Handler], &v1alpha2.SignalExecRequest{MachineId: c.MachineID, ExecId: p.RuntimeExecID, Signal: int32(signal)}
		return func(ctx context.Context) error {
			_, err := runtime.SignalExec(ctx, req)
			if err != nil && v1alpha2.KindOf(err) != v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND {
				return runtimeError("signal exec "+req.GetExecId(), err)
			}
			return nil
		}
	}
	p.Signalled = signal
	if c.Disk != nil {
		// A VM on the node's disk has no VMM to stop: it ends here, and
		// Delete removes its snapshot.
		s.stop(c.ID, "", p, signalExitOffset+signal)
		return nil
	}
	grace := StopGrace
	if signal == sigKill {
		grace = 0
	}
	// The stop runs beside the call: a graceful one takes as long as the
	// guest needs, and Wait answers once it ends.
	s.wg.Go(func() {
		_, err := s.runtimes[c.Handler].StopMachine(s.ctx, &v1alpha2.StopMachineRequest{MachineId: c.MachineID, GracePeriod: durationpb.New(grace)})
		if err != nil {
			s.log.Warn("stop machine", "machine", c.MachineID, "signal", signal, "error", err)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if cur, ok := s.recs.Containers[c.ID]; ok {
			s.stop(c.ID, "", cur.Proc, signalExitOffset+signal)
			if err := s.save(); err != nil {
				s.log.Warn("save records", "error", err)
			}
		}
	})
	return nil
}

// Wait answers once the process has exited.
func (s *Shim) Wait(ctx context.Context, req *v1alpha1.WaitRequest) (*v1alpha1.WaitResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, invalid(err)
	}
	s.mu.Lock()
	_, p, err := s.find(req.GetContainerId(), req.GetExecId())
	ch := s.done[procKey{req.GetContainerId(), req.GetExecId()}]
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if ch != nil {
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// A process that exited answers its exit even when a Delete took it
	// after the wake; one a Delete took before it ever ran has none.
	if p.Exit == nil {
		if _, cur, err := s.find(req.GetContainerId(), req.GetExecId()); err != nil || cur != p {
			return nil, notFound(req.GetContainerId(), req.GetExecId())
		}
	}
	return &v1alpha1.WaitResponse{Exit: protoExit(p.Exit)}, nil
}

var protoStatus = map[procStatus]v1alpha1.Status{
	statusCreated: v1alpha1.Status_STATUS_CREATED,
	statusRunning: v1alpha1.Status_STATUS_RUNNING,
	statusStopped: v1alpha1.Status_STATUS_STOPPED,
}

// State answers a process's status. A VM that sleeps is answered running.
func (s *Shim) State(_ context.Context, req *v1alpha1.StateRequest) (*v1alpha1.StateResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, invalid(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, p, err := s.find(req.GetContainerId(), req.GetExecId())
	if err != nil {
		return nil, err
	}
	return &v1alpha1.StateResponse{Status: protoStatus[p.Status], Pid: p.PID, Exit: protoExit(p.Exit), Stdio: protoStdio(p.Stdio), Bundle: c.Bundle}, nil
}

// Delete removes a process that is not running; a container goes with its
// exec processes and its VM, and a sandbox only once no container names it.
func (s *Shim) Delete(ctx context.Context, req *v1alpha1.DeleteRequest) (*v1alpha1.DeleteResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, invalid(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, p, err := s.find(req.GetContainerId(), req.GetExecId())
	if err != nil {
		return nil, err
	}
	if p.Status == statusRunning {
		return nil, status.Errorf(codes.FailedPrecondition, "process is running")
	}
	// A Delete during a start, or during another Delete, is refused until
	// that call returns: the VM or the command it makes is not yet the
	// record's to delete.
	if what := s.busy[procKey{c.ID, req.GetExecId()}]; what != "" {
		return nil, status.Errorf(codes.FailedPrecondition, "process is %s", what)
	}
	resp := &v1alpha1.DeleteResponse{Pid: p.PID, Exit: protoExit(p.Exit)}
	if req.GetExecId() != "" {
		delete(c.Execs, req.GetExecId())
		s.release(procKey{c.ID, req.GetExecId()})
		return resp, s.save()
	}
	for id, other := range s.recs.Containers {
		if id != c.ID && other.SandboxID == c.ID {
			return nil, status.Errorf(codes.FailedPrecondition, "container %q still names sandbox %q", id, c.ID)
		}
	}
	for _, e := range c.Execs {
		if e.Status == statusRunning {
			return nil, status.Errorf(codes.FailedPrecondition, "an exec process of container %q is running", c.ID)
		}
	}
	if c.Kind == kindContainer {
		if err := s.endVM(ctx, c); err != nil {
			return nil, err
		}
	}
	delete(s.recs.Containers, c.ID)
	s.sleep.drop(c.ID)
	s.release(procKey{c.ID, ""})
	for id := range c.Execs {
		s.release(procKey{c.ID, id})
	}
	return resp, s.save()
}
