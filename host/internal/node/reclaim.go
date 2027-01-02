package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// DefaultReclaimInterval is how often the Reclaimer looks at what the node's
// micad holds.
const DefaultReclaimInterval = time.Minute

// ReasonReclaimed is the reason of the Node event each reclaim records.
const ReasonReclaimed = "Reclaimed"

// What holds a Machine's root disk or a snapshot on the node's disk, the
// values of DiskHolder (ADR 0176).
const (
	// holderMachine is a Machine's root disk, of a Pod the node agent holds.
	holderMachine = "Machine"
	// holderNodeSnapshot is a VM's snapshot while it sleeps on the node's
	// disk (ADR 0167).
	holderNodeSnapshot = ReasonNodeSnapshot
	// holderSandboxSnapshot is a SandboxSnapshot's snapshot (ADR 0169).
	holderSandboxSnapshot = "SandboxSnapshot"
	// holderTemplate is a template snapshot (ADR 0172).
	holderTemplate = "Template"
	// holderUnowned is what the node agent named and nothing holds any
	// more, waiting out the grace before it is reclaimed.
	holderUnowned = "Unowned"
	// holderOther is what the node agent did not name, which it never
	// reclaims.
	holderOther = "Other"
)

// diskHolders are the holders DiskUsage reports, each every time, and
// reclaimedHolders those Reclaimed counts.
var (
	diskHolders      = []string{holderMachine, holderNodeSnapshot, holderSandboxSnapshot, holderTemplate, holderUnowned, holderOther}
	reclaimedHolders = []string{holderMachine, holderNodeSnapshot, holderSandboxSnapshot, holderTemplate}
)

// EventRecorder records a Kubernetes Event of type Normal on a Node.
type EventRecorder interface {
	RecordNodeEvent(ctx context.Context, node, reason, message string) error
}

// ReclaimOptions configure a Reclaimer.
type ReclaimOptions struct {
	// Grace is how long something stays found with no owner, pass after
	// pass, before it is reclaimed; it must be above zero.
	Grace time.Duration
	// Interval is how often a pass runs; zero is DefaultReclaimInterval.
	Interval time.Duration
	// Node is the node's name, which each reclaim's event is recorded on;
	// empty records none.
	Node string
}

// Reclaimer deletes from the micad of each handler what the node agent made
// and nothing owns any more, once it has gone unowned for the grace: the VM
// and snapshots of a Pod the API server no longer has, a Machine or snapshot
// no record holds, the snapshot of a SandboxSnapshot gone, and a template
// snapshot whose SandboxTemplate is gone, no longer annotated or changed.
// Each reclaim is logged and recorded as an event on the Node, and the bytes
// each holder keeps on the node's disk are reported (ADR 0034, ADR 0118
// items 2 and 8, ADR 0176).
type Reclaimer struct {
	shim      *Shim
	pods      PodReader
	snapshots SnapshotResources
	templates TemplateReader
	events    EventRecorder
	opts      ReclaimOptions
	log       *slog.Logger
	now       func() time.Time

	mu sync.Mutex
	// since is when each candidate was first found unowned, by its key, in
	// an unbroken run of passes.
	since map[string]time.Time
	// usage is the bytes of the last pass by holder, and reclaimed the
	// count of reclaims by holder.
	usage     map[string]int64
	reclaimed map[string]int64
	// works are the reclaims under way, each candidate's on its own.
	works apart[string]
}

// NewReclaimer answers the Reclaimer of shim's handlers, which reads owners
// from the API server through pods, snapshots and templates and records each
// reclaim on events, which may be nil.
func NewReclaimer(shim *Shim, pods PodReader, snapshots SnapshotResources, templates TemplateReader, events EventRecorder, opts ReclaimOptions, log *slog.Logger) (*Reclaimer, error) {
	if opts.Grace <= 0 {
		return nil, fmt.Errorf("the grace before a reclaim is %s, not above zero", opts.Grace)
	}
	if opts.Interval == 0 {
		opts.Interval = DefaultReclaimInterval
	}
	r := &Reclaimer{
		shim: shim, pods: pods, snapshots: snapshots, templates: templates, events: events, opts: opts, log: log, now: time.Now,
		since: map[string]time.Time{}, usage: map[string]int64{}, reclaimed: map[string]int64{},
	}
	shim.reclaimer.Store(r)
	return r, nil
}

