package node

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/workspaceapi"
	"github.com/garamsh/mica/lib/workspaceapi/suspendpin"
)

// SuspendResources are what the Suspender reads and writes on the cluster as
// the node agent's own ServiceAccount: a Sandbox, its annotations, the
// required node affinity of its podTemplate, and its events.
type SuspendResources interface {
	SandboxWriter
	// SetNodeSelectorTerms replaces the required node affinity terms of the
	// Sandbox's podTemplate, removing the requirement when terms is empty.
	SetNodeSelectorTerms(ctx context.Context, ref nodeapi.Sandbox, resourceVersion string, terms []corev1.NodeSelectorTerm) (string, error)
	// RecordSandboxEvent records an event on the Sandbox.
	RecordSandboxEvent(ctx context.Context, ref nodeapi.Sandbox, uid, reason, message string, warning bool) error
	// RecordPodEvent records an event on the Pod of namespace, name and uid.
	RecordPodEvent(ctx context.Context, namespace, name, uid, reason, message string, warning bool) error
}

// The reasons of the events the Suspender records on a Sandbox.
const (
	ReasonSuspendSnapshotTaken    = "SuspendSnapshotTaken"
	ReasonSuspendSnapshotFailed   = "SuspendSnapshotFailed"
	ReasonSuspendMemoryNotKept    = "SuspendMemoryNotKept"
	ReasonSuspendSnapshotRestored = "SuspendSnapshotRestored"
	// ReasonSuspendSnapshotDiscarded is the reason of the event on a Pod that
	// booted because the snapshot its Sandbox names does not match it.
	ReasonSuspendSnapshotDiscarded = "SuspendSnapshotDiscarded"
)

// DefaultSuspendInterval is how often the Suspender looks at the snapshots of
// the Suspended Sandboxes it holds.
const DefaultSuspendInterval = 2 * time.Second

// DefaultSuspendKeepGrace is how long after a suspend finished a pass keeps
// its snapshot though the Sandbox read does not yet name it or show it
// Suspended (ADR 0202).
const DefaultSuspendKeepGrace = 5 * time.Minute

// The bound on keeping a VM's memory (ADR 0202): once this many suspends of
// one VM have failed, or its Pod's termination grace period has passed since
// the first did, the Pod ends without its memory.
const (
	maxSuspendAttempts = 3
	// defaultSuspendGrace is the bound when the Pod and its grace period
	// cannot be read, the Kubernetes default.
	defaultSuspendGrace = corev1.DefaultTerminationGracePeriodSeconds * time.Second
)

// suspendTakeTimeout bounds a suspend's snapshot, record and annotation, which
// run on a context of their own: micad finishes a snapshot whose caller has
// gone, so a take the kubelet's deadline cut would leave a snapshot no record
// names a digest of. suspendCleanupTimeout bounds what a failed suspend puts
// right and the event it records.
const (
	suspendTakeTimeout    = 5 * time.Minute
	suspendCleanupTimeout = 30 * time.Second
)

// Suspender keeps the memory of a Sandbox made Suspended (ADR 0118 item 2,
// ADR 0187): before the node agent stops the VM of its Pod, it writes the VM
// to a snapshot on the node's micad, names it in the Sandbox's annotation and
// pins the Sandbox's next Pod to the node; that Pod's VM is restored from the
// snapshot, after which the annotation and the pin are taken off and the
// snapshot deleted.
type Suspender struct {
	shim     *Shim
	api      SuspendResources
	pods     PodReader
	node     string
	interval time.Duration
	// keepGrace is how long after its suspend finished a snapshot is kept
	// while the Sandbox shows no later state (see pass).
	keepGrace time.Duration
	log       *slog.Logger
	now       func() time.Time
	// turns has one lock per Sandbox (see turn).
	mu    sync.Mutex
	turns map[string]*sandboxTurn
}

// sandboxTurn is a Sandbox's lock and how many hold it or wait for it.
type sandboxTurn struct {
	sync.Mutex
	users int
}

// turn runs one Kill's suspend and signal, or a pass's look at the Sandbox, at
// a time, so none sees another's record half written: of two Kills of one
// container, such as the kubelet's TERM and its KILL, the second sees the VM
// signalled. Other Sandboxes go on meanwhile, since a suspend takes as long as
// its VM has data to write out.
func (sp *Suspender) turn(ref nodeapi.Sandbox) (release func()) {
	key := suspendKey(ref)
	sp.mu.Lock()
	t := sp.turns[key]
	if t == nil {
		t = &sandboxTurn{}
		sp.turns[key] = t
	}
	t.users++
	sp.mu.Unlock()
	t.Lock()
	return func() {
		t.Unlock()
		sp.mu.Lock()
		defer sp.mu.Unlock()
		if t.users--; t.users == 0 {
			delete(sp.turns, key)
		}
	}
}

// inTurn says whether a Sandbox's turn is taken.
func (sp *Suspender) inTurn(ref nodeapi.Sandbox) bool {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return sp.turns[suspendKey(ref)] != nil
}

// NewSuspender answers the Suspender of shim's VMs on the node named node and
// has shim's Kill and Create use it. interval zero is
// DefaultSuspendInterval, and keepGrace zero DefaultSuspendKeepGrace.
func NewSuspender(shim *Shim, api SuspendResources, pods PodReader, node string, interval, keepGrace time.Duration, log *slog.Logger) *Suspender {
	if interval == 0 {
		interval = DefaultSuspendInterval
	}
	if keepGrace == 0 {
		keepGrace = DefaultSuspendKeepGrace
	}
	s := &Suspender{shim: shim, api: api, pods: pods, node: node, interval: interval, keepGrace: keepGrace, log: log, now: time.Now, turns: map[string]*sandboxTurn{}}
	shim.mu.Lock()
	shim.suspends = s
	shim.mu.Unlock()
	return s
}

func suspendKey(ref nodeapi.Sandbox) string { return ref.Namespace + "/" + ref.Name }

