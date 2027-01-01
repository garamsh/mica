package node

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/release"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/shimapi"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// Runtimes maps each containerd runtime handler the node serves, such as
// mica-light, to the runtime API of the micad that runs its VMM (ADR 0155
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
// SIGKILL before micad ends its VMM.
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
	// exitSandboxStopped is the exit of a container whose sandbox was stopped
	// under it: 128 plus SIGKILL, as the stop of a VM kills what runs in it
	// (ADR 0193 item 6).
	exitSandboxStopped = signalExitOffset + sigKill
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
const annotationSandboxID = "mica.garam.sh/sandbox-id"

// Shim serves the shim API (ADR 0126) on the node's micad: a Pod's sandbox is
// the Pod's one VM, a Pod-form Machine on the micad its handler names, and each
// of the Pod's containers a container of that Machine (ADR 0193).
type Shim struct {
	v1alpha1.UnimplementedShimServiceServer

	// window is the node agent's release window (ADR 0188).
	window *Window
	// defaults and pods size a Pod's VM (SetMachineSizing).
	defaults MachineDefaults
	pods     PodReader
	// claims, kubeletRoot and hostRoot find a Pod's claims (SetClaims).
	claims                ClaimReader
	kubeletRoot, hostRoot string
	// pullSecrets give a Pod's image pulls their credentials (SetPullSecrets).
	pullSecrets PullSecretReader
	// pullEvents hears of a running pull (SetPullEvents), after
	// pullReportAfter and every pullReportEvery.
	pullEvents                       PullEvents
	pullReportAfter, pullReportEvery time.Duration
	// images fills containerd's store for prepare (SetImageStore), which
	// waits prepareWait before it answers that the fetch goes on. preparing
	// holds, per Sandbox, its one preparation not yet answered; mu guards it.
	images      ImageStore
	prepareWait time.Duration
	preparing   map[nodeapi.Sandbox]*preparation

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
	// relayed holds, per running container, a channel closed once the relay
	// of its output has reached the end micad holds.
	relayed map[string]chan struct{}
	// busy holds, per process, what a call does to it outside s.mu while it
	// waits on micad: a Start booting or restoring a container's VM or
	// starting an exec, or a Delete ending a container's VM. A second Start
	// or a Delete of that process is refused meanwhile.
	busy map[procKey]string

	// sleep keeps each VM's use and sleep, which has a lock of its own.
	sleep *sleepBook
	// computers holds the devices turned on in the VMs, nil on a node that
	// turns on none.
	computers *Computers
	// plugins takes the plugins' status of the VM before off a Sandbox whose
	// VM is made, nil on a node that merges none.
	plugins *Plugins
	// sessions serves the sessions of the VMs, nil on a node that serves none.
	sessions *Sessions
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
	recs, setAside, err := loadRecords(statePath, time.Now())
	if err != nil {
		return nil, err
	}
	if setAside != "" {
		log.Warn("the state file is of the one-container format, which a Pod's records cannot be made from: set aside, starting with none; the VMs it named are ended by the reclaim", "state", statePath, "setAside", setAside)
	}
	if watchInterval == 0 {
		watchInterval = DefaultWatchInterval
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Shim{window: NewWindow(release.Version()), defaults: DefaultMachineDefaults, path: statePath, runtimes: runtimes, log: log, watchInterval: watchInterval, ctx: ctx, cancel: cancel, recs: recs, done: map[procKey]chan struct{}{}, restarts: map[string]uint64{}, relayed: map[string]chan struct{}{}, busy: map[procKey]string{}, sleep: newSleepBook(time.Now), deepen: make(chan struct{}, 1), pullReportAfter: defaultPullReportAfter, pullReportEvery: defaultPullReportEvery, prepareWait: defaultPrepareWait, preparing: map[nodeapi.Sandbox]*preparation{}}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.takeUp()
	for _, c := range recs.Containers {
		if c.Proc.Status != statusStopped {
			s.done[procKey{c.ID, ""}] = make(chan struct{})
		}
		for id, p := range c.Execs {
			if p.Status != statusStopped {
				s.done[procKey{c.ID, id}] = make(chan struct{})
			}
		}
	}
	for _, c := range recs.Containers {
		switch {
		case c.Kind == kindSandbox && c.Proc.Status == statusRunning:
			s.watch(c.ID)
		case c.Kind == kindContainer && c.Proc.Status == statusRunning:
			s.relayEntrypoint(c.ID)
		}
		for id, p := range c.Execs {
			if p.Status == statusRunning {
				s.relay(c.ID, id, true)
			}
		}
		if c.Proc.Status == statusStopped {
			s.endExecs(c)
		}
	}
	for id := range recs.CallExecs {
		s.drainCallExec(id, false)
	}
	return s, nil
}

// takeUp unsets the records' mark of a stop, and has each running exec of a
// node agent that left none, which may have written output or input it did not
// record, end as failed. The caller holds s.mu.
func (s *Shim) takeUp() {
	stopped := s.recs.Stopped
	s.recs.Stopped = false
	for _, c := range s.recs.Containers {
		for _, p := range c.Execs {
			if !stopped && p.Status == statusRunning && !slices.Contains(p.Notices, noticeKilled) {
				p.Notices = append(p.Notices, noticeKilled)
			}
		}
	}
	if err := s.save(); err != nil {
		s.log.Warn("save records", "error", err)
	}
}

// Close stops the watches and relays and marks the records so. The VMs and the
// processes in them run on; a node agent started again on the same state file
// takes them up.
func (s *Shim) Close() {
	// Under mu no call's end starts a drain after it.
	s.mu.Lock()
	closed := s.ctx.Err() != nil
	s.cancel()
	s.mu.Unlock()
	s.wg.Wait()
	if closed {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recs.Stopped = true
	if err := s.save(); err != nil {
		s.log.Warn("save records", "error", err)
	}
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

// additionalGroupsRelease is the release of the runtime API that added a
// process's additional groups (runtime-api.md, RA-211).
const additionalGroupsRelease = 25

// createInRuntime creates the container of req at the handler's runtime,
// saying in the log when it runs without its additional groups: a micad of an
// earlier release drops the field, and makes the container as before it.
func (s *Shim) createInRuntime(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, handler string, req *v1alpha2.CreateContainerRequest) error {
	// The group of the user itself is one the process has without the field.
	_, primary, _ := strings.Cut(req.GetUser(), ":")
	if slices.ContainsFunc(req.GetAdditionalGids(), func(g uint32) bool { return strconv.FormatUint(uint64(g), 10) != primary }) {
		info, err := runtime.GetRuntimeInfo(ctx, &v1alpha2.GetRuntimeInfoRequest{})
		if err != nil {
			return err
		}
		if info.GetRelease() < additionalGroupsRelease {
			s.log.Warn("a container runs without its additional groups: the handler's micad serves a release of the runtime API before them", "handler", handler, "release", info.GetRelease(), "needs", additionalGroupsRelease)
		}
	}
	_, err := runtime.CreateContainer(ctx, req)
	return err
}

// holdOutputRelease is the release of the runtime API that added the hold of a
// command's output for its reader (runtime-api.md, RA-201).
const holdOutputRelease = 17

// holdsOutput answers whether runtime holds a command's output for its reader.
// On an older one the command does not wait, and output lost for it fails the
// exec.
func holdsOutput(ctx context.Context, runtime v1alpha2.RuntimeServiceClient) (bool, error) {
	info, err := runtime.GetRuntimeInfo(ctx, &v1alpha2.GetRuntimeInfoRequest{})
	return info.GetRelease() >= holdOutputRelease, err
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
	if c, ok := s.recs.Containers[containerID]; ok && execID == "" {
		s.endExecs(c)
		if c.Kind == kindSandbox {
			s.sessions.end(containerID)
		}
	}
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
	s.mu.Lock()
	if s.recs.ShimRelease != req.GetRelease() {
		s.recs.ShimRelease = req.GetRelease()
		if err := s.save(); err != nil {
			s.log.Warn("record the shim's release", "release", req.GetRelease(), "error", err)
		}
	}
	s.mu.Unlock()
	if err := s.window.Shim(req.GetRelease()); err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "%v: the shim of %s and the node agent of %s: %v; upgrade one to the other's minor release or the one before it (ADR 0188)", shimapi.ErrOutsideWindow, req.GetRelease(), s.window.self, err)
	}
	return &v1alpha1.InfoResponse{ApiVersions: []string{shimapi.Version}, NodeAgentVersion: Version, Release: s.window.self}, nil
}

// SetWindow has the node agent check its release window with w: the shim's at
// Info, starting from the release the last shim stated before a restart, and
// the controller's at Create. Without it the window is of the
// node agent's own release and the controller's is not known. It is called
// before the shim API is served.
func (s *Shim) SetWindow(w *Window) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.window = w
	if s.recs.ShimRelease != "" {
		// The Pods held keep the shim they started with, and it does not
		// call Info again.
		_ = w.Shim(s.recs.ShimRelease)
	}
}

