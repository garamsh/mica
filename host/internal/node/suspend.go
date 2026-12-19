package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mvmd/lib/nodeapi"
	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mvmd/lib/workspaceapi"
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
}

// The reasons of the events the Suspender records on a Sandbox.
const (
	ReasonSuspendSnapshotTaken    = "SuspendSnapshotTaken"
	ReasonSuspendSnapshotFailed   = "SuspendSnapshotFailed"
	ReasonSuspendMemoryNotKept    = "SuspendMemoryNotKept"
	ReasonSuspendSnapshotRestored = "SuspendSnapshotRestored"
)

// DefaultSuspendInterval is how often the Suspender looks at the snapshots of
// the Suspended Sandboxes it holds.
const DefaultSuspendInterval = 2 * time.Second

// suspendUnannotatedGrace is how long a suspend snapshot whose Sandbox was
// never annotated with it is kept, for a Kill that failed after the snapshot
// and that the kubelet asks again.
const suspendUnannotatedGrace = time.Hour

// nodeNameField is the node field a pin's node affinity term matches.
const nodeNameField = "metadata.name"

// Suspender keeps the memory of a Sandbox made Suspended (ADR 0118 item 2,
// ADR 0187): before the node agent stops the VM of its Pod, it writes the VM
// to a snapshot on the node's mvmd, names it in the Sandbox's annotation and
// pins the Sandbox's next Pod to the node; that Pod's VM is restored from the
// snapshot, after which the annotation and the pin are taken off and the
// snapshot deleted.
type Suspender struct {
	shim     *Shim
	api      SuspendResources
	pods     PodReader
	node     string
	interval time.Duration
	log      *slog.Logger
	now      func() time.Time
}

// NewSuspender answers the Suspender of shim's VMs on the node named node and
// has shim's Kill and Create use it. interval zero is
// DefaultSuspendInterval.
func NewSuspender(shim *Shim, api SuspendResources, pods PodReader, node string, interval time.Duration, log *slog.Logger) *Suspender {
	if interval == 0 {
		interval = DefaultSuspendInterval
	}
	s := &Suspender{shim: shim, api: api, pods: pods, node: node, interval: interval, log: log, now: time.Now}
	shim.mu.Lock()
	shim.suspends = s
	shim.mu.Unlock()
	return s
}

func suspendKey(ref nodeapi.Sandbox) string { return ref.Namespace + "/" + ref.Name }

// suspendSnapshotID is the identifier of the snapshot a container's VM is
// written to when its Sandbox is Suspended.
func suspendSnapshotID(containerID string) string { return "suspend-" + containerID }

// suspendFirst writes the VM of a running container to its suspend snapshot
// when the Pod's Sandbox is Suspended, before Kill stops it. An error leaves
// the VM running, so the Pod does not end without its memory.
func (s *Shim) suspendFirst(ctx context.Context, containerID string) error {
	s.mu.Lock()
	sp := s.suspends
	c, ok := s.recs.Containers[containerID]
	var p pod
	var handler string
	if ok && c.Kind == kindContainer && c.Proc.Status == statusRunning {
		handler = c.Handler
		if sandbox, ok := s.recs.Containers[c.SandboxID]; ok {
			p = sandbox.Pod
		}
	}
	s.mu.Unlock()
	if sp == nil || p.Namespace == "" || p.Name == "" {
		return nil
	}
	return sp.suspend(ctx, nodeapi.Sandbox{Namespace: p.Namespace, Name: p.Name}, containerID, handler)
}