// suspendSnapshotID is the identifier of the snapshot a container's VM is
// written to when its Sandbox is Suspended.
func suspendSnapshotID(containerID string) string { return "suspend-" + containerID }

// suspendFirst writes the VM of the running sandbox id, or of the container
// id runs in, to its suspend snapshot when the Pod's Sandbox is Suspended,
// before Kill signals anything of it, so every container is in it. An error
// leaves the VM running, so the Pod does not end without its memory. Every
// signal Kill delivers to a container's own process or the sandbox's VM is
// preceded by this. Kill calls the answered release once it has signalled:
// until then no other suspend or pass of the Sandbox runs, so a later Kill sees the VM
// signalled and the snapshot kept.
func (s *Shim) suspendFirst(ctx context.Context, id string) (release func(), err error) {
	s.mu.Lock()
	sp := s.suspends
	c, ok := s.recs.Containers[id]
	if ok && c.Kind == kindContainer {
		c, ok = s.recs.Containers[c.SandboxID]
	}
	var p pod
	var handler, vmID string
	if ok && c.Kind == kindSandbox && c.Proc.Status == statusRunning {
		handler, vmID, p = c.Handler, c.ID, c.Pod
	}
	s.mu.Unlock()
	if sp == nil || p.Namespace == "" || p.Name == "" {
		return func() {}, nil
	}
	ref := nodeapi.Sandbox{Namespace: p.Namespace, Name: p.Name}
	release = sp.turn(ref)
	if err := sp.suspend(ctx, ref, vmID, handler); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// suspendRecord answers a copy of the Sandbox's suspend record, or nil.
func (s *Shim) suspendRecord(ref nodeapi.Sandbox) *suspendSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.recs.Suspended[suspendKey(ref)]
	if !ok {
		return nil
	}
	cp := *rec
	return &cp
}

// stopping says whether a sandbox's VM is stopping or gone: Kill has
// signalled it or one of its containers, it is not running, or it is no
// longer held. A snapshot taken of the VM before is then its last state.
func (s *Shim) stopping(containerID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.recs.Containers[containerID]
	if !ok || c.Stopping || c.Suspended || c.Proc.Signalled != 0 || c.Proc.Status != statusRunning {
		return true
	}
	return slices.ContainsFunc(s.recs.containersOf(containerID), func(ctr *container) bool { return ctr.Proc.Signalled != 0 })
}

// suspend writes the VM of the Pod a Sandbox runs as to a snapshot, records
// it, names it in the Sandbox's annotation and pins the Sandbox's podTemplate
// to the node, when the Sandbox is Suspended. A Sandbox that is not, is being
// deleted or is not found ends its Pod as before; so does one whose Pod asks
// for a device, which has no snapshot, with a warning event. A snapshot taken
// of this VM before, which a Kill that was refused left, is older than the
// VM: it is deleted and the VM written again, or, when the Sandbox is no
// longer Suspended, taken off the Sandbox so no Pod is restored from it.
// A suspend that fails refuses the Kill until it has failed
// maxSuspendAttempts times or the Pod's grace period has passed since it
// first did; then the Pod ends without its memory (see endOrRetry).
// The caller has the Sandbox's turn.
func (sp *Suspender) suspend(ctx context.Context, ref nodeapi.Sandbox, containerID, handler string) error {
	if sp.shim.suspendGaveUp(ref, containerID) {
		return nil
	}
	err := sp.keep(ctx, ref, containerID, handler)
	if failed, ok := errors.AsType[*suspendFailure](err); ok {
		return sp.endOrRetry(ctx, ref, containerID, failed)
	}
	if err == nil {
		sp.shim.forgetSuspendFailures(ref)
	}
	return err
}

// suspendFailure is why a suspend did not keep its VM: of the Sandbox of uid,
// whose Pod has the termination grace period grace.
type suspendFailure struct {
	uid, why string
	grace    time.Duration
}

func (f *suspendFailure) Error() string { return f.why }

// endOrRetry records a failed suspend of containerID and answers the Kill's
// error, which leaves the Pod running for the kubelet to try again, while
// the attempts and the grace period allow; past them it records a Warning
// event and answers nil, and the Pod ends without its memory and its next
// Pod boots cold, as every later Kill of the VM does too.
func (sp *Suspender) endOrRetry(ctx context.Context, ref nodeapi.Sandbox, containerID string, f *suspendFailure) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), suspendCleanupTimeout)
	defer cancel()
	now := sp.now().UTC()
	attempts, since, err := sp.shim.suspendFailed(ref, containerID, now)
	if err != nil {
		return sp.failed(ctx, ref, f.uid, f.why+"; "+err.Error())
	}
	if attempts < maxSuspendAttempts && now.Sub(since) < f.grace {
		return sp.failed(ctx, ref, f.uid, f.why)
	}
	if err := sp.shim.giveUpSuspend(ref, containerID, f.uid); err != nil {
		return sp.failed(ctx, ref, f.uid, f.why+"; "+err.Error())
	}
	sp.event(ctx, ref, f.uid, ReasonSuspendMemoryNotKept, fmt.Sprintf("the Pod ends without its VM's memory, which %d attempts in %s failed to keep, and its next Pod boots cold: %s", attempts, now.Sub(since).Round(time.Second), f.why), true)
	return nil
}