// podFormRelease is the release of the runtime API that added the Pod form
// and the container calls (runtime-api.md, RA-180 to RA-190), and
// imageVolumeRelease the one that added image volumes and the container's
// no_new_privileges and read_only_root (RA-191, RA-192). A Pod's VM needs
// release 14: release 12 added the Pod's shared PID namespace and the container's
// capabilities_set, so the capabilities a spec names are the container's, and
// release 14 has Start container start a container its VM's restart ended on
// its kept writable layer (RA-196), which the VM's restart for plugins needs.
const (
	podFormRelease     = 14
	imageVolumeRelease = 11
)

// Create holds a sandbox, whose VM is the Pod's one Machine and is made here
// and started by Start, or a container, which is made in the running VM from
// the image its spec names, not started.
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
		c.Kind, c.Pod, c.MachineID, c.NetNS = kindSandbox, spec.pod(), c.ID, spec.networkNamespace()
		return s.createSandbox(ctx, runtime, c, spec)
	}
	c.Kind = kindContainer
	return s.createContainer(ctx, runtime, c, spec)
}

// createSandbox holds a sandbox and, unless its VM is restored at its start,
// creates the Pod's Machine, sized by the Pod and holding its volumes. The
// restore is decided here, from the Pod's images: the Sandbox's suspend
// snapshot, then its SandboxSnapshot, then its template's snapshot.
func (s *Shim) createSandbox(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, c *container, spec *ociSpec) (*v1alpha1.CreateResponse, error) {
	info, err := runtime.GetRuntimeInfo(ctx, &v1alpha2.GetRuntimeInfoRequest{})
	if err != nil {
		return nil, runtimeError("read runtime info", err)
	}
	if info.GetRelease() < podFormRelease {
		return nil, status.Errorf(codes.FailedPrecondition, "the micad of runtime handler %q serves release %d of the runtime API; a Pod's one VM needs release %d", c.Handler, info.GetRelease(), podFormRelease)
	}
	// The Pod's probes are the main container's, but their annotation is the
	// Pod's, so a malformed one is refused before a VM is made or restored.
	if _, err := spec.probes(); err != nil {
		return nil, invalid(err)
	}
	plan, err := s.planPod(ctx, spec)
	if err != nil {
		return nil, planError(err)
	}
	if len(plan.claims) > 0 && info.GetRelease() < claimRelease {
		return nil, status.Errorf(codes.FailedPrecondition, "the Pod has a claim volume, which needs release %d of the runtime API; the micad of runtime handler %q serves release %d", claimRelease, c.Handler, info.GetRelease())
	}
	if len(plan.pulls) > 0 && info.GetRelease() < imageVolumeRelease {
		return nil, status.Errorf(codes.FailedPrecondition, "the Pod has an image volume, which needs release %d of the runtime API; the micad of runtime handler %q serves release %d", imageVolumeRelease, c.Handler, info.GetRelease())
	}
	c.Layout, c.Claims, c.Declared = plan.layout, plan.claims, plan.declared
	if err := s.plugins.begin(ctx, c.Pod); err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	from, err := s.restoredSnapshot(ctx, c, plan.images())
	if err != nil {
		return nil, err
	}
	if from != nil {
		// The VM is restored at the start, which makes it running; until
		// then the record alone is held.
		c.FromSnapshot = from
		return s.hold(c)
	}
	tmpl, err := s.templateStartFor(ctx, c, plan)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	if tmpl != nil {
		// Restored, or put to wait on the node's disk, at the start.
		c.FromTemplate = tmpl
		return s.hold(c)
	}
	// The record is held before the VM is made, so a second create of the id
	// is refused while the images are pulled.
	if _, err := s.hold(c); err != nil {
		return nil, err
	}
	err = s.createMachine(ctx, runtime, machineMake{id: c.MachineID, sandboxID: c.ID, pod: c.Pod, handler: c.Handler, cgroup: c.CgroupPath, size: plan.size, volumes: plan.volumes, pulls: plan.pulls, share: plan.share})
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
		// A Delete took the record while the images were pulled: the VM made
		// for it has no sandbox, and goes.
		if _, err := runtime.DeleteMachine(context.WithoutCancel(ctx), &v1alpha2.DeleteMachineRequest{MachineId: c.MachineID}); err != nil && v1alpha2.KindOf(err) != v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND {
			s.log.Warn("delete the machine of a sandbox deleted while it was created", "machine", c.MachineID, "error", err)
		}
		return nil, status.Errorf(codes.Aborted, "sandbox %q was deleted while it was created", c.ID)
	}
	return &v1alpha1.CreateResponse{Pid: c.Proc.PID}, nil
}

