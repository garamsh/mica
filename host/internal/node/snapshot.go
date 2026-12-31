package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// ErrSnapshotNotFound is a SandboxSnapshot the API server does not hold.
var ErrSnapshotNotFound = errors.New("the SandboxSnapshot is not found")

// ErrSnapshotConflict is a write the API server refused because the
// SandboxSnapshot changed since it was read.
var ErrSnapshotConflict = errors.New("the SandboxSnapshot changed since it was read")

// SnapshotResources reads and writes SandboxSnapshots as the node agent's
// own ServiceAccount (ADR 0169 item 2). Each write is made against the
// resource version of the object it is given, and answers the new one.
type SnapshotResources interface {
	// SandboxSnapshots lists the SandboxSnapshots of every namespace.
	SandboxSnapshots(ctx context.Context) ([]workspaceapi.SandboxSnapshot, error)
	// SandboxSnapshot reads one, or answers ErrSnapshotNotFound.
	SandboxSnapshot(ctx context.Context, namespace, name string) (workspaceapi.SandboxSnapshot, error)
	// SetSnapshotFinalizers replaces the finalizers of snap.
	SetSnapshotFinalizers(ctx context.Context, snap *workspaceapi.SandboxSnapshot, finalizers []string) (string, error)
	// SetSnapshotStatus replaces the status of snap with snap.Status.
	SetSnapshotStatus(ctx context.Context, snap *workspaceapi.SandboxSnapshot) (string, error)
}

// DefaultSnapshotInterval is how often the Snapshotter looks at the
// cluster's SandboxSnapshots.
const DefaultSnapshotInterval = 2 * time.Second

// Snapshotter takes, for each SandboxSnapshot of a Sandbox whose VM this
// node runs, a snapshot of that VM on the node's micad and writes where it is
// in the status; deletes the snapshot of each SandboxSnapshot being deleted
// whose snapshot this node holds, before it lets the SandboxSnapshot go; and
// answers which snapshot a new Sandbox's VM is restored from (ADR 0118 item
// 8, ADR 0169).
type Snapshotter struct {
	shim      *Shim
	snapshots SnapshotResources
	sandboxes SandboxWriter
	pods      PodReader
	node      string
	interval  time.Duration
	log       *slog.Logger
	now       func() time.Time
	// works are by the SandboxSnapshot's namespace/name.
	works apart[string]
}

// NewSnapshotter answers the Snapshotter of shim's VMs on the node named
// node, and has shim restore a Sandbox's VM from the snapshot its
// annotation names. interval zero is DefaultSnapshotInterval.
func NewSnapshotter(shim *Shim, snapshots SnapshotResources, sandboxes SandboxWriter, pods PodReader, node string, interval time.Duration, log *slog.Logger) *Snapshotter {
	if interval == 0 {
		interval = DefaultSnapshotInterval
	}
	s := &Snapshotter{shim: shim, snapshots: snapshots, sandboxes: sandboxes, pods: pods, node: node, interval: interval, log: log, now: time.Now}
	shim.mu.Lock()
	shim.restores = s
	shim.mu.Unlock()
	return s
}