// keep is suspend's attempt to keep the VM, answering a *suspendFailure when
// it did not.
func (sp *Suspender) keep(ctx context.Context, ref nodeapi.Sandbox, containerID, handler string) error {
	id := suspendSnapshotID(containerID)
	rec := sp.shim.suspendRecord(ref)
	if rec != nil && rec.Snapshot.ID == id && rec.Annotated && sp.shim.stopping(containerID) {
		// An earlier Kill kept the VM and began its stop, and this one, such
		// as the kubelet's SIGKILL after the grace, ends it.
		return sp.shim.endSuspended(ctx, containerID)
	}
	fail := &suspendFailure{grace: defaultSuspendGrace}
	failed := func(why string) error {
		f := *fail
		f.why = why
		return &f
	}
	obj, err := sp.api.Sandbox(ctx, ref)
	if errors.Is(err, ErrSandboxNotFound) {
		return nil
	}
	if err != nil {
		return failed(fmt.Sprintf("read the Sandbox %s/%s, which says whether its VM is kept before the Pod ends: %v", ref.Namespace, ref.Name, err))
	}
	fail.uid = obj.UID
	if obj.Deleting || obj.OperatingMode != workspaceapi.OperatingModeSuspended {
		if rec != nil && !rec.Restored && rec.ContainerID == containerID {
			if err := sp.bootColdIfCutOff(ref, *rec); err != nil {
				return status.Errorf(codes.Unavailable, "record that the Sandbox boots cold: %v", err)
			}
			if err := sp.discard(ctx, ref, *rec, true); err != nil {
				return status.Errorf(codes.Unavailable, "take the suspend snapshot %s, older than the VM, off the Sandbox before the VM ends: %v", rec.Snapshot.ID, err)
			}
		}
		return nil
	}
	if sp.pods != nil {
		pod, err := sp.pods.Pod(ctx, ref.Namespace, ref.Name)
		switch {
		case errors.Is(err, ErrPodNotFound):
		case err != nil:
			return failed(fmt.Sprintf("read the Pod %s/%s, whose devices have no snapshot: %v", ref.Namespace, ref.Name, err))
		default:
			if refused := deviceRefusal(pod.Spec); refused != "" {
				sp.event(ctx, ref, obj.UID, ReasonSuspendMemoryNotKept, "the Pod ends without its VM's memory: "+refused, true)
				return nil
			}
			if s := pod.Spec.TerminationGracePeriodSeconds; s != nil {
				fail.grace = time.Duration(*s) * time.Second
			}
		}
	}
	runtime, ok := sp.shim.runtimes[handler]
	if !ok {
		return failed("the VM is on handler " + handler + ", which this node does not serve")
	}
	// From here what is taken, recorded and written runs to its end or its
	// own bound, not the Kill's (see suspendTakeTimeout).
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), suspendTakeTimeout)
	defer cancel()
	if rec != nil {
		// The record of an earlier Pod that was restored is released, and
		// any other, of a Kill refused before or of a Pod never restored, is
		// older than this VM and goes with its snapshot.
		release := sp.discard
		if rec.Restored {
			release = func(ctx context.Context, ref nodeapi.Sandbox, rec suspendSnapshot, _ bool) error {
				return sp.release(ctx, ref, rec)
			}
		}
		if err := release(ctx, ref, *rec, true); err != nil {
			return failed("take the earlier suspend snapshot " + rec.Snapshot.ID + " off: " + err.Error())
		}
	}
	// A snapshot of the id no record names, such as one a node agent of an
	// earlier version took, is older than the VM too.
	if held, err := heldSnapshot(ctx, runtime, id); err != nil {
		return failed(status.Convert(err).Message())
	} else if held != nil {
		if err := deleteSnapshot(ctx, runtime, snapshotRef{ID: id, Digest: held.GetDigest()}); err != nil {
			return failed(status.Convert(err).Message())
		}
	}
	rec = &suspendSnapshot{Handler: handler, Snapshot: snapshotRef{ID: id}, ContainerID: containerID, SandboxUID: obj.UID, TakenAt: sp.now().UTC()}
	if err := sp.shim.putSuspend(ref, rec); err != nil {
		return failed(err.Error())
	}
	sp.shim.sessions.sleepBeforeSuspend(containerID)
	digest, err := sp.take(ctx, runtime, ref, id)
	if err != nil {
		return sp.abandon(ctx, ref, *rec, failed("snapshot the VM: "+status.Convert(err).Message()))
	}
	held, err := heldSnapshot(ctx, runtime, id)
	if err != nil {
		return sp.abandon(ctx, ref, *rec, failed(status.Convert(err).Message()))
	}
	if held == nil || held.GetDigest() != digest {
		return sp.abandon(ctx, ref, *rec, failed("micad does not list the snapshot it took, "+id))
	}
	rec.Snapshot.Digest, rec.ImageDigest, rec.Images = digest, held.GetImageDigest(), sp.shim.podImages(ref)
	rec.Claims, rec.Declared = sp.shim.claimsOf(ref), sp.shim.declarationFor(ref)
	if err := sp.shim.putSuspend(ref, rec); err != nil {
		return sp.abandon(ctx, ref, *rec, failed(err.Error()))
	}
	if err := sp.annotate(ctx, ref, rec); err != nil {
		return sp.abandon(ctx, ref, *rec, failed("name the snapshot on the Sandbox and pin it to node "+sp.node+": "+err.Error()))
	}
	rec.Annotated, rec.AnnotatedAt = true, sp.now().UTC()
	if err := sp.shim.putSuspend(ref, rec); err != nil {
		return sp.abandon(ctx, ref, *rec, failed(err.Error()))
	}
	sp.shim.forgetColdBoot(ref)
	if err := sp.shim.endSuspended(ctx, containerID); errors.Is(err, errRanOn) {
		return sp.abandon(ctx, ref, *rec, failed(err.Error()))
	} else if err != nil {
		return err
	}
	sp.event(ctx, ref, obj.UID, ReasonSuspendSnapshotTaken, fmt.Sprintf("the VM's memory and disk are kept in snapshot %s, %d bytes, on node %s; the next Pod runs there and is restored from it", id, held.GetSizeBytes(), sp.node), false)
	return nil
}

// failed records why a Suspended Sandbox's VM was not kept and answers the
// Kill's error, which leaves the Pod running.
func (sp *Suspender) failed(ctx context.Context, ref nodeapi.Sandbox, uid, why string) error {
	message := "the Pod is not ended, since its VM's memory would be lost: " + why
	sp.event(ctx, ref, uid, ReasonSuspendSnapshotFailed, message, true)
	return status.Error(codes.Unavailable, message)
}