// createContainer creates a container in its Pod's running VM, or adopts the
// one a restored VM already runs of its Kubernetes name and image (ADR 0193
// item 1.5), and holds it.
func (s *Shim) createContainer(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, c *container, spec *ociSpec) (*v1alpha1.CreateResponse, error) {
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
	probes, err := spec.probes()
	if err != nil {
		return nil, invalid(err)
	}
	name := spec.Annotations[annotationContainerName]
	if name == "" {
		return nil, invalid(fmt.Errorf("the spec has no %s annotation", annotationContainerName))
	}
	c.Name, c.KubernetesName, c.ImageDigest = c.ID, name, digest
	req, err := s.containerRequest(c, spec, env, probes)
	if errors.Is(err, errNonRoot) {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	if err != nil {
		return nil, invalid(err)
	}
	if run, err := protojson.Marshal(req); err == nil {
		c.Run = run
	}
	if _, err := s.hold(c); err != nil {
		return nil, err
	}
	defer s.sleep.use(c.SandboxID)()
	adopted, err := s.makeContainer(ctx, runtime, c, req, repository)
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
	if ours {
		err = s.save()
	}
	templates := s.templates
	s.mu.Unlock()
	if !ours {
		// A Delete took the record while the container was made: what was
		// made for it has no record, and goes.
		if !adopted {
			_ = s.deleteMachineContainer(context.WithoutCancel(ctx), runtime, req.GetMachineId(), c.Name)
		}
		return nil, status.Errorf(codes.Aborted, "container %q was deleted while it was created", c.ID)
	}
	if err != nil {
		return nil, err
	}
	if templates != nil {
		templates.collect(c.SandboxID, req, repository)
	}
	return &v1alpha1.CreateResponse{Pid: c.Proc.PID}, nil
}

// makeContainer adopts or creates c's container in its Pod's Machine, with req,
// and answers whether it adopted one, which sets c.Name to the Machine's name
// for it.
func (s *Shim) makeContainer(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, c *container, req *v1alpha2.CreateContainerRequest, repository string) (adopted bool, err error) {
	if s.pooled(c.SandboxID) {
		// A warm pool's VM stays on the disk: the container is recorded, and
		// adopted or made when a claim restores the VM.
		return false, s.checkTemplateEnv(c, req)
	}
	if err := s.wakeFor(ctx, c.SandboxID); err != nil {
		return false, err
	}
	s.mu.Lock()
	sandbox := s.recs.Containers[c.SandboxID]
	restored := sandbox != nil && (sandbox.FromSnapshot != nil || sandbox.FromTemplate != nil)
	running := sandbox != nil && sandbox.Proc.Status == statusRunning
	if running {
		// A wake from the disk restored the VM as a new Machine.
		req.MachineId = sandbox.MachineID
	}
	s.mu.Unlock()
	if !running {
		return false, status.Errorf(codes.FailedPrecondition, "the VM of sandbox %q is not running", c.SandboxID)
	}
	if restored {
		if err := s.checkTemplateEnv(c, req); err != nil {
			return false, err
		}
		resp, err := runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: req.GetMachineId()})
		if err != nil {
			return false, runtimeError("inspect machine "+req.GetMachineId(), err)
		}
		s.mu.Lock()
		if held := s.untaken(c, resp.GetMachine()); held != "" {
			c.Name = held
			s.mu.Unlock()
			return true, nil
		}
		s.mu.Unlock()
	}
	if err := s.pullImage(ctx, runtime, s.podOf(c.SandboxID), &v1alpha2.ImageRef{Repository: repository, Digest: c.ImageDigest}); err != nil {
		return false, err
	}
	if err := s.createInRuntime(ctx, runtime, c.Handler, req); err != nil {
		return false, runtimeError("create container "+req.GetName()+" in machine "+req.GetMachineId(), err)
	}
	return false, nil
}