// Run looks every interval until ctx ends, then waits for the snapshots it
// started.
func (s *Snapshotter) Run(ctx context.Context) {
	defer s.works.wait()
	t := time.NewTicker(s.interval)
	defer t.Stop()
	for {
		if err := s.look(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("SandboxSnapshot pass", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// look starts the taking of each SandboxSnapshot this node has to take and the
// release of each one being deleted whose snapshot this node holds. One that
// failed is looked at again on the next look.
func (s *Snapshotter) look(ctx context.Context) error {
	all, err := s.snapshots.SandboxSnapshots(ctx)
	if err != nil {
		return fmt.Errorf("list SandboxSnapshots: %w", err)
	}
	for i := range all {
		snap := &all[i]
		s.works.start(snap.Namespace+"/"+snap.Name, func() {
			err := s.settle(ctx, snap)
			if err != nil && !errors.Is(err, ErrSnapshotConflict) && !errors.Is(err, ErrSnapshotNotFound) && ctx.Err() == nil {
				s.log.Warn("settle a SandboxSnapshot", "namespace", snap.Namespace, "name", snap.Name, "error", err)
			}
		})
	}
	return nil
}

// settle takes or releases snap as its object calls for.
func (s *Snapshotter) settle(ctx context.Context, snap *workspaceapi.SandboxSnapshot) error {
	switch {
	case snap.DeletionTimestamp != nil:
		if snap.HasFinalizer() {
			return s.release(ctx, snap)
		}
	case meta.FindStatusCondition(snap.Status.Conditions, workspaceapi.ConditionReady) == nil:
		return s.take(ctx, snap)
	}
	return nil
}

// snapshotIDOf is the identifier of a SandboxSnapshot's snapshot on micad,
// made of its uid, so a pass that repeats a lost attempt names the same.
func snapshotIDOf(snap *workspaceapi.SandboxSnapshot) string {
	return "sandbox-snapshot-" + string(snap.UID)
}

// take snapshots the VM of snap's Sandbox when this node runs it: it holds
// snap by the finalizer and names this node in its status before the
// snapshot is asked, so a deletion that comes later deletes it here.
func (s *Snapshotter) take(ctx context.Context, snap *workspaceapi.SandboxSnapshot) error {
	if snap.Status.Node != "" && snap.Status.Node != s.node {
		return nil
	}
	sandbox := nodeapi.Sandbox{Namespace: snap.Namespace, Name: snap.Spec.SandboxName}
	handler, held, running := s.shim.sandboxVM(sandbox)
	if !held {
		if snap.Status.Node == s.node {
			return s.fail(ctx, snap, workspaceapi.ReasonVMNotRunning, "the Sandbox's Pod no longer runs on node "+s.node)
		}
		return nil
	}
	if snap.Status.Node == "" {
		if refused, err := s.devices(ctx, sandbox); err != nil {
			return err
		} else if refused != "" {
			snap.Status.Node, snap.Status.Handler = s.node, handler
			return s.fail(ctx, snap, workspaceapi.ReasonDeviceAttached, refused)
		}
		if claims := s.shim.claimsOf(sandbox); len(claims) > 0 {
			snap.Status.Node, snap.Status.Handler = s.node, handler
			return s.fail(ctx, snap, workspaceapi.ReasonClaimMounted, fmt.Sprintf("the Pod mounts a claim in its volume %q, which a VM restored from the snapshot would write to beside this one", claims[0].Volume))
		}
		if !snap.HasFinalizer() {
			rv, err := s.snapshots.SetSnapshotFinalizers(ctx, snap, append(slices.Clone(snap.Finalizers), workspaceapi.SnapshotFinalizer))
			if err != nil {
				return err
			}
			snap.ResourceVersion = rv
		}
		snap.Status.Node, snap.Status.Handler, snap.Status.SnapshotID = s.node, handler, snapshotIDOf(snap)
		rv, err := s.snapshots.SetSnapshotStatus(ctx, snap)
		if err != nil {
			return err
		}
		snap.ResourceVersion = rv
	}
	if !running {
		return s.fail(ctx, snap, workspaceapi.ReasonVMNotRunning, "the Sandbox's VM is not running")
	}
	obj, err := s.sandboxes.Sandbox(ctx, sandbox)
	if err != nil {
		return fmt.Errorf("read the Sandbox: %w", err)
	}
	if workspaceapi.EngineInside(obj.Annotations) {
		return s.fail(ctx, snap, workspaceapi.ReasonEngineInside, "the Sandbox has an engine in it by its annotation "+workspaceapi.AnnotationEngineInside+", and what a person signed in to there is not copied")
	}
	runtime, ok := s.shim.runtimes[snap.Status.Handler]
	if !ok {
		return fmt.Errorf("its snapshot is on handler %q, which this node does not serve", snap.Status.Handler)
	}
	digest, err := s.shim.snapshotSandbox(ctx, sandbox, snap.Status.SnapshotID)
	switch {
	case v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT:
		// A pass the status did not record took it: its digest is micad's.
		digest, err = "", nil
	case errors.Is(err, errNotAwake), errors.Is(err, errNotHeld):
		return s.fail(ctx, snap, workspaceapi.ReasonVMNotRunning, err.Error())
	case err != nil:
		if status.Code(err) == codes.Unavailable || status.Code(err) == codes.DeadlineExceeded {
			return err
		}
		return s.fail(ctx, snap, workspaceapi.ReasonSnapshotFailed, status.Convert(err).Message())
	}
	held1, err := heldSnapshot(ctx, runtime, snap.Status.SnapshotID)
	if err != nil {
		return err
	}
	if held1 == nil || (digest != "" && held1.GetDigest() != digest) {
		return s.fail(ctx, snap, workspaceapi.ReasonSnapshotFailed, "micad does not list the snapshot it took")
	}
	snap.Status.Digest = held1.GetDigest()
	snap.Status.ImageDigest = held1.GetImageDigest()
	snap.Status.Images = s.shim.podImages(sandbox)
	if declared := s.shim.declarationFor(sandbox); declared != nil && !declared.LimitsUnknown {
		snap.Status.Limits = &declared.Limits
	}
	snap.Status.SizeBytes = int64(min(held1.GetSizeBytes(), uint64(1<<63-1)))
	taken := metav1.NewTime(s.now())
	if held1.GetCreatedAt() != nil {
		taken = metav1.NewTime(held1.GetCreatedAt().AsTime())
	}
	snap.Status.TakenAt = &taken
	meta.SetStatusCondition(&snap.Status.Conditions, metav1.Condition{
		Type: workspaceapi.ConditionReady, Status: metav1.ConditionTrue, Reason: workspaceapi.ReasonTaken,
		Message: "stored on node " + s.node, ObservedGeneration: snap.Generation,
	})
	_, err = s.snapshots.SetSnapshotStatus(ctx, snap)
	return err
}

// fail records why snap's snapshot was not taken, which is not tried again.
func (s *Snapshotter) fail(ctx context.Context, snap *workspaceapi.SandboxSnapshot, reason, message string) error {
	meta.SetStatusCondition(&snap.Status.Conditions, metav1.Condition{
		Type: workspaceapi.ConditionReady, Status: metav1.ConditionFalse, Reason: reason,
		Message: message, ObservedGeneration: snap.Generation,
	})
	_, err := s.snapshots.SetSnapshotStatus(ctx, snap)
	return err
}

// release deletes the snapshot a SandboxSnapshot being deleted names on
// this node's micad, blobs and all, and only then takes its finalizer off. A
// SandboxSnapshot no node took holds nothing, and any node lets it go. One
// taken on another node is left to that node, or, once the cluster no longer
// holds that node, to mica-controller (ADR 0191); a node
// registered again under that name before it was let go, its micad still
// holding the snapshot, has its Reclaimer delete it once no SandboxSnapshot
// of its uid is left (ADR 0176). Only the snapshot of its own uid is
// deleted: a status naming another, which may be another namespace's, has
// its own deleted by identifier alone.
func (s *Snapshotter) release(ctx context.Context, snap *workspaceapi.SandboxSnapshot) error {
	if snap.Status.Node != "" && snap.Status.Node != s.node {
		return nil
	}
	if snap.Status.SnapshotID != "" {
		runtime, ok := s.shim.runtimes[snap.Status.Handler]
		if !ok {
			return fmt.Errorf("its snapshot is on handler %q, which this node does not serve", snap.Status.Handler)
		}
		id, digest := snapshotIDOf(snap), snap.Status.Digest
		if snap.Status.SnapshotID != id {
			s.log.Warn("a SandboxSnapshot's status names a snapshot not its own; deleting only its own", "namespace", snap.Namespace, "name", snap.Name, "named", snap.Status.SnapshotID, "own", id)
			digest = ""
		}
		_, err := runtime.DeleteSnapshot(ctx, &v1alpha2.DeleteSnapshotRequest{SnapshotId: id, SnapshotDigest: digest})
		if err != nil && v1alpha2.KindOf(err) != v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND {
			return runtimeError("delete snapshot "+id, err)
		}
	}
	return s.letGo(ctx, snap)
}

// letGo takes the node agent's finalizer off snap.
func (s *Snapshotter) letGo(ctx context.Context, snap *workspaceapi.SandboxSnapshot) error {
	finalizers := slices.DeleteFunc(slices.Clone(snap.Finalizers), func(f string) bool { return f == workspaceapi.SnapshotFinalizer })
	_, err := s.snapshots.SetSnapshotFinalizers(ctx, snap, finalizers)
	return err
}

// devices answers, when a Sandbox's Pod asks for a device, which is passed
// to its VM by VFIO and so has no snapshot (ADR 0118 item 14), the refusal
// naming the device; empty when it asks for none.
func (s *Snapshotter) devices(ctx context.Context, sandbox nodeapi.Sandbox) (string, error) {
	if s.pods == nil {
		return "", errors.New("the node agent reaches no API server to read the Pod")
	}
	pod, err := s.pods.Pod(ctx, sandbox.Namespace, sandbox.Name)
	if err != nil {
		return "", fmt.Errorf("read the Pod: %w", err)
	}
	return deviceRefusal(pod.Spec), nil
}

// deviceRefusal names each device a Pod spec asks for: an extended resource
// a device plugin serves, or a dynamic resource claim.
func deviceRefusal(spec corev1.PodSpec) string {
	var named []string
	for _, c := range slices.Concat(spec.InitContainers, spec.Containers) {
		for _, list := range []corev1.ResourceList{c.Resources.Limits, c.Resources.Requests} {
			for name := range list {
				if isDevice(name) && !slices.Contains(named, string(name)) {
					named = append(named, string(name))
				}
			}
		}
	}
	for _, claim := range spec.ResourceClaims {
		named = append(named, "resource claim "+claim.Name)
	}
	if len(named) == 0 {
		return ""
	}
	slices.Sort(named)
	return "the Pod asks for devices, which have no snapshot: " + strings.Join(named, ", ")
}

// isDevice answers whether a resource is a device rather than CPU, memory,
// storage or huge pages.
func isDevice(name corev1.ResourceName) bool {
	switch name {
	case corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourceEphemeralStorage, corev1.ResourceStorage:
		return false
	}
	return !strings.HasPrefix(string(name), corev1.ResourceHugePagesPrefix)
}

// heldSnapshot answers the snapshot micad lists by id, or nil.
func heldSnapshot(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, id string) (*v1alpha2.Snapshot, error) {
	resp, err := runtime.ListSnapshots(ctx, &v1alpha2.ListSnapshotsRequest{})
	if err != nil {
		return nil, runtimeError("list snapshots", err)
	}
	for _, snap := range resp.GetSnapshots() {
		if snap.GetId() == id {
			return snap, nil
		}
	}
	return nil, nil
}

// snapshotToRestore answers the snapshot the Sandbox of a new Pod is
// restored from, by the SandboxSnapshot its annotation names in its own
// namespace, or nil when it names none. A SandboxSnapshot that is not ready,
// names a snapshot not of its own uid, is held on another node or handler,
// or is of another image or other limits is refused as a failed precondition, and an API
// server that cannot be read as unavailable, so the kubelet tries again.
func (s *Snapshotter) snapshotToRestore(ctx context.Context, sandbox nodeapi.Sandbox, handler string, images map[string]string, declared *declaration) (*snapshotRef, error) {
	obj, err := s.sandboxes.Sandbox(ctx, sandbox)
	if errors.Is(err, ErrSandboxNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "read the Sandbox %s/%s: %v", sandbox.Namespace, sandbox.Name, err)
	}
	name, ok := obj.Annotations[workspaceapi.AnnotationFromSnapshot]
	if !ok {
		return nil, nil
	}
	if msgs := validation.IsDNS1123Subdomain(name); len(msgs) > 0 {
		return nil, status.Errorf(codes.FailedPrecondition, "the annotation %s is %q, which is not the name of a SandboxSnapshot of the Sandbox's own namespace: %s", workspaceapi.AnnotationFromSnapshot, name, strings.Join(msgs, "; "))
	}
	snap, err := s.snapshots.SandboxSnapshot(ctx, sandbox.Namespace, name)
	if errors.Is(err, ErrSnapshotNotFound) {
		return nil, status.Errorf(codes.FailedPrecondition, "SandboxSnapshot %s/%s is not found", sandbox.Namespace, name)
	}
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "read SandboxSnapshot %s/%s: %v", sandbox.Namespace, name, err)
	}
	switch {
	case snap.DeletionTimestamp != nil:
		return nil, status.Errorf(codes.FailedPrecondition, "SandboxSnapshot %s/%s is being deleted", sandbox.Namespace, name)
	case !snap.Ready():
		return nil, status.Errorf(codes.FailedPrecondition, "SandboxSnapshot %s/%s is not ready", sandbox.Namespace, name)
	case snap.Status.SnapshotID != snapshotIDOf(&snap):
		return nil, status.Errorf(codes.FailedPrecondition, "SandboxSnapshot %s/%s names snapshot %s, not its own %s", sandbox.Namespace, name, snap.Status.SnapshotID, snapshotIDOf(&snap))
	case snap.Status.Node != s.node:
		return nil, status.Errorf(codes.FailedPrecondition, "SandboxSnapshot %s/%s is stored on node %s, not %s", sandbox.Namespace, name, snap.Status.Node, s.node)
	case snap.Status.Handler != handler:
		return nil, status.Errorf(codes.FailedPrecondition, "SandboxSnapshot %s/%s is of runtime handler %s, the Pod of %s", sandbox.Namespace, name, snap.Status.Handler, handler)
	}
	if why := imagesMismatch(snap.Status.Images, snap.Status.ImageDigest, images); why != "" {
		return nil, status.Errorf(codes.FailedPrecondition, "SandboxSnapshot %s/%s does not match the Pod's images: %s", sandbox.Namespace, name, why)
	}
	if snap.Status.Limits != nil && declared != nil {
		if why := limitsMismatch(*snap.Status.Limits, declared.Limits); len(why) > 0 {
			return nil, status.Errorf(codes.FailedPrecondition, "SandboxSnapshot %s/%s does not match the Pod's limits: %s", sandbox.Namespace, name, strings.Join(why, "; "))
		}
	}
	if declared != nil && snap.Status.Limits == nil {
		declared.LimitsUnknown = true
	}
	return &snapshotRef{ID: snap.Status.SnapshotID, Digest: snap.Status.Digest}, nil
}

// restoreSource answers the snapshot a new Pod's VM is restored from.
type restoreSource interface {
	snapshotToRestore(ctx context.Context, sandbox nodeapi.Sandbox, handler string, images map[string]string, declared *declaration) (*snapshotRef, error)
}

// errNotHeld is a Sandbox whose Pod's VM this node does not run.
var errNotHeld = errors.New("the node runs no VM of the Sandbox")

// sandboxVM answers the handler of the VM of the Pod a Sandbox runs as,
// whether this node holds that Pod's container, and whether it runs.
func (s *Shim) sandboxVM(sandbox nodeapi.Sandbox) (handler string, held, running bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.recs.byPod(sandbox.Namespace, sandbox.Name)
	if c == nil {
		return "", false, false
	}
	return c.Handler, true, c.Proc.Status == statusRunning
}

// snapshotSandbox snapshots the VM of the Pod a Sandbox runs as into the
// snapshot id and answers its digest. A VM asleep on the node's disk is
// woken first, since its Machine is ended; a VM paused in memory stays
// paused, and one with claims is left paused, also when the snapshot failed.
// The VM is held in use and turning meanwhile, so it is neither
// paused nor moved to the disk under the snapshot.
func (s *Shim) snapshotSandbox(ctx context.Context, sandbox nodeapi.Sandbox, id string) (string, error) {
	target, _ := s.vmOf(sandbox)
	if target == nil {
		return "", errNotHeld
	}
	defer s.sleep.use(target.key)()
	unlock := s.sleep.turning(target.key)
	_, onDisk := s.onDisk(target)
	unlock()
	if onDisk {
		if _, err := wakeVM(ctx, target); err != nil {
			return "", err
		}
	}
	defer s.sleep.turning(target.key)()
	if _, onDisk := s.onDisk(target); onDisk {
		return "", fmt.Errorf("%w: it went back to the node's disk", errNotAwake)
	}
	if err := s.pauseForSnapshot(ctx, target); err != nil {
		return "", err
	}
	resp, err := target.runtime.SnapshotMachine(ctx, &v1alpha2.SnapshotMachineRequest{SnapshotId: id, RequestId: attemptID("snapshot-" + id), MachineId: target.machineID})
	if err != nil {
		return "", err
	}
	return resp.GetDigest(), nil
}