// take writes the VM of ref to snapshot id and answers its digest. A snapshot
// micad already holds under id, which an earlier take of this VM left when it
// stopped waiting and micad finished it, is older than the VM: it is deleted
// and the VM written again.
func (sp *Suspender) take(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, ref nodeapi.Sandbox, id string) (string, error) {
	digest, err := sp.shim.snapshotSandbox(ctx, ref, id)
	if v1alpha2.KindOf(err) != v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT {
		return digest, err
	}
	held, herr := heldSnapshot(ctx, runtime, id)
	if herr != nil {
		return "", herr
	}
	if held != nil {
		if err := deleteSnapshot(ctx, runtime, snapshotRef{ID: id, Digest: held.GetDigest()}); err != nil {
			return "", err
		}
	}
	return sp.shim.snapshotSandbox(ctx, ref, id)
}

// abandon lets the VM of a suspend that did not finish run on, takes its
// snapshot, which that outdates, off the Sandbox and deletes it, then answers
// failure. What cannot be taken off now, a pass takes off, the record being
// unannotated. The VM comes first and has a time of its own, so an API server
// that does not answer leaves no VM paused.
func (sp *Suspender) abandon(ctx context.Context, ref nodeapi.Sandbox, rec suspendSnapshot, failure error) error {
	wakeCtx, cancelWake := context.WithTimeout(context.WithoutCancel(ctx), suspendCleanupTimeout)
	defer cancelWake()
	if err := sp.shim.runOn(wakeCtx, ref); err != nil {
		sp.log.Warn("wake a VM whose suspend did not finish", "namespace", ref.Namespace, "name", ref.Name, "error", err)
	}
	sp.shim.outdated(ref, rec)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), suspendCleanupTimeout)
	defer cancel()
	if err := sp.discard(ctx, ref, rec, true); err != nil {
		sp.log.Warn("take an unfinished suspend snapshot off", "namespace", ref.Namespace, "name", ref.Name, "snapshot", rec.Snapshot.ID, "error", err)
	}
	return failure
}

func (sp *Suspender) event(ctx context.Context, ref nodeapi.Sandbox, uid, reason, message string, warning bool) {
	if warning {
		sp.log.Warn(message, "namespace", ref.Namespace, "name", ref.Name, "reason", reason)
	} else {
		sp.log.Info(message, "namespace", ref.Namespace, "name", ref.Name, "reason", reason)
	}
	if err := sp.api.RecordSandboxEvent(ctx, ref, uid, reason, message, warning); err != nil {
		sp.log.Warn("record an event on the Sandbox", "namespace", ref.Namespace, "name", ref.Name, "reason", reason, "error", err)
	}
}

// annotate names rec's snapshot in the Sandbox's suspend annotation and pins
// its podTemplate to the node, each against the version it read, reading
// again after a conflict. The terms the podTemplate had are recorded in rec
// before the pin is written, so taking the pin off puts them back.
func (sp *Suspender) annotate(ctx context.Context, ref nodeapi.Sandbox, rec *suspendSnapshot) error {
	named := workspaceapi.SuspendSnapshot{Node: sp.node, Handler: rec.Handler, SnapshotID: rec.Snapshot.ID, Digest: rec.Snapshot.Digest, ImageDigest: rec.ImageDigest, Images: rec.Images}
	if rec.Declared != nil {
		named.TemplateDigest = rec.Declared.Template
	}
	var err error
	for range 3 {
		var obj SandboxObject
		if obj, err = sp.api.Sandbox(ctx, ref); err != nil {
			return err
		}
		if !rec.TermsKept {
			rec.OriginalTerms, rec.TermsKept = cloneTerms(obj.NodeSelectorTerms), true
			if err = sp.shim.putSuspend(ref, rec); err != nil {
				return err
			}
		}
		if named.TermsBeforePin, err = suspendpin.Replaced(rec.OriginalTerms); err != nil {
			return err
		}
		value := named.String()
		rv := obj.ResourceVersion
		if obj.Annotations[workspaceapi.AnnotationSuspendSnapshot] != value {
			if rv, err = sp.api.SetAnnotation(ctx, ref, rv, workspaceapi.AnnotationSuspendSnapshot, &value); err != nil {
				if errors.Is(err, ErrSandboxConflict) {
					continue
				}
				return err
			}
		}
		if pinned := suspendpin.PinTerms(rec.OriginalTerms, sp.node); !termsEqual(pinned, obj.NodeSelectorTerms) {
			if _, err = sp.api.SetNodeSelectorTerms(ctx, ref, rv, pinned); err != nil {
				if errors.Is(err, ErrSandboxConflict) {
					continue
				}
				return err
			}
		}
		return nil
	}
	return err
}