// pooled answers whether the sandbox's VM waits on the disk as a warm pool's.
func (s *Shim) pooled(sandboxID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.recs.Containers[sandboxID]
	return c != nil && c.Kind == kindSandbox && c.FromTemplate != nil && c.FromTemplate.Pooled && c.Disk != nil
}

// checkTemplateEnv refuses a container of a Pod restored from a template
// whose environment, as the kubelet resolved it, is not the one the template's
// VM runs the container with: the VM's processes hold the template's. The
// template is then not given to a Pod again, so the next Pod boots and a newer
// template is made from its creates.
func (s *Shim) checkTemplateEnv(c *container, req *v1alpha2.CreateContainerRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sandbox := s.recs.Containers[c.SandboxID]
	if sandbox == nil || sandbox.FromTemplate == nil {
		return nil
	}
	want, ok := sandbox.FromTemplate.Env[c.KubernetesName]
	if !ok || want == envDigest(req.GetEnv()) {
		return nil
	}
	if held, ok := s.recs.Templates[sandbox.FromTemplate.Key]; ok {
		held.Superseded = true
	}
	s.log.Warn("a container's environment is not the template's", "sandbox", c.SandboxID, "container", c.KubernetesName, "template", sandbox.FromTemplate.Key)
	return status.Errorf(codes.FailedPrecondition, "the environment the kubelet resolved for container %q is not the one its template's VM runs with; the template is no longer used, so delete the Pod and its replacement starts without it", c.KubernetesName)
}

// untaken answers the name in machine m of the container no create of c's
// Pod has taken yet whose Kubernetes name and image digest are c's, or empty.
// The caller holds s.mu.
func (s *Shim) untaken(c *container, m *v1alpha2.Machine) string {
	for _, held := range m.GetContainers() {
		if held.GetKubernetesName() != c.KubernetesName || held.GetImageDigest() != c.ImageDigest {
			continue
		}
		if !slices.ContainsFunc(s.recs.containersOf(c.SandboxID), func(o *container) bool { return o != c && o.Name == held.GetName() }) {
			return held.GetName()
		}
	}
	return ""
}

// containerRequest answers the runtime API's request that creates c's
// container from its spec: the process, the limits, the capabilities, no new
// privileges and a read-only root as containerd wrote them, and the mounts of
// the Pod's volumes its Pod's spec names. The probes are the main
// container's.
func (s *Shim) containerRequest(c *container, spec *ociSpec, env map[string]string, probes []*v1alpha2.Probe) (*v1alpha2.CreateContainerRequest, error) {
	proc := spec.Process
	envVars := make([]*v1alpha2.EnvVar, 0, len(env))
	for _, name := range slices.Sorted(maps.Keys(env)) {
		envVars = append(envVars, &v1alpha2.EnvVar{Name: name, Value: env[name]})
	}
	cpu, memory, err := spec.containerLimits()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	sandbox := s.recs.Containers[c.SandboxID]
	var layout *podLayout
	var machineID string
	if sandbox != nil {
		layout, machineID = sandbox.Layout, sandbox.MachineID
	}
	// With no Layout the first container made is the main one.
	main := cmp.Or(s.mainLocked(sandbox), c.KubernetesName) == c.KubernetesName
	s.mu.Unlock()
	req := &v1alpha2.CreateContainerRequest{
		MachineId:        machineID,
		RequestId:        "create-" + c.ID,
		Name:             c.ID,
		KubernetesName:   c.KubernetesName,
		ImageDigest:      c.ImageDigest,
		Command:          proc.Args,
		Env:              envVars,
		User:             proc.user(),
		AdditionalGids:   proc.User.AdditionalGids,
		WorkingDir:       proc.Cwd,
		Capabilities:     proc.capabilities(),
		CapabilitiesSet:  true,
		CpuLimitMillis:   cpu,
		MemoryLimitBytes: memory,
		Stdin:            c.Proc.Stdio.Stdin != "",
		NoNewPrivileges:  proc.NoNewPrivileges,
		ReadOnlyRoot:     spec.Root != nil && spec.Root.Readonly,
	}
	if main {
		req.Probes = probes
	}
	if proc.Terminal {
		req.Terminal = &v1alpha2.TerminalSize{Rows: 24, Columns: 80}
		if cs := proc.ConsoleSize; cs != nil && cs.Height > 0 && cs.Width > 0 {
			req.Terminal = &v1alpha2.TerminalSize{Rows: cs.Height, Columns: cs.Width}
		}
	}
	if layout != nil {
		if held, ok := layout.find(c.KubernetesName); ok {
			if held.RunAsNonRoot && proc.User.UID == 0 {
				return nil, errRunsAsRoot(c.KubernetesName)
			}
			req.WritableLayerBytes = held.Ephemeral
			for _, m := range held.Mounts {
				req.Mounts = append(req.Mounts, &v1alpha2.ContainerMount{Volume: m.Volume, Path: m.Path, SubPath: m.SubPath, ReadOnly: m.ReadOnly})
			}
		}
	}
	return req, nil
}

// errNonRoot is a container whose runAsNonRoot its process's uid 0 breaks.
var errNonRoot = errors.New("runAsNonRoot")

// errRunsAsRoot refuses the start of a container with runAsNonRoot whose
// process would run as uid 0, in the kubelet's words for the same refusal.
func errRunsAsRoot(name string) error {
	return fmt.Errorf("%w: container %q has runAsNonRoot and its process would run as root (uid 0)", errNonRoot, name)
}