// Run looks every interval until ctx ends, then waits for the reclaims it
// started.
func (r *Reclaimer) Run(ctx context.Context) {
	defer r.works.wait()
	tick := time.NewTicker(r.opts.Interval)
	defer tick.Stop()
	for {
		r.look(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// candidate is one thing found with no owner: a Machine, a snapshot, a
// template record, or a Pod's records.
type candidate struct {
	holder  string
	handler string
	// id is the Machine's or snapshot's identifier, or for a Pod the
	// sandbox record's.
	id     string
	digest string
	bytes  uint64
	// machine says id is a Machine's.
	machine bool
	// template is the key of a template record whose SandboxTemplate is
	// gone or changed.
	template string
	// podUID is the Pod's uid, for a Pod the API server no longer has.
	podUID string
	pod    bool
}

func (c candidate) key() string {
	switch {
	case c.pod:
		return "pod/" + c.id + "/" + c.podUID
	case c.template != "":
		return "template/" + c.template
	case c.machine:
		return "machine/" + c.handler + "/" + c.id
	}
	return "snapshot/" + c.handler + "/" + c.id
}

// listing is what one handler's micad lists.
type listing struct {
	machines  []*v1alpha2.Machine
	snapshots []*v1alpha2.Snapshot
}

// owners is what holds the node agent's Machines and snapshots, read from
// the API server; a list that could not be read leaves its kind held.
type owners struct {
	// sandboxSnapshots are the identifiers of the SandboxSnapshots the API
	// server has; nil when they could not be listed.
	sandboxSnapshots map[string]bool
	// staleTemplates are the keys of the template records whose
	// SandboxTemplate is gone, no longer annotated or changed.
	staleTemplates map[string]bool
	// gonePods are the sandbox records whose Pod the API server no longer
	// has, by record id, to the uid recorded.
	gonePods map[string]string
}

// look lists each handler's micad, then reads the owners from the API server,
// so an owner made after the listing is seen; finds what is unowned; and
// starts the reclaim of what has been unowned for the grace.
func (r *Reclaimer) look(ctx context.Context) {
	listed := r.list(ctx)
	own := r.readOwners(ctx)
	found, usage := r.shim.unowned(listed, own)
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	since := map[string]time.Time{}
	// The reclaims start under r.mu: one that ended since the listing has taken
	// its candidate out of r.since, so what it reclaimed is not due again.
	for _, c := range found {
		first, ok := r.since[c.key()]
		if !ok {
			first = now
		}
		since[c.key()] = first
		if now.Sub(first) >= r.opts.Grace {
			r.works.start(c.key(), func() { r.reclaim(ctx, c, own, now.Sub(first)) })
		}
	}
	r.since, r.usage = since, usage
}

// reclaim reclaims c, unowned for so long, and records it.
func (r *Reclaimer) reclaim(ctx context.Context, c candidate, own owners, unowned time.Duration) {
	done, err := r.shim.reclaim(ctx, c, own)
	if err != nil {
		r.log.Warn("reclaim", "holder", c.holder, "handler", c.handler, "id", c.id, "error", err)
		return
	}
	if !done {
		return
	}
	r.mu.Lock()
	r.reclaimed[c.holder]++
	delete(r.since, c.key())
	r.mu.Unlock()
	r.record(ctx, c, unowned)
}

// record logs a reclaim and records it as an event on the Node.
func (r *Reclaimer) record(ctx context.Context, c candidate, unowned time.Duration) {
	what := "the " + c.holder + " snapshot " + c.id
	switch {
	case c.pod:
		what = "the VM and snapshots of the deleted Pod of sandbox " + c.id
	case c.machine:
		what = "the Machine " + c.id + " and its root disk"
	}
	message := fmt.Sprintf("reclaimed %s from handler %s, %d bytes, unowned for %s", what, c.handler, c.bytes, unowned.Round(time.Second))
	r.log.Info(message, "holder", c.holder, "handler", c.handler, "id", c.id, "bytes", c.bytes)
	if r.events == nil || r.opts.Node == "" {
		return
	}
	if err := r.events.RecordNodeEvent(ctx, r.opts.Node, ReasonReclaimed, message); err != nil {
		r.log.Warn("record the reclaim's event on the Node", "node", r.opts.Node, "error", err)
	}
}

// list answers what each handler's micad lists; a handler whose list fails is
// left out of the pass.
func (r *Reclaimer) list(ctx context.Context) map[string]listing {
	out := map[string]listing{}
	for _, handler := range slices.Sorted(maps.Keys(r.shim.runtimes)) {
		runtime := r.shim.runtimes[handler]
		machines, err := runtime.ListMachines(ctx, &v1alpha2.ListMachinesRequest{})
		if err != nil {
			r.log.Warn("list the handler's Machines", "handler", handler, "error", err)
			continue
		}
		snapshots, err := runtime.ListSnapshots(ctx, &v1alpha2.ListSnapshotsRequest{})
		if err != nil {
			r.log.Warn("list the handler's snapshots", "handler", handler, "error", err)
			continue
		}
		out[handler] = listing{machines: machines.GetMachines(), snapshots: snapshots.GetSnapshots()}
	}
	return out
}

// readOwners reads from the API server what owns the node agent's Machines
// and snapshots. Whatever cannot be read is taken as owned this pass.
func (r *Reclaimer) readOwners(ctx context.Context) owners {
	own := owners{staleTemplates: map[string]bool{}, gonePods: map[string]string{}}
	if all, err := r.snapshots.SandboxSnapshots(ctx); err != nil {
		r.log.Warn("list SandboxSnapshots: no SandboxSnapshot's snapshot is reclaimed this pass", "error", err)
	} else {
		own.sandboxSnapshots = map[string]bool{}
		for i := range all {
			own.sandboxSnapshots[snapshotIDOf(&all[i])] = true
		}
	}
	s := r.shim
	s.mu.Lock()
	templates := map[string]templateSnapshot{}
	for key, held := range s.recs.Templates {
		templates[key] = *held
	}
	pods := map[string]pod{}
	for id, c := range s.recs.Containers {
		if c.Kind == kindSandbox && c.Pod.Namespace != "" && c.Pod.Name != "" {
			pods[id] = c.Pod
		}
	}
	s.mu.Unlock()
	for key, held := range templates {
		if r.templateStale(ctx, held) {
			own.staleTemplates[key] = true
		}
	}
	for id, p := range pods {
		got, err := r.pods.Pod(ctx, p.Namespace, p.Name)
		switch {
		case errors.Is(err, ErrPodNotFound):
			own.gonePods[id] = p.UID
		case err != nil:
			r.log.Warn("read a held Pod", "namespace", p.Namespace, "name", p.Name, "error", err)
		case p.UID != "" && got.UID != p.UID:
			own.gonePods[id] = p.UID
		}
	}
	return own
}

// templateStale says whether a template snapshot was made by another key form,
// drivers or default kernel than its handler's now, or its SandboxTemplate is
// gone, no longer annotated, or of another generation than the snapshot's.
func (r *Reclaimer) templateStale(ctx context.Context, held templateSnapshot) bool {
	if runtime, ok := r.shim.runtimes[held.Handler]; ok {
		info, err := runtime.GetRuntimeInfo(ctx, &v1alpha2.GetRuntimeInfoRequest{})
		if err != nil {
			r.log.Warn("read a template snapshot's handler", "template", held.Template, "handler", held.Handler, "error", err)
			return false
		}
		if held.Made != templatesMadeBy(info) {
			return true
		}
	}
	namespace, name, ok := strings.Cut(held.Template, "/")
	if !ok {
		return false
	}
	tmpl, err := r.templates.SandboxTemplate(ctx, namespace, name)
	switch {
	case errors.Is(err, ErrTemplateNotFound):
		return true
	case err != nil:
		r.log.Warn("read a template snapshot's SandboxTemplate", "template", held.Template, "error", err)
		return false
	}
	return tmpl.Annotations[workspaceapi.AnnotationTemplateSnapshot] != "true" || held.Generation != 0 && tmpl.Generation != held.Generation
}

// nodeSnapshotID matches the identifier a VM's snapshot to the node's disk
// takes, <container>-s<n>, to the container of the Machine it was taken
// from, <container> or <container>-r<n>.
var nodeSnapshotID = regexp.MustCompile(`^(.+)-s[0-9]+$`)

func isNodeSnapshot(snap *v1alpha2.Snapshot) bool {
	m := nodeSnapshotID.FindStringSubmatch(snap.GetId())
	if m == nil {
		return false
	}
	machine := snap.GetMachineId()
	if machine == m[1] {
		return true
	}
	rest, ok := strings.CutPrefix(machine, m[1]+"-r")
	return ok && rest != "" && strings.Trim(rest, "0123456789") == ""
}

// heldIDs is what the records hold on micad, by handler and identifier.
type heldIDs struct {
	machines, snapshots map[string]bool
}

func heldKey(handler, id string) string { return handler + "/" + id }

// heldLocked answers what the records hold. The caller holds s.mu.
func (s *Shim) heldLocked() heldIDs {
	h := heldIDs{machines: map[string]bool{}, snapshots: map[string]bool{}}
	for _, c := range s.recs.Containers {
		if c.Kind != kindSandbox {
			continue
		}
		h.machines[heldKey(c.Handler, c.MachineID)] = true
		var refs []snapshotRef
		if c.Disk != nil {
			if c.Disk.Restoring != "" {
				h.machines[heldKey(c.Handler, c.Disk.Restoring)] = true
			}
			refs = append(refs, c.Disk.Snapshot)
		}
		refs = append(refs, c.StaleSnapshots...)
		if c.FromSnapshot != nil {
			refs = append(refs, *c.FromSnapshot)
		}
		if c.FromTemplate != nil {
			refs = append(refs, c.FromTemplate.Snapshot)
		}
		for _, ref := range refs {
			h.snapshots[heldKey(c.Handler, ref.ID)] = true
		}
	}
	for _, t := range s.recs.Templates {
		h.snapshots[heldKey(t.Handler, t.Snapshot.ID)] = true
	}
	for _, sp := range s.recs.Suspended {
		h.snapshots[heldKey(sp.Handler, sp.Snapshot.ID)] = true
	}
	return h
}

// unowned answers what the node agent named and nothing owns, and the bytes
// each holder keeps on the node's disk, from what each handler listed.
func (s *Shim) unowned(listed map[string]listing, own owners) ([]candidate, map[string]int64) {
	making := s.templatesMaking()
	s.mu.Lock()
	defer s.mu.Unlock()
	held := s.heldLocked()
	usage := map[string]int64{}
	add := func(holder string, bytes uint64) { usage[holder] += int64(min(bytes, 1<<62)) }
	sizes := map[string]uint64{}
	var found []candidate
	for _, handler := range slices.Sorted(maps.Keys(listed)) {
		for _, m := range listed[handler].machines {
			sizes[heldKey(handler, m.GetId())] = m.GetRootDiskBytes()
			_, ours := m.GetAnnotations()[annotationSandboxID]
			switch {
			case !ours:
				add(holderOther, m.GetRootDiskBytes())
			case held.machines[heldKey(handler, m.GetId())] || making[m.GetId()]:
				add(holderMachine, m.GetRootDiskBytes())
			default:
				add(holderUnowned, m.GetRootDiskBytes())
				found = append(found, candidate{holder: holderMachine, handler: handler, id: m.GetId(), bytes: m.GetRootDiskBytes(), machine: true})
			}
		}
		for _, snap := range listed[handler].snapshots {
			sizes[heldKey(handler, snap.GetId())] = snap.GetSizeBytes()
			holder := snapshotHolder(snap)
			id := snap.GetId()
			switch {
			case holder == holderOther:
				add(holderOther, snap.GetSizeBytes())
			case held.snapshots[heldKey(handler, id)] || making[id],
				holder == holderSandboxSnapshot && (own.sandboxSnapshots == nil || own.sandboxSnapshots[id]):
				add(holder, snap.GetSizeBytes())
			default:
				add(holderUnowned, snap.GetSizeBytes())
				found = append(found, candidate{holder: holder, handler: handler, id: id, digest: snap.GetDigest(), bytes: snap.GetSizeBytes()})
			}
		}
	}
	for key := range own.staleTemplates {
		t, ok := s.recs.Templates[key]
		if !ok {
			continue
		}
		found = append(found, candidate{holder: holderTemplate, handler: t.Handler, id: t.Snapshot.ID, digest: t.Snapshot.Digest, template: key, bytes: sizes[heldKey(t.Handler, t.Snapshot.ID)]})
	}
	for id, uid := range own.gonePods {
		sandbox, ok := s.recs.Containers[id]
		if !ok || sandbox.Pod.UID != uid {
			continue
		}
		c := candidate{holder: holderMachine, handler: sandbox.Handler, id: id, podUID: uid, pod: true}
		c.bytes = sizes[heldKey(sandbox.Handler, sandbox.MachineID)]
		for _, ref := range sandbox.ownSnapshots() {
			c.bytes += sizes[heldKey(sandbox.Handler, ref.ID)]
		}
		found = append(found, c)
	}
	return found, usage
}

// ownSnapshots answers the snapshots a container's records hold that go
// with it: its node-disk snapshot, unless the template's, and its stale ones.
func (c *container) ownSnapshots() []snapshotRef {
	refs := slices.Clone(c.StaleSnapshots)
	if c.Disk != nil && !c.Disk.Template {
		refs = append(refs, c.Disk.Snapshot)
	}
	return refs
}

// templatesMaking answers the template Machines and snapshots the
// Templates are making, none outside a cluster.
func (s *Shim) templatesMaking() map[string]bool {
	s.mu.Lock()
	t := s.templates
	s.mu.Unlock()
	return t.making()
}

// snapshotHolder answers what a snapshot is by the identifier the node agent
// gave it, or holderOther for one it did not name.
func snapshotHolder(snap *v1alpha2.Snapshot) string {
	switch {
	case strings.HasPrefix(snap.GetId(), "sandbox-snapshot-"):
		return holderSandboxSnapshot
	case strings.HasPrefix(snap.GetId(), "template-"):
		return holderTemplate
	case isNodeSnapshot(snap):
		return holderNodeSnapshot
	}
	return holderOther
}

// reclaim deletes what c names if, checked again under the records' lock,
// nothing has come to own it, and answers whether it did. A template
// snapshot some container still waits to be restored from is kept. micad is
// called outside s.mu, so no shim call waits on its answers.
func (s *Shim) reclaim(ctx context.Context, c candidate, own owners) (bool, error) {
	if c.pod {
		return s.reclaimPod(ctx, c.id, c.podUID)
	}
	making := s.templatesMaking()
	runtime := s.runtimes[c.handler]
	s.mu.Lock()
	if c.template != "" {
		held, ok := s.recs.Templates[c.template]
		if !ok || s.waitsOn(held.Snapshot) {
			s.mu.Unlock()
			return false, nil
		}
		ref := held.Snapshot
		s.mu.Unlock()
		if err := deleteSnapshot(ctx, runtime, ref); err != nil {
			return false, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.recs.Templates[c.template] == held {
			delete(s.recs.Templates, c.template)
		}
		return true, s.save()
	}
	held := s.heldLocked()
	s.mu.Unlock()
	if making[c.id] {
		return false, nil
	}
	if c.machine {
		if held.machines[heldKey(c.handler, c.id)] {
			return false, nil
		}
		return true, endMachine(ctx, runtime, c.id)
	}
	if held.snapshots[heldKey(c.handler, c.id)] || c.holder == holderSandboxSnapshot && own.sandboxSnapshots[c.id] {
		return false, nil
	}
	return true, deleteSnapshot(ctx, runtime, snapshotRef{ID: c.id, Digest: c.digest})
}

// deleteSnapshot deletes a snapshot on micad; one already gone is deleted.
func deleteSnapshot(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, ref snapshotRef) error {
	_, err := runtime.DeleteSnapshot(ctx, &v1alpha2.DeleteSnapshotRequest{SnapshotId: ref.ID, SnapshotDigest: ref.Digest})
	if err != nil && v1alpha2.KindOf(err) != v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND {
		return runtimeError("delete snapshot "+ref.ID, err)
	}
	return nil
}

// reclaimPod ends the VM of the Pod whose sandbox record is sandboxID, still
// of the Pod uid, deletes its snapshots and drops its records, as a Delete
// the shim never called would. micad is called outside s.mu, with the VM
// held turning, so it is neither woken nor paused meanwhile, and its
// container busy, so no Start or Delete of it runs meanwhile; what was ended
// is recorded on return, an error's included.
func (s *Shim) reclaimPod(ctx context.Context, sandboxID, uid string) (bool, error) {
	s.mu.Lock()
	sandbox, ok := s.recs.Containers[sandboxID]
	s.mu.Unlock()
	if !ok || sandbox.Pod.UID != uid {
		return false, nil
	}
	defer s.sleep.turning(sandboxID)()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.recs.Containers[sandboxID] != sandbox {
		// The records changed while the VM's turning lock was waited on:
		// the next pass looks again. A sandbox deleted meanwhile leaves no
		// sleep entry the lock made.
		s.sleep.drop(sandboxID)
		return false, nil
	}
	k := procKey{sandboxID, ""}
	if s.busy[k] != "" {
		// A Start or a Delete waits on micad for this VM: it is theirs.
		return false, nil
	}
	s.busy[k] = "being reclaimed"
	runtime, machineID := s.runtimes[sandbox.Handler], sandbox.MachineID
	var disk *diskSleep
	if sandbox.Disk != nil {
		d := *sandbox.Disk
		disk = &d
	}
	stale := slices.Clone(sandbox.StaleSnapshots)
	s.mu.Unlock()
	ended, left, err := dropDiskSleep(ctx, runtime, machineID, disk, stale)
	if err == nil {
		if err = endMachine(ctx, runtime, machineID); err != nil {
			err = runtimeError("end machine "+machineID, err)
		}
	}
	s.mu.Lock()
	delete(s.busy, k)
	if ended {
		sandbox.Disk = nil
	}
	sandbox.StaleSnapshots = left
	if err != nil {
		return false, err
	}
	for _, c := range s.recs.containersOf(sandboxID) {
		for id, p := range c.Execs {
			s.stop(c.ID, id, p, exitCutShort)
		}
		s.stop(c.ID, "", c.Proc, exitVMFaulted)
		delete(s.recs.Containers, c.ID)
	}
	for id, p := range sandbox.Execs {
		s.stop(sandboxID, id, p, exitCutShort)
	}
	s.stop(sandboxID, "", sandbox.Proc, exitVMFaulted)
	delete(s.recs.Containers, sandboxID)
	s.sleep.drop(sandboxID)
	return true, s.save()
}

// diskUsage answers the bytes of each holder at the last pass, and the
// reclaims of each holder so far; zero before the first pass.
func (r *Reclaimer) diskUsage() (usage, reclaimed map[string]int64) {
	if r == nil {
		return nil, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.usage), maps.Clone(r.reclaimed)
}