// unmark takes rec's snapshot out of the Sandbox's suspend annotation and its
// pin off the podTemplate, putting back from the terms rec recorded what the
// pin replaced (suspendpin.Restore), which finds nothing to do where the
// controller did it. The annotation is left when keepAnnotation
// is set, as it is the Sandbox's owner's to clear. A Sandbox not found has
// nothing to take off.
func (sp *Suspender) unmark(ctx context.Context, ref nodeapi.Sandbox, rec suspendSnapshot, keepAnnotation bool) error {
	var err error
	for range 3 {
		var obj SandboxObject
		obj, err = sp.api.Sandbox(ctx, ref)
		if errors.Is(err, ErrSandboxNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		rv := obj.ResourceVersion
		if !keepAnnotation && namesSnapshot(obj, rec.Snapshot.ID) {
			if rv, err = sp.api.SetAnnotation(ctx, ref, rv, workspaceapi.AnnotationSuspendSnapshot, nil); err != nil {
				if errors.Is(err, ErrSandboxConflict) {
					continue
				}
				return err
			}
		}
		if rec.TermsKept {
			want := suspendpin.Restore(obj.NodeSelectorTerms, rec.OriginalTerms, sp.node)
			if !termsEqual(want, obj.NodeSelectorTerms) {
				if _, err = sp.api.SetNodeSelectorTerms(ctx, ref, rv, want); err != nil {
					if errors.Is(err, ErrSandboxConflict) {
						continue
					}
					return err
				}
			}
		}
		return nil
	}
	return err
}

// unpinNamed takes off the Sandbox the pin of a snapshot this node holds no
// record of, from what named, its annotation, says the pin replaced. Without a
// digest or terms an annotation says nothing of that, as one of v0.3.2 or
// before, and the pin is left: the requirement may be the user's (ADR 0225).
func (sp *Suspender) unpinNamed(ctx context.Context, ref nodeapi.Sandbox, named workspaceapi.SuspendSnapshot) error {
	var original []corev1.NodeSelectorTerm
	switch {
	case len(named.TermsBeforePin) > 0:
		if err := json.Unmarshal(named.TermsBeforePin, &original); err != nil {
			sp.log.Warn("leave the pin of a suspend snapshot whose terms before it cannot be read", "namespace", ref.Namespace, "name", ref.Name, "error", err)
			return nil
		}
	case !suspendpin.Comparable(named.TemplateDigest):
		return nil
	}
	var err error
	for range 3 {
		var obj SandboxObject
		if obj, err = sp.api.Sandbox(ctx, ref); err != nil {
			return err
		}
		want := suspendpin.Restore(obj.NodeSelectorTerms, original, named.Node)
		if termsEqual(want, obj.NodeSelectorTerms) {
			return nil
		}
		if _, err = sp.api.SetNodeSelectorTerms(ctx, ref, obj.ResourceVersion, want); !errors.Is(err, ErrSandboxConflict) {
			return err
		}
	}
	return err
}

// putSuspend records rec, a copy of it, as the Sandbox's suspend snapshot.
func (s *Shim) putSuspend(ref nodeapi.Sandbox, rec *suspendSnapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.recs.Suspended == nil {
		s.recs.Suspended = map[string]*suspendSnapshot{}
	}
	cp := *rec
	s.recs.Suspended[suspendKey(ref)] = &cp
	return s.recs.save(s.path)
}

// outdated records that the VM rec was taken of runs on, so that its sessions
// go on while the snapshot cannot be taken off the Sandbox.
func (s *Shim) outdated(ref nodeapi.Sandbox, rec suspendSnapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.recs.Suspended[suspendKey(ref)]
	if !ok || cur.Snapshot.ID != rec.Snapshot.ID {
		return
	}
	cur.Outdated = true
	if err := s.save(); err != nil {
		s.log.Warn("save records", "error", err)
	}
	s.sessions.wakeLater(rec.ContainerID)
}

// suspendFailed records one more failed suspend of the Sandbox's VM
// containerID at now and answers how many there have been since the first,
// and when that was.
func (s *Shim) suspendFailed(ref nodeapi.Sandbox, containerID string, now time.Time) (int, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.recs.SuspendFailures == nil {
		s.recs.SuspendFailures = map[string]*suspendFailures{}
	}
	f, ok := s.recs.SuspendFailures[suspendKey(ref)]
	if !ok || f.ContainerID != containerID {
		f = &suspendFailures{ContainerID: containerID, Since: now}
		s.recs.SuspendFailures[suspendKey(ref)] = f
	}
	f.Attempts++
	return f.Attempts, f.Since, s.recs.save(s.path)
}

// giveUpSuspend records that the Sandbox's VM containerID ends without its
// memory, and that the Pods of the Sandbox of uid boot cold.
func (s *Shim) giveUpSuspend(ref nodeapi.Sandbox, containerID, uid string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f, ok := s.recs.SuspendFailures[suspendKey(ref)]; ok && f.ContainerID == containerID {
		f.GaveUp = true
	}
	s.markColdBoot(ref, uid)
	return s.recs.save(s.path)
}

// markColdBoot records that the Pods of the Sandbox of uid boot cold. The
// caller holds s.mu and saves.
func (s *Shim) markColdBoot(ref nodeapi.Sandbox, uid string) {
	if s.recs.ColdBoots == nil {
		s.recs.ColdBoots = map[string]string{}
	}
	s.recs.ColdBoots[suspendKey(ref)] = uid
}

// bootColdIfCutOff marks the Sandbox to boot cold, as a suspend that gave up
// does, when rec is of a suspend that did not finish: the SandboxSnapshot the
// Sandbox was created from is older than the VM that was to be kept.
func (sp *Suspender) bootColdIfCutOff(ref nodeapi.Sandbox, rec suspendSnapshot) error {
	if !rec.unfinished() {
		return nil
	}
	sp.shim.mu.Lock()
	defer sp.shim.mu.Unlock()
	sp.shim.markColdBoot(ref, rec.SandboxUID)
	return sp.shim.save()
}

// suspendGaveUp says whether the Sandbox's VM containerID ends without its
// memory.
func (s *Shim) suspendGaveUp(ref nodeapi.Sandbox, containerID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.recs.SuspendFailures[suspendKey(ref)]
	return ok && f.ContainerID == containerID && f.GaveUp
}

// coldBoot says whether a suspend of the Sandbox of uid gave up since its
// memory was last kept. An empty recorded uid, of a Sandbox that could not be
// read, stands for any.
func (s *Shim) coldBoot(ref nodeapi.Sandbox, uid string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	held, ok := s.recs.ColdBoots[suspendKey(ref)]
	return ok && (held == "" || held == uid)
}

// forgetColdBoot drops the mark of a Sandbox whose memory was kept again, or
// which is gone.
func (s *Shim) forgetColdBoot(ref nodeapi.Sandbox) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.recs.ColdBoots[suspendKey(ref)]; !ok {
		return
	}
	delete(s.recs.ColdBoots, suspendKey(ref))
	if err := s.recs.save(s.path); err != nil {
		s.log.Warn("save records", "error", err)
	}
}

// forgetSuspendFailures drops the failed suspends of the Sandbox's VM, once
// one succeeded.
func (s *Shim) forgetSuspendFailures(ref nodeapi.Sandbox) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.recs.SuspendFailures[suspendKey(ref)]; !ok {
		return
	}
	delete(s.recs.SuspendFailures, suspendKey(ref))
	if err := s.recs.save(s.path); err != nil {
		s.log.Warn("save records", "error", err)
	}
}