// suspend writes the VM of the Pod a Sandbox runs as to a snapshot, records
// it, names it in the Sandbox's annotation and pins the Sandbox's podTemplate
// to the node, when the Sandbox is Suspended. A Sandbox that is not, is being
// deleted or is not found ends its Pod as before; so does one whose Pod asks
// for a device, which has no snapshot, with a warning event.
func (sp *Suspender) suspend(ctx context.Context, ref nodeapi.Sandbox, containerID, handler string) error {
	id := suspendSnapshotID(containerID)
	sp.shim.mu.Lock()
	rec := sp.shim.recs.Suspended[suspendKey(ref)]
	done := rec != nil && rec.Snapshot.ID == id && rec.Annotated
	sp.shim.mu.Unlock()
	if done {
		// An earlier Kill kept it, and this one, such as the kubelet's
		// SIGKILL after the grace, stops the VM.
		return nil
	}
	obj, err := sp.api.Sandbox(ctx, ref)
	if errors.Is(err, ErrSandboxNotFound) {
		return nil
	}
	if err != nil {
		return status.Errorf(codes.Unavailable, "read the Sandbox %s/%s, which says whether its VM is kept before the Pod ends: %v", ref.Namespace, ref.Name, err)
	}
	if obj.Deleting || obj.OperatingMode != workspaceapi.OperatingModeSuspended {
		return nil
	}
	if sp.pods != nil {
		pod, err := sp.pods.Pod(ctx, ref.Namespace, ref.Name)
		switch {
		case errors.Is(err, ErrPodNotFound):
		case err != nil:
			return status.Errorf(codes.Unavailable, "read the Pod %s/%s, whose devices have no snapshot: %v", ref.Namespace, ref.Name, err)
		default:
			if refused := deviceRefusal(pod.Spec); refused != "" {
				sp.event(ctx, ref, obj.UID, ReasonSuspendMemoryNotKept, "the Pod ends without its VM's memory: "+refused, true)
				return nil
			}
		}
	}
	digest, err := sp.shim.snapshotSandbox(ctx, ref, id)
	if v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT {
		// An earlier Kill took it: its digest is mvmd's.
		digest, err = "", nil
	}
	if err != nil {
		return sp.failed(ctx, ref, obj.UID, "snapshot the VM: "+status.Convert(err).Message())
	}
	runtime, ok := sp.shim.runtimes[handler]
	if !ok {
		return sp.failed(ctx, ref, obj.UID, "the VM is on handler "+handler+", which this node does not serve")
	}
	held, err := heldSnapshot(ctx, runtime, id)
	if err != nil {
		return sp.failed(ctx, ref, obj.UID, status.Convert(err).Message())
	}
	if held == nil || (digest != "" && held.GetDigest() != digest) {
		return sp.failed(ctx, ref, obj.UID, "mvmd does not list the snapshot it took, "+id)
	}
	rec = &suspendSnapshot{Handler: handler, Snapshot: snapshotRef{ID: id, Digest: held.GetDigest()}, ImageDigest: held.GetImageDigest(), SandboxUID: obj.UID, TakenAt: sp.now().UTC()}
	previous, err := sp.shim.holdSuspend(ref, rec)
	if err != nil {
		return sp.failed(ctx, ref, obj.UID, err.Error())
	}
	value := workspaceapi.SuspendSnapshot{Node: sp.node, Handler: handler, SnapshotID: id, Digest: rec.Snapshot.Digest, ImageDigest: rec.ImageDigest}.String()
	if err := sp.annotate(ctx, ref, value); err != nil {
		return sp.failed(ctx, ref, obj.UID, "name the snapshot on the Sandbox and pin it to node "+sp.node+": "+err.Error())
	}
	if err := sp.shim.updateSuspend(ref, id, func(r *suspendSnapshot) { r.Annotated = true }); err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	if previous != nil && previous.Snapshot.ID != id {
		sp.drop(ctx, ref, *previous)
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

// annotate writes value in the Sandbox's suspend annotation and pins its
// podTemplate to the node, each against the version it read, reading again
// after a conflict.
func (sp *Suspender) annotate(ctx context.Context, ref nodeapi.Sandbox, value string) error {
	var err error
	for range 3 {
		var obj SandboxObject
		if obj, err = sp.api.Sandbox(ctx, ref); err != nil {
			return err
		}
		rv := obj.ResourceVersion
		if obj.Annotations[workspaceapi.AnnotationSuspendSnapshot] != value {
			if rv, err = sp.api.SetAnnotation(ctx, ref, rv, workspaceapi.AnnotationSuspendSnapshot, &value); err != nil {
				if errors.Is(err, ErrSandboxConflict) {
					continue
				}
				return err
			}
		}
		if pinned := pinTerms(obj.NodeSelectorTerms, sp.node); !termsEqual(pinned, obj.NodeSelectorTerms) {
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

// holdSuspend records rec as the Sandbox's suspend snapshot and answers the
// one it replaces.
func (s *Shim) holdSuspend(ref nodeapi.Sandbox, rec *suspendSnapshot) (*suspendSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.recs.Suspended == nil {
		s.recs.Suspended = map[string]*suspendSnapshot{}
	}
	previous := s.recs.Suspended[suspendKey(ref)]
	if previous != nil && previous.Snapshot == rec.Snapshot {
		rec.Annotated, rec.TakenAt = previous.Annotated, previous.TakenAt
		previous = nil
	}
	s.recs.Suspended[suspendKey(ref)] = rec
	return previous, s.recs.save(s.path)
}

// updateSuspend changes the record of the Sandbox's suspend snapshot id, if
// it is still the one recorded.
func (s *Shim) updateSuspend(ref nodeapi.Sandbox, id string, change func(*suspendSnapshot)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.recs.Suspended[suspendKey(ref)]
	if !ok || rec.Snapshot.ID != id {
		return nil
	}
	change(rec)
	return s.recs.save(s.path)
}

// restoredSuspend records that container c's VM was restored from its
// Sandbox's suspend snapshot. The caller holds s.mu and saves.
func (s *Shim) restoredSuspend(c *container) {
	sandbox, ok := s.recs.Containers[c.SandboxID]
	if !ok || c.FromSnapshot == nil {
		return
	}
	if rec, ok := s.recs.Suspended[suspendKey(nodeapi.Sandbox{Namespace: sandbox.Pod.Namespace, Name: sandbox.Pod.Name})]; ok && rec.Snapshot == *c.FromSnapshot {
		rec.Restored = true
	}
}

// toRestore answers the suspend snapshot a new Pod of a Sandbox is restored
// from, or nil when its Sandbox names none. A snapshot stored on another node
// or handler, of another image, or one this node does not hold, is refused as
// a failed precondition, so the kubelet tries again and the Pod does not boot
// without the memory its Sandbox kept; taking the annotation off boots it.
func (sp *Suspender) toRestore(ctx context.Context, ref nodeapi.Sandbox, handler, imageDigest string) (*snapshotRef, error) {
	obj, err := sp.api.Sandbox(ctx, ref)
	if errors.Is(err, ErrSandboxNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "read the Sandbox %s/%s: %v", ref.Namespace, ref.Name, err)
	}
	value, ok := obj.Annotations[workspaceapi.AnnotationSuspendSnapshot]
	if !ok {
		return nil, nil
	}
	named, err := workspaceapi.ParseSuspendSnapshot(value)
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	switch {
	case named.Node != sp.node:
		return nil, status.Errorf(codes.FailedPrecondition, "the Sandbox's suspend snapshot %s is stored on node %s, not %s, where its Pod has to run", named.SnapshotID, named.Node, sp.node)
	case named.Handler != handler:
		return nil, status.Errorf(codes.FailedPrecondition, "the Sandbox's suspend snapshot %s is of runtime handler %s, the Pod of %s", named.SnapshotID, named.Handler, handler)
	case named.ImageDigest != "" && named.ImageDigest != imageDigest:
		return nil, status.Errorf(codes.FailedPrecondition, "the Sandbox's suspend snapshot %s is of image %s, the Pod's container of %s", named.SnapshotID, named.ImageDigest, imageDigest)
	}
	sp.shim.mu.Lock()
	rec := sp.shim.recs.Suspended[suspendKey(ref)]
	sp.shim.mu.Unlock()
	if rec == nil || rec.Snapshot.ID != named.SnapshotID || rec.Snapshot.Digest != named.Digest {
		return nil, status.Errorf(codes.FailedPrecondition, "node %s holds no suspend snapshot %s of the Sandbox; take the annotation %s off to boot it anew", sp.node, named.SnapshotID, workspaceapi.AnnotationSuspendSnapshot)
	}
	return &snapshotRef{ID: named.SnapshotID, Digest: named.Digest}, nil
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
// container to delete; and deletes each suspend snapshot whose Sandbox is
// gone, is another of the same name, or no longer names it.
func (sp *Suspender) pass(ctx context.Context) {
	sp.shim.mu.Lock()
	recs := map[string]suspendSnapshot{}
	for key, rec := range sp.shim.recs.Suspended {
		recs[key] = *rec
	}
	sp.shim.mu.Unlock()
	for _, key := range slices.Sorted(maps.Keys(recs)) {
		rec := recs[key]
		ref := sandboxOfKey(key)
		obj, err := sp.api.Sandbox(ctx, ref)
		switch {
		case errors.Is(err, ErrSandboxNotFound):
			sp.drop(ctx, ref, rec)
		case err != nil:
			sp.log.Warn("read the Sandbox of a suspend snapshot", "namespace", ref.Namespace, "name", ref.Name, "error", err)
		case rec.SandboxUID != "" && obj.UID != rec.SandboxUID:
			sp.drop(ctx, ref, rec)
		case rec.Restored:
			sp.release(ctx, ref, rec)
		case !rec.Annotated:
			if sp.now().Sub(rec.TakenAt) >= suspendUnannotatedGrace {
				sp.drop(ctx, ref, rec)
			}
		case !namesSnapshot(obj, rec.Snapshot.ID):
			sp.drop(ctx, ref, rec)
		}
	}
}

func sandboxOfKey(key string) nodeapi.Sandbox {
	namespace, name, _ := strings.Cut(key, "/")
	return nodeapi.Sandbox{Namespace: namespace, Name: name}
}

// namesSnapshot says whether a Sandbox's suspend annotation names id.
func namesSnapshot(obj SandboxObject, id string) bool {
	named, err := workspaceapi.ParseSuspendSnapshot(obj.Annotations[workspaceapi.AnnotationSuspendSnapshot])
	return err == nil && named.SnapshotID == id
}

// release takes the annotation and the pin off a Sandbox restored from rec,
// then hands rec's snapshot to the restored container as stale, which the
// DiskSleeper and the container's delete remove, and drops the record.
func (sp *Suspender) release(ctx context.Context, ref nodeapi.Sandbox, rec suspendSnapshot) {
	for range 3 {
		obj, err := sp.api.Sandbox(ctx, ref)
		if err != nil {
			sp.log.Warn("read a restored Sandbox to take its suspend annotation off", "namespace", ref.Namespace, "name", ref.Name, "error", err)
			return
		}
		rv := obj.ResourceVersion
		if namesSnapshot(obj, rec.Snapshot.ID) {
			if rv, err = sp.api.SetAnnotation(ctx, ref, rv, workspaceapi.AnnotationSuspendSnapshot, nil); err != nil {
				if errors.Is(err, ErrSandboxConflict) {
					continue
				}
				sp.log.Warn("take the suspend annotation off a restored Sandbox", "namespace", ref.Namespace, "name", ref.Name, "error", err)
				return
			}
		}
		if unpinned := unpinTerms(obj.NodeSelectorTerms, sp.node); !termsEqual(unpinned, obj.NodeSelectorTerms) {
			if _, err = sp.api.SetNodeSelectorTerms(ctx, ref, rv, unpinned); err != nil {
				if errors.Is(err, ErrSandboxConflict) {
					continue
				}
				sp.log.Warn("take the node pin off a restored Sandbox", "namespace", ref.Namespace, "name", ref.Name, "error", err)
				return
			}
		}
		sp.shim.mu.Lock()
		cur, ok := sp.shim.recs.Suspended[suspendKey(ref)]
		if ok && cur.Snapshot == rec.Snapshot {
			delete(sp.shim.recs.Suspended, suspendKey(ref))
			if c := sp.shim.recs.byPod(ref.Namespace, ref.Name); c != nil && c.Handler == rec.Handler {
				c.StaleSnapshots = append(c.StaleSnapshots, rec.Snapshot)
				ok = false
			}
		}
		if err := sp.shim.save(); err != nil {
			sp.log.Warn("save records", "error", err)
		}
		sp.shim.mu.Unlock()
		if ok {
			sp.deleteSnapshot(ctx, ref, rec)
		}
		sp.event(ctx, ref, obj.UID, ReasonSuspendSnapshotRestored, "the Pod's VM was restored from suspend snapshot "+rec.Snapshot.ID+"; the Sandbox is no longer pinned to node "+sp.node, false)
		return
	}
}

// drop deletes a suspend snapshot no Sandbox will be restored from and its
// record.
func (sp *Suspender) drop(ctx context.Context, ref nodeapi.Sandbox, rec suspendSnapshot) {
	if !sp.deleteSnapshot(ctx, ref, rec) {
		return
	}
	sp.shim.mu.Lock()
	defer sp.shim.mu.Unlock()
	if cur, ok := sp.shim.recs.Suspended[suspendKey(ref)]; ok && cur.Snapshot == rec.Snapshot {
		delete(sp.shim.recs.Suspended, suspendKey(ref))
		if err := sp.shim.save(); err != nil {
			sp.log.Warn("save records", "error", err)
		}
	}
	sp.log.Info("deleted a suspend snapshot no Sandbox names", "namespace", ref.Namespace, "name", ref.Name, "snapshot", rec.Snapshot.ID)
}

func (sp *Suspender) deleteSnapshot(ctx context.Context, ref nodeapi.Sandbox, rec suspendSnapshot) bool {
	runtime, ok := sp.shim.runtimes[rec.Handler]
	if !ok {
		sp.log.Warn("a suspend snapshot is on a handler this node does not serve", "namespace", ref.Namespace, "name", ref.Name, "handler", rec.Handler)
		return false
	}
	if err := deleteSnapshot(ctx, runtime, rec.Snapshot); err != nil {
		sp.log.Warn("delete a suspend snapshot", "namespace", ref.Namespace, "name", ref.Name, "snapshot", rec.Snapshot.ID, "error", err)
		return false
	}
	return true
}

// pinTerms answers terms with each term also requiring the node named node,
// so the Pod is scheduled there and still by every term it had: a node
// affinity's terms are ORed and a term's requirements ANDed. A term's own
// requirement on the node's name is replaced. No terms is one term that
// requires the node.
func pinTerms(terms []corev1.NodeSelectorTerm, node string) []corev1.NodeSelectorTerm {
	pin := corev1.NodeSelectorRequirement{Key: nodeNameField, Operator: corev1.NodeSelectorOpIn, Values: []string{node}}
	if len(terms) == 0 {
		return []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{pin}}}
	}
	out := make([]corev1.NodeSelectorTerm, len(terms))
	for i, t := range terms {
		out[i] = *t.DeepCopy()
		out[i].MatchFields = append(slices.DeleteFunc(out[i].MatchFields, func(r corev1.NodeSelectorRequirement) bool { return r.Key == nodeNameField }), pin)
	}
	return out
}

// unpinTerms answers terms without the requirement pinTerms adds for node,
// dropping a term that requires nothing else.
func unpinTerms(terms []corev1.NodeSelectorTerm, node string) []corev1.NodeSelectorTerm {
	var out []corev1.NodeSelectorTerm
	for _, t := range terms {
		t = *t.DeepCopy()
		t.MatchFields = slices.DeleteFunc(t.MatchFields, func(r corev1.NodeSelectorRequirement) bool {
			return r.Key == nodeNameField && r.Operator == corev1.NodeSelectorOpIn && slices.Equal(r.Values, []string{node})
		})
		if len(t.MatchFields) == 0 {
			t.MatchFields = nil
		}
		if len(t.MatchExpressions) > 0 || len(t.MatchFields) > 0 {
			out = append(out, t)
		}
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