// mainLocked answers the Kubernetes name of the main container of the Pod of
// sandbox: the layout's, else the first container created. The caller holds
// s.mu.
func (s *Shim) mainLocked(sandbox *container) string {
	if sandbox == nil {
		return ""
	}
	if sandbox.Layout != nil && sandbox.Layout.Main != "" {
		return sandbox.Layout.Main
	}
	if cs := s.recs.containersOf(sandbox.ID); len(cs) > 0 {
		return cs[0].KubernetesName
	}
	return ""
}

// restoredSnapshot answers the snapshot a new sandbox's VM is restored from,
// by the annotation on its Pod's Sandbox, or nil when it is booted. images are
// the digests of the Pod's containers by their Kubernetes names, which the
// snapshot's must match.
func (s *Shim) restoredSnapshot(ctx context.Context, c *container, images map[string]string) (*snapshotRef, error) {
	s.mu.Lock()
	restores, suspends := s.restores, s.suspends
	p := c.Pod
	s.mu.Unlock()
	if p.Namespace == "" || p.Name == "" {
		return nil, nil
	}
	ref := nodeapi.Sandbox{Namespace: p.Namespace, Name: p.Name}
	// The snapshot a Suspended Sandbox kept comes first: it is the Sandbox's
	// own state, later than any it was created from. One discarded leaves the
	// Pod to boot: an older snapshot would take the Sandbox back.
	if suspends != nil {
		from, discarded, err := suspends.toRestore(ctx, ref, p.UID, c.Handler, images, c.Claims, c.Declared)
		if err != nil || from != nil || discarded {
			c.FromSuspend = from != nil
			return from, err
		}
	}
	if restores == nil {
		return nil, nil
	}
	from, err := restores.snapshotToRestore(ctx, ref, c.Handler, images, c.Declared)
	if err == nil && from != nil && len(c.Claims) > 0 {
		return nil, status.Errorf(codes.FailedPrecondition, "the Pod has the claim volume %q and its Sandbox names the SandboxSnapshot of another VM, whose memory does not match what the claim holds: take the annotation %s off the Sandbox", c.Claims[0].Volume, workspaceapi.AnnotationFromSnapshot)
	}
	return from, err
}

// hold records a new sandbox or container, refusing an id held, a container
// whose sandbox is not held or runs under another handler, and a second
// container of a Pod of one Kubernetes name.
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
		if other := s.recs.containerNamed(c.SandboxID, c.KubernetesName); other != nil {
			return nil, status.Errorf(codes.AlreadyExists, "the Pod of sandbox %q already has container %q, %q", c.SandboxID, c.KubernetesName, other.ID)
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

// machineMake is a Pod-form Machine to create: its id, the sandbox it is for
// (empty for a template's), its handler and cgroup, its size and volumes, and
// the images its image volumes name, which are pulled first.
type machineMake struct {
	id, sandboxID, handler, cgroup string
	// pod is the Pod whose image pull secrets the pulls use.
	pod     pod
	size    machineSize
	volumes []*v1alpha2.Volume
	pulls   []*v1alpha2.ImageRef
	share   bool
}

func (s *Shim) createMachine(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, m machineMake) error {
	for _, ref := range m.pulls {
		if err := s.pullImage(ctx, runtime, m.pod, ref); err != nil {
			return err
		}
	}
	req := &v1alpha2.CreateMachineRequest{
		MachineId:     m.id,
		RequestId:     "create-" + m.id,
		Resources:     m.size.resources,
		RootDiskBytes: m.size.rootDiskBytes,
		Pod:           &v1alpha2.PodForm{Volumes: m.volumes, ShareProcessNamespace: m.share},
		Annotations:   map[string]string{annotationSandboxID: m.sandboxID},
	}
	cgroup, err := s.podCgroup(ctx, runtime, m.handler, m.cgroup, cgroupRelease, "the VM does not run in the Pod's cgroup: the handler's micad serves a release of the runtime API before the cgroup")
	if err != nil {
		return runtimeError("read runtime info", err)
	}
	req.Cgroup = cgroup
	if _, err := runtime.CreateMachine(ctx, req); err != nil {
		return runtimeError("create machine "+m.id, err)
	}
	return nil
}

// vmKey answers the id of the sandbox that holds the VM a container, exec or
// sandbox id runs in, and whether the id is a container's.
func (s *Shim) vmKey(id string) (key string, isContainer bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.recs.Containers[id]; ok && c.Kind == kindContainer {
		return c.SandboxID, true
	}
	return id, false
}

// Start runs a created sandbox, which boots or restores its VM, a created
// container, which starts in the VM, or a registered exec in its container,
// waking a VM that sleeps first.
func (s *Shim) Start(ctx context.Context, req *v1alpha1.StartRequest) (*v1alpha1.StartResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, invalid(err)
	}
	if key, isContainer := s.vmKey(req.GetContainerId()); isContainer || req.GetExecId() != "" {
		// The start is a use of the VM, so it is not put to sleep between
		// its wake and the start.
		defer s.sleep.use(key)()
		if req.GetExecId() != "" || !s.pooled(key) {
			if err := s.wakeFor(ctx, key); err != nil {
				return nil, err
			}
		}
	}
	if from := s.toBeRestoredFrom(req.GetContainerId()); from != "" && req.GetExecId() == "" {
		defer s.sleep.turning(req.GetContainerId())()
		s.sessions.settleSuspended(from)
		resp, err := s.start(ctx, req)
		if err == nil {
			s.sessions.takeUp(ctx, req.GetContainerId())
		}
		return resp, err
	}
	return s.start(ctx, req)
}

// toBeRestoredFrom answers the suspend snapshot that a created sandbox whose
// sessions are served is restored from, or "".
func (s *Shim) toBeRestoredFrom(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.recs.Containers[id]
	if s.sessions == nil || !ok || c.Kind != kindSandbox || c.Proc.Status != statusCreated || !c.FromSuspend || c.FromSnapshot == nil {
		return ""
	}
	return c.FromSnapshot.ID
}