// forgetEndedSuspendFailures drops the failed suspends of each VM the node
// no longer holds.
func (s *Shim) forgetEndedSuspendFailures() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.recs.SuspendFailures)
	maps.DeleteFunc(s.recs.SuspendFailures, func(_ string, f *suspendFailures) bool {
		_, held := s.recs.Containers[f.ContainerID]
		return !held
	})
	if len(s.recs.SuspendFailures) == n {
		return nil
	}
	return s.recs.save(s.path)
}

// forgetSuspend drops the Sandbox's suspend record if it is still of the
// snapshot id. The caller holds s.mu and saves.
func (s *Shim) forgetSuspend(ref nodeapi.Sandbox, id string) bool {
	if cur, ok := s.recs.Suspended[suspendKey(ref)]; ok && cur.Snapshot.ID == id {
		delete(s.recs.Suspended, suspendKey(ref))
		s.sessions.suspendForgotten(id)
		return true
	}
	return false
}

// restoredSuspend records that container c's VM was restored from its
// Sandbox's suspend snapshot, and gives it what was kept of the VM's sessions.
// The caller holds s.mu and saves.
func (s *Shim) restoredSuspend(c *container) error {
	sandbox, ok := s.recs.Containers[c.SandboxID]
	if !ok || c.FromSnapshot == nil {
		return nil
	}
	if err := s.sessions.handOver(c.FromSnapshot.ID, sandbox.ID); err != nil {
		return status.Error(codes.Unavailable, err.Error())
	}
	if rec, ok := s.recs.Suspended[suspendKey(nodeapi.Sandbox{Namespace: sandbox.Pod.Namespace, Name: sandbox.Pod.Name})]; ok && rec.Snapshot == *c.FromSnapshot {
		rec.Restored, rec.RestoredTo = true, sandbox.ID
	}
	return nil
}

// toRestore answers the suspend snapshot a new Pod of a Sandbox, whose Pod has
// uid, is restored from, or nil when its Sandbox names none or names one that
// does not match the Pod: stored on another node or handler, of other images or
// claims, of a claim that has grown since, taken of a Pod that declared other
// limits, programs or volumes, or one this node does not hold. A snapshot that
// does not match is discarded and the Pod boots (see discardMismatch). One
// whose suspend did not finish, or older than a VM that still runs, is refused
// as a failed precondition, so the kubelet tries again and the Pod does not
// boot without the memory its Sandbox kept nor with memory it outdated.
// discarded says the Pod boots without the memory its Sandbox last had, its
// snapshot not matching, its suspend having given up or the controller having
// released it (ADR 0225), so it is not restored from a SandboxSnapshot, which
// is older. declared gets the digest of the Sandbox's podTemplate, which the
// VM is made from.
func (sp *Suspender) toRestore(ctx context.Context, ref nodeapi.Sandbox, uid, handler string, images map[string]string, claims []heldClaim, declared *declaration) (from *snapshotRef, discarded bool, err error) {
	obj, err := sp.api.Sandbox(ctx, ref)
	if errors.Is(err, ErrSandboxNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, status.Errorf(codes.Unavailable, "read the Sandbox %s/%s: %v", ref.Namespace, ref.Name, err)
	}
	if declared != nil {
		declared.Template = obj.TemplateDigest
	}
	value, ok := obj.Annotations[workspaceapi.AnnotationSuspendSnapshot]
	if !ok {
		// A suspend cut off before it named its snapshot, which no pass has
		// discarded yet, such as right after the node agent restarted.
		if rec := sp.shim.suspendRecord(ref); rec != nil && (rec.SandboxUID == "" || rec.SandboxUID == obj.UID) {
			if err := sp.bootColdIfCutOff(ref, *rec); err != nil {
				return nil, false, status.Errorf(codes.Unavailable, "record that the Sandbox boots cold: %v", err)
			}
		}
		cold := sp.shim.coldBoot(ref, obj.UID)
		_, released := obj.Annotations[workspaceapi.AnnotationSuspendReleased]
		return nil, cold || released, nil
	}
	named, err := workspaceapi.ParseSuspendSnapshot(value)
	if err != nil {
		return nil, true, sp.discardMismatch(ctx, ref, uid, "", nil, fmt.Sprintf("the annotation %s is not a suspend snapshot: %v", workspaceapi.AnnotationSuspendSnapshot, err))
	}
	rec := sp.shim.suspendRecord(ref)
	held := rec != nil && rec.Snapshot.ID == named.SnapshotID && rec.Snapshot.Digest == named.Digest
	var why string
	switch {
	case named.Node != sp.node:
		why = fmt.Sprintf("it is stored on node %s, not %s, where the Pod runs", named.Node, sp.node)
	case named.Handler != handler:
		why = fmt.Sprintf("it is of runtime handler %s, the Pod of %s", named.Handler, handler)
	default:
		if mismatch := imagesMismatch(named.Images, named.ImageDigest, images); mismatch != "" {
			why = "it does not match the Pod's images: " + mismatch
		} else if !held {
			why = fmt.Sprintf("node %s holds no suspend snapshot %s of the Sandbox", sp.node, named.SnapshotID)
		} else {
			why = cmp.Or(claimsMismatch(rec.Claims, claims), declarationMismatch(rec.Declared, declared))
		}
	}
	if why != "" {
		owned := ""
		if rec != nil && rec.Snapshot.ID == named.SnapshotID {
			owned = named.SnapshotID
		}
		return nil, true, sp.discardMismatch(ctx, ref, uid, owned, &named, fmt.Sprintf("the Sandbox's suspend snapshot %s is not restored: %s", named.SnapshotID, why))
	}
	switch {
	case rec.unfinished():
		return nil, false, status.Errorf(codes.FailedPrecondition, "the suspend of snapshot %s did not finish, and the node takes it off the Sandbox", named.SnapshotID)
	case !sp.shim.stopping(rec.ContainerID):
		return nil, false, status.Errorf(codes.FailedPrecondition, "the suspend snapshot %s is older than its VM, which runs on, and the node takes it off the Sandbox", named.SnapshotID)
	}
	// The VM keeps the limits it was made with, which a record without them
	// does not say.
	if declared != nil && (rec.Declared == nil || rec.Declared.LimitsUnknown) {
		declared.LimitsUnknown = true
	}
	return &snapshotRef{ID: named.SnapshotID, Digest: named.Digest}, false, nil
}

// discardMismatch lets a Pod boot though its Sandbox names a suspend snapshot
// that does not match it: the snapshot the node holds under owned, if any, is
// deleted with its record and its pin taken off the Sandbox, which without a
// record is taken off as named, what the annotation says, holds it; a Warning
// Event
// naming the mismatch is recorded on the Pod, and the annotation is left,
// which the Sandbox's owner clears. What fails is answered as unavailable, and
// the kubelet tries again.
func (sp *Suspender) discardMismatch(ctx context.Context, ref nodeapi.Sandbox, uid, owned string, named *workspaceapi.SuspendSnapshot, message string) error {
	if owned == "" && named != nil {
		if err := sp.unpinNamed(ctx, ref, *named); err != nil {
			return status.Errorf(codes.Unavailable, "take the pin of suspend snapshot %s off the Sandbox: %v", named.SnapshotID, err)
		}
	}
	if owned != "" {
		if rec := sp.shim.suspendRecord(ref); rec != nil && rec.Snapshot.ID == owned {
			if err := sp.unmark(ctx, ref, *rec, true); err != nil {
				return status.Errorf(codes.Unavailable, "take the pin of suspend snapshot %s off the Sandbox: %v", owned, err)
			}
			if err := sp.deleteSnapshot(ctx, *rec); err != nil {
				return status.Errorf(codes.Unavailable, "delete suspend snapshot %s: %v", owned, err)
			}
			sp.shim.mu.Lock()
			sp.shim.forgetSuspend(ref, owned)
			err := sp.shim.save()
			sp.shim.mu.Unlock()
			if err != nil {
				return status.Errorf(codes.Unavailable, "forget suspend snapshot %s: %v", owned, err)
			}
		}
	}
	message += "; the Pod boots without it"
	sp.log.Warn(message, "namespace", ref.Namespace, "name", ref.Name, "reason", ReasonSuspendSnapshotDiscarded)
	if err := sp.api.RecordPodEvent(ctx, ref.Namespace, ref.Name, uid, ReasonSuspendSnapshotDiscarded, message, true); err != nil {
		sp.log.Warn("record an event on the Pod", "namespace", ref.Namespace, "name", ref.Name, "reason", ReasonSuspendSnapshotDiscarded, "error", err)
	}
	return nil
}