func (s *Shim) start(ctx context.Context, req *v1alpha1.StartRequest) (*v1alpha1.StartResponse, error) {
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
	case c.Kind == kindSandbox && c.FromTemplate != nil && c.FromTemplate.Pooled:
		poolFromTemplate(c)
	case c.Kind == kindSandbox:
		if err := s.bootOrRestore(ctx, c); err != nil {
			return nil, err
		}
		if c.FromSuspend && c.FromTemplate == nil {
			// The Suspender's next pass takes the Sandbox's annotation and pin
			// off and hands the snapshot to the sandbox.
			if err := s.restoredSuspend(c); err != nil {
				return nil, err
			}
		}
		s.watch(c.ID)
	default:
		if err := s.startContainer(ctx, c); err != nil {
			return nil, err
		}
		s.relayEntrypoint(c.ID)
		s.sweepLater(c.SandboxID)
	}
	p.Status = statusRunning
	if err := s.save(); err != nil {
		return nil, err
	}
	return &v1alpha1.StartResponse{Pid: p.PID}, nil
}

// startContainer starts a created container's process in its Pod's VM outside
// s.mu, which the caller holds and holds again on return. A container that
// adopted one a restored VM runs is started only when the Machine holds it
// created: a running one is answered running, and one that exited is answered
// started and then exited (ADR 0193 item 1.5). A Kill of the container
// meanwhile is answered first: what started for it is stopped and the Start is
// refused.
func (s *Shim) startContainer(ctx context.Context, c *container) error {
	sandbox := s.recs.Containers[c.SandboxID]
	if sandbox != nil && sandbox.FromTemplate != nil && sandbox.FromTemplate.Pooled && sandbox.Disk != nil {
		return nil
	}
	if sandbox == nil || sandbox.Proc.Status != statusRunning {
		return status.Errorf(codes.FailedPrecondition, "the VM of sandbox %q is not running", c.SandboxID)
	}
	runtime, machineID, name, adopted := s.runtimes[c.Handler], sandbox.MachineID, c.Name, c.Name != c.ID
	k := procKey{c.ID, ""}
	s.busy[k] = "starting"
	s.mu.Unlock()
	var err error
	start := true
	if adopted {
		start = false
		var resp *v1alpha2.InspectMachineResponse
		if resp, err = runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: machineID}); err == nil {
			for _, held := range resp.GetMachine().GetContainers() {
				start = start || held.GetName() == name && held.GetState() == v1alpha2.ContainerState_CONTAINER_STATE_CREATED
			}
		}
	}
	if err == nil && start {
		_, err = runtime.StartContainer(ctx, &v1alpha2.StartContainerRequest{MachineId: machineID, Name: name})
	}
	s.mu.Lock()
	delete(s.busy, k)
	if err != nil {
		return runtimeError("start container "+name+" in machine "+machineID, err)
	}
	if s.recs.Containers[c.ID] == c && c.Proc.Status == statusCreated {
		return nil
	}
	s.wg.Go(func() {
		if _, err := runtime.StopContainer(s.ctx, &v1alpha2.StopContainerRequest{MachineId: machineID, Name: name, Signal: sigKill, GracePeriod: durationpb.New(0)}); err != nil {
			s.log.Warn("stop a container ended while it started", "machine", machineID, "container", name, "error", err)
		}
	})
	return status.Errorf(codes.FailedPrecondition, "container %q ended while it started", c.ID)
}