// Run makes a pass every interval until ctx ends.
func (sp *Suspender) Run(ctx context.Context) {
	t := time.NewTicker(sp.interval)
	defer t.Stop()
	for {
		sp.pass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// pass takes the annotation and the pin off each Sandbox whose Pod was
// restored from its suspend snapshot and leaves the snapshot to that Pod's
// container to delete. It deletes each suspend snapshot whose Sandbox is
// gone or is another of the same name; and takes off the Sandbox and deletes
// each whose suspend did not finish (a Kill refused, or the node agent
// restarted before it was annotated, or its VM ran on), whose Sandbox names another, and, once
// keepGrace has passed since its suspend finished, each the Sandbox no longer
// names or that is older than its VM, which still runs, not stopped by a
// Kill, while the Sandbox is no longer Suspended. Within keepGrace a Sandbox
// read that names no snapshot or another mode is not taken as later than the
// suspend, and a Sandbox that cannot be read deletes nothing. A Sandbox whose
// Kill runs is left to the next pass.
func (sp *Suspender) pass(ctx context.Context) {
	sp.shim.mu.Lock()
	keys := slices.Sorted(maps.Keys(sp.shim.recs.Suspended))
	cold := maps.Clone(sp.shim.recs.ColdBoots)
	sp.shim.mu.Unlock()
	if err := sp.shim.forgetEndedSuspendFailures(); err != nil {
		sp.log.Warn("forget the failed suspends of ended VMs", "error", err)
	}
	for _, key := range keys {
		if ref := sandboxOfKey(key); !sp.inTurn(ref) {
			sp.lookAfter(ctx, ref)
		}
	}
	for key, uid := range cold {
		ref := sandboxOfKey(key)
		obj, err := sp.api.Sandbox(ctx, ref)
		if errors.Is(err, ErrSandboxNotFound) || err == nil && uid != "" && obj.UID != uid {
			sp.shim.forgetColdBoot(ref)
		}
	}
}

// lookAfter is pass for one Sandbox.
func (sp *Suspender) lookAfter(ctx context.Context, ref nodeapi.Sandbox) {
	defer sp.turn(ref)()
	held := sp.shim.suspendRecord(ref)
	if held == nil {
		return
	}
	rec := *held
	obj, err := sp.api.Sandbox(ctx, ref)
	switch {
	case errors.Is(err, ErrSandboxNotFound):
		err = sp.discard(ctx, ref, rec, false)
	case err != nil:
	case rec.SandboxUID != "" && obj.UID != rec.SandboxUID:
		err = sp.discard(ctx, ref, rec, false)
	case rec.Restored:
		err = sp.release(ctx, ref, rec)
	case rec.unfinished():
		if err = sp.bootColdIfCutOff(ref, rec); err == nil {
			err = sp.discard(ctx, ref, rec, true)
		}
	case namesAnother(obj, rec.Snapshot.ID):
		err = sp.discard(ctx, ref, rec, true)
	case sp.now().Before(rec.AnnotatedAt.Add(sp.keepGrace)):
	case !namesSnapshot(obj, rec.Snapshot.ID):
		err = sp.discard(ctx, ref, rec, true)
	case obj.OperatingMode != workspaceapi.OperatingModeSuspended && !sp.shim.stopping(rec.ContainerID):
		err = sp.discard(ctx, ref, rec, true)
	}
	if err != nil {
		sp.log.Warn("look after a suspend snapshot", "namespace", ref.Namespace, "name", ref.Name, "snapshot", rec.Snapshot.ID, "error", err)
	}
}

func sandboxOfKey(key string) nodeapi.Sandbox {
	namespace, name, _ := strings.Cut(key, "/")
	return nodeapi.Sandbox{Namespace: namespace, Name: name}
}

// namesAnother says whether a Sandbox's suspend annotation names a snapshot
// other than id, such as one a later suspend took.
func namesAnother(obj SandboxObject, id string) bool {
	named, err := workspaceapi.ParseSuspendSnapshot(obj.Annotations[workspaceapi.AnnotationSuspendSnapshot])
	return err == nil && named.SnapshotID != id
}

// namesSnapshot says whether a Sandbox's suspend annotation names id.
func namesSnapshot(obj SandboxObject, id string) bool {
	named, err := workspaceapi.ParseSuspendSnapshot(obj.Annotations[workspaceapi.AnnotationSuspendSnapshot])
	return err == nil && named.SnapshotID == id
}

// release takes the annotation and the pin off a Sandbox restored from rec,
// then hands rec's snapshot to the restored container as stale, which the
// DiskSleeper and the container's delete remove, and drops the record.
func (sp *Suspender) release(ctx context.Context, ref nodeapi.Sandbox, rec suspendSnapshot) error {
	if err := sp.unmark(ctx, ref, rec, false); err != nil {
		return err
	}
	if err := sp.forgetRelease(ctx, ref); err != nil {
		return err
	}
	sp.shim.mu.Lock()
	orphan := false
	if sp.shim.forgetSuspend(ref, rec.Snapshot.ID) {
		orphan = true
		if c := sp.shim.recs.byPod(ref.Namespace, ref.Name); c != nil && c.Handler == rec.Handler {
			c.StaleSnapshots = append(c.StaleSnapshots, rec.Snapshot)
			orphan = false
		}
	}
	err := sp.shim.save()
	sp.shim.mu.Unlock()
	if err != nil {
		return err
	}
	if orphan {
		if err := sp.deleteSnapshot(ctx, rec); err != nil {
			return err
		}
	}
	sp.event(ctx, ref, rec.SandboxUID, ReasonSuspendSnapshotRestored, "the Pod's VM was restored from suspend snapshot "+rec.Snapshot.ID+"; the Sandbox is no longer pinned to node "+sp.node, false)
	return nil
}

// forgetRelease takes off a Sandbox restored from its memory the annotation
// the controller left when it released an earlier one.
func (sp *Suspender) forgetRelease(ctx context.Context, ref nodeapi.Sandbox) error {
	var err error
	for range 3 {
		var obj SandboxObject
		obj, err = sp.api.Sandbox(ctx, ref)
		if errors.Is(err, ErrSandboxNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, ok := obj.Annotations[workspaceapi.AnnotationSuspendReleased]; !ok {
			return nil
		}
		if _, err = sp.api.SetAnnotation(ctx, ref, obj.ResourceVersion, workspaceapi.AnnotationSuspendReleased, nil); !errors.Is(err, ErrSandboxConflict) {
			return err
		}
	}
	return err
}

// discard deletes a suspend snapshot no Pod is to be restored from and its
// record, first taking it off its Sandbox when unmarkToo; a Sandbox that is
// gone or another of the same name is left alone. What fails leaves the
// record, for the next pass.
func (sp *Suspender) discard(ctx context.Context, ref nodeapi.Sandbox, rec suspendSnapshot, unmarkToo bool) error {
	if unmarkToo {
		if err := sp.unmark(ctx, ref, rec, false); err != nil {
			return err
		}
	}
	if err := sp.deleteSnapshot(ctx, rec); err != nil {
		return err
	}
	sp.shim.mu.Lock()
	defer sp.shim.mu.Unlock()
	if sp.shim.forgetSuspend(ref, rec.Snapshot.ID) {
		if err := sp.shim.save(); err != nil {
			return err
		}
	}
	sp.log.Info("deleted a suspend snapshot no Pod is restored from", "namespace", ref.Namespace, "name", ref.Name, "snapshot", rec.Snapshot.ID)
	return nil
}

// deleteSnapshot deletes rec's snapshot from micad. A record written before
// its snapshot was answered has no digest, which is read from micad's list.
func (sp *Suspender) deleteSnapshot(ctx context.Context, rec suspendSnapshot) error {
	runtime, ok := sp.shim.runtimes[rec.Handler]
	if !ok {
		return fmt.Errorf("the suspend snapshot %s is on handler %s, which this node does not serve", rec.Snapshot.ID, rec.Handler)
	}
	ref := rec.Snapshot
	if ref.Digest == "" {
		held, err := heldSnapshot(ctx, runtime, ref.ID)
		if err != nil {
			return err
		}
		if held != nil {
			ref.Digest = held.GetDigest()
		}
	}
	// One micad does not list is deleted by its id all the same: micad refuses
	// that while a snapshot call of the id runs, which a take cut short by a
	// restart may have left, so the record stays until the snapshot is done.
	return deleteSnapshot(ctx, runtime, ref)
}

func cloneTerms(terms []corev1.NodeSelectorTerm) []corev1.NodeSelectorTerm {
	if terms == nil {
		return nil
	}
	out := make([]corev1.NodeSelectorTerm, len(terms))
	for i, t := range terms {
		out[i] = *t.DeepCopy()
	}
	return out
}

func termsEqual(a, b []corev1.NodeSelectorTerm) bool {
	return slices.EqualFunc(a, b, func(x, y corev1.NodeSelectorTerm) bool {
		eq := func(p, q []corev1.NodeSelectorRequirement) bool {
			return slices.EqualFunc(p, q, func(r, s corev1.NodeSelectorRequirement) bool {
				return r.Key == s.Key && r.Operator == s.Operator && slices.Equal(r.Values, s.Values)
			})
		}
		return eq(x.MatchExpressions, y.MatchExpressions) && eq(x.MatchFields, y.MatchFields)
	})
}