// bootOrRestore starts a created sandbox's VM, restoring it from the template
// snapshot or the snapshot its record names, or booting it, outside s.mu,
// which the caller holds and holds again on return: a restore takes as long as
// its memory does, and no other call waits on it. A Kill of the sandbox
// meanwhile is answered first; the VM started for it is stopped and the Start
// is refused. A Delete of the sandbox is refused until the start returns.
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
		if !c.FromSuspend {
			// Another computer than the one of the snapshot, which goes on.
			restore.Hostname = hostnameOf(c.Pod.Name)
		}
	}
	k := procKey{c.ID, ""}
	s.busy[k] = "starting"
	of, template, claims, suspended := c.Pod, c.FromTemplate, slices.Clone(c.Claims), c.FromSuspend
	s.mu.Unlock()
	var err error
	if restore != nil {
		restore.Restoring = c.MachineID
		_, err = s.restoreFrom(ctx, runtime, *restore, c.Handler, c.CgroupPath, claims)
		if stale, ok := v1alpha2.StaleVolume(err); ok && suspended {
			restore, err = nil, s.bootInstead(ctx, c, stale, err)
		} else if err != nil {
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
	switch {
	case template != nil:
		s.logTemplateRestore(of, *template)
	case restore != nil:
		s.log.Info("restored a Sandbox's VM from a snapshot", "snapshot", restore.Snapshot.ID, "namespace", of.Namespace, "sandbox", of.Name)
	default:
		s.log.Info("booted a Sandbox's VM cold", "namespace", of.Namespace, "sandbox", of.Name)
	}
	if s.recs.Containers[c.ID] == c && c.Proc.Status == statusCreated {
		return nil
	}
	s.wg.Go(func() {
		if _, err := runtime.StopMachine(s.ctx, &v1alpha2.StopMachineRequest{MachineId: c.MachineID, GracePeriod: s.stopGraceOf(s.ctx, runtime, c.MachineID, sigKill, len(claims) > 0)}); err != nil {
			s.log.Warn("stop the machine of a sandbox ended while it started", "machine", c.MachineID, "error", err)
		}
	})
	return status.Errorf(codes.FailedPrecondition, "sandbox %q ended while it started", c.ID)
}

// endVM ends what a sandbox being deleted holds on micad, its VM and its
// snapshots, outside s.mu, which the caller holds and holds again on return,
// so no other call waits on micad's answers. The sandbox is busy meanwhile,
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

// wakeFor wakes the VM of the running sandbox id that sleeps under its Pod,
// which the shim API answers as running (ADR 0118 item 2). It takes s.mu
// only to read the records, since a wake from the node's disk writes them; an
// id that is not a running sandbox's is left to the caller's checks.
func (s *Shim) wakeFor(ctx context.Context, sandboxID string) error {
	s.mu.Lock()
	c, ok := s.recs.Containers[sandboxID]
	if !ok || c.Kind != kindSandbox || c.Proc.Status != statusRunning {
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

// startExec starts a registered exec in its container outside s.mu, which the
// caller holds and holds again on return, so no other call waits on micad's
// answer. A Kill of the exec meanwhile is answered first: the command started
// for it is killed and the Start is refused. A second Start or a Delete of the
// exec is refused until the start returns.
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
	sandbox := s.recs.Containers[c.SandboxID]
	if sandbox == nil {
		return status.Errorf(codes.FailedPrecondition, "sandbox %q is not held", c.SandboxID)
	}
	// The runtime's exec id is new for each start, so an exec id containerd
	// uses again after a delete is a new command on micad too.
	p.RuntimeExecID = fmt.Sprintf("%s-%d", execID, p.PID)
	req := &v1alpha2.ExecRequest{
		ExecId:     p.RuntimeExecID,
		RequestId:  p.RuntimeExecID,
		MachineId:  sandbox.MachineID,
		Container:  c.Name,
		Command:    proc.Args,
		Env:        env,
		WorkingDir: proc.Cwd,
		User:       proc.user(),
		// containerd copies the container's into each exec's process.
		AdditionalGids: proc.User.AdditionalGids,
		Stdin:          p.Stdio.Stdin != "",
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
	if req.HoldOutput, err = holdsOutput(ctx, runtime); err == nil {
		_, err = runtime.Exec(ctx, req)
	}
	s.mu.Lock()
	delete(s.busy, k)
	if err != nil {
		return runtimeError("exec in container "+c.Name+" of machine "+req.GetMachineId(), err)
	}
	if s.recs.Containers[c.ID] == c && c.Proc.Status == statusRunning && c.Execs[execID] == p && p.Status == statusCreated {
		s.relay(c.ID, execID, false)
		return nil
	}
	s.wg.Go(func() {
		_, err := runtime.SignalExec(s.ctx, &v1alpha2.SignalExecRequest{MachineId: req.GetMachineId(), Container: req.GetContainer(), ExecId: req.GetExecId(), Signal: sigKill})
		if err != nil && v1alpha2.KindOf(err) != v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND {
			s.log.Warn("kill an exec ended while it started", "machine", req.GetMachineId(), "exec", req.GetExecId(), "error", err)
		}
	})
	return status.Errorf(codes.FailedPrecondition, "process %q of container %q ended while it started", execID, c.ID)
}

// Exec registers a process to run in a running container.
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

// Kill delivers a signal: a created process ends with 128 plus it, a
// sandbox's VM or a container's process is stopped, an exec is signalled in
// its container.
func (s *Shim) Kill(ctx context.Context, req *v1alpha1.KillRequest) (*v1alpha1.KillResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, invalid(err)
	}
	// A Suspended Sandbox's VM is written to its snapshot before anything of
	// it stops, outside the records' lock, which the snapshot takes (ADR 0187).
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
	if sandbox := s.recs.Containers[c.SandboxID]; c.Kind == kindContainer && req.GetExecId() == "" && sandbox != nil {
		sandbox.Stopping = true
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
	// go, so no other call waits on micad's answers.
	for _, signal := range signals {
		err = errors.Join(err, signal(ctx))
	}
	if err != nil {
		return nil, err
	}
	return &v1alpha1.KillResponse{}, nil
}

// kill delivers signal to one process, and answers the call that signals a
// running exec in its container, for the caller to make once it lets go of
// s.mu. A running container's process or sandbox's VM is stopped beside the
// call. The caller holds s.mu and saves.
func (s *Shim) kill(c *container, execID string, p *process, signal uint32) func(context.Context) error {
	sandbox := c
	if c.Kind == kindContainer {
		sandbox = s.recs.Containers[c.SandboxID]
	}
	switch {
	case p.Status == statusStopped:
		return nil
	case p.Status == statusCreated || sandbox == nil:
		s.stop(c.ID, execID, p, signalExitOffset+signal)
		return nil
	case execID != "":
		runtime, req := s.runtimes[c.Handler], &v1alpha2.SignalExecRequest{MachineId: sandbox.MachineID, Container: c.Name, ExecId: p.RuntimeExecID, Signal: int32(signal)}
		return func(ctx context.Context) error {
			_, err := runtime.SignalExec(ctx, req)
			if err != nil && v1alpha2.KindOf(err) != v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND {
				return runtimeError("signal exec "+req.GetExecId(), err)
			}
			return nil
		}
	}
	p.Signalled = signal
	if sandbox.Disk != nil || sandbox.Suspended {
		// A VM on the node's disk, or one ended at its suspend, has no VMM to
		// stop: the process ends here, and Delete removes what is left of it.
		if c.Kind == kindSandbox {
			s.endContainersOf(c.ID, exitSandboxStopped)
		}
		s.stop(c.ID, "", p, signalExitOffset+signal)
		return nil
	}
	if c.Kind == kindContainer {
		// The grace is the kubelet's to keep (ADR 0245). A signal other than
		// SIGKILL is only delivered: a Stop container holds the Machine until
		// the process ends, and the Pod's other containers would get theirs
		// after it.
		runtime := s.runtimes[c.Handler]
		s.wg.Go(func() {
			if signal != sigKill {
				s.signalEntrypoint(runtime, sandbox.MachineID, c.Name, signal)
				return
			}
			s.stopContainer(c.ID, sandbox.MachineID, c.Name)
		})
		return nil
	}
	// The stop runs beside the call: a graceful one takes as long as the
	// guest needs, and Wait answers once it ends.
	runtime, machineID, claims := s.runtimes[c.Handler], c.MachineID, len(c.Claims) > 0
	s.wg.Go(func() {
		_, err := runtime.StopMachine(s.ctx, &v1alpha2.StopMachineRequest{MachineId: machineID, GracePeriod: s.stopGraceOf(s.ctx, runtime, machineID, signal, claims)})
		if err != nil {
			s.log.Warn("stop machine", "machine", c.MachineID, "signal", signal, "error", err)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if cur, ok := s.recs.Containers[c.ID]; ok {
			s.endContainersOf(c.ID, exitSandboxStopped)
			s.stop(c.ID, "", cur.Proc, signalExitOffset+signal)
			if err := s.save(); err != nil {
				s.log.Warn("save records", "error", err)
			}
		}
	})
	return nil
}

// endContainersOf records the end with exitStatus of each running container of
// a sandbox. The caller holds s.mu and saves.
func (s *Shim) endContainersOf(sandboxID string, exitStatus uint32) {
	for _, ctr := range s.recs.containersOf(sandboxID) {
		if ctr.Proc.Status == statusRunning {
			s.stop(ctr.ID, "", ctr.Proc, exitStatus)
		}
	}
}

// signalEntrypoint sends signal to a container's process. One that has ended
// takes none. It runs on the shim's context: a signal the kubelet asked for is
// sent though the kubelet's call has ended, as after a suspend's snapshot.
func (s *Shim) signalEntrypoint(runtime v1alpha2.RuntimeServiceClient, machineID, name string, signal uint32) {
	_, err := runtime.SignalExec(s.ctx, &v1alpha2.SignalExecRequest{MachineId: machineID, Container: name, ExecId: entrypointExec, Signal: int32(cmp.Or(signal, sigTerm))})
	switch v1alpha2.KindOf(err) {
	case v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED:
		return
	}
	if err != nil {
		s.log.Warn("signal container", "machine", machineID, "container", name, "signal", signal, "error", err)
	}
}

// stopContainer kills every process of a container in its Machine and records the end of every container the Machine then reports ended.
func (s *Shim) stopContainer(id, machineID, name string) {
	s.mu.Lock()
	c, ok := s.recs.Containers[id]
	if !ok {
		s.mu.Unlock()
		return
	}
	runtime, sandboxID := s.runtimes[c.Handler], c.SandboxID
	s.mu.Unlock()
	resp, err := runtime.StopContainer(s.ctx, &v1alpha2.StopContainerRequest{MachineId: machineID, Name: name, Signal: sigKill, GracePeriod: durationpb.New(0)})
	if err != nil {
		s.log.Warn("stop container", "machine", machineID, "container", name, "error", err)
		return
	}
	s.settle(sandboxID, machineID, resp.GetMachine())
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
// exec processes and its container in the VM, and a sandbox, with its VM, only
// once no container names it.
func (s *Shim) Delete(ctx context.Context, req *v1alpha1.DeleteRequest) (*v1alpha1.DeleteResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, invalid(err)
	}
	if req.GetExecId() == "" {
		if err := s.awaitExecs(ctx, req.GetContainerId()); err != nil {
			return nil, err
		}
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
	switch c.Kind {
	case kindSandbox:
		if err := s.endVM(ctx, c); err != nil {
			return nil, err
		}
	case kindContainer:
		if err := s.endContainer(ctx, c); err != nil {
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

// awaitExecs waits until each running exec of a container whose process has
// ended is recorded ended, which endExecs sees to once its relay stops
// advancing, so a Delete of the container is not refused for one.
func (s *Shim) awaitExecs(ctx context.Context, containerID string) error {
	var running []chan struct{}
	s.mu.Lock()
	if c, ok := s.recs.Containers[containerID]; ok && c.Proc.Status == statusStopped {
		for id, p := range c.Execs {
			if p.Status == statusRunning {
				running = append(running, s.done[procKey{c.ID, id}])
			}
		}
	}
	s.mu.Unlock()
	for _, done := range running {
		select {
		case <-done:
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		}
	}
	return nil
}

// endContainer deletes a container being deleted from its Pod's Machine,
// outside s.mu, which the caller holds and holds again on return. A VM that
// sleeps on the node's disk or has ended holds no container to delete.
func (s *Shim) endContainer(ctx context.Context, c *container) error {
	sandbox := s.recs.Containers[c.SandboxID]
	if sandbox == nil || sandbox.Disk != nil || sandbox.Suspended || sandbox.Proc.Status != statusRunning {
		return nil
	}
	k := procKey{c.ID, ""}
	s.busy[k] = "being deleted"
	runtime, machineID, name := s.runtimes[c.Handler], sandbox.MachineID, c.Name
	s.mu.Unlock()
	err := s.deleteMachineContainer(ctx, runtime, machineID, name)
	s.mu.Lock()
	delete(s.busy, k)
	return err
}

// deleteMachineContainer deletes a container of a Machine, which is then no
// more held; a container or Machine it does not hold is left.
func (s *Shim) deleteMachineContainer(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, machineID, name string) error {
	_, err := runtime.DeleteContainer(ctx, &v1alpha2.DeleteContainerRequest{MachineId: machineID, Name: name})
	if err != nil && v1alpha2.KindOf(err) != v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND {
		return runtimeError("delete container "+name+" of machine "+machineID, err)
	}
	return nil
}
