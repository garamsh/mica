package node

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/garamsh/mvmd/lib/nodeapi"
	v1alpha2 "github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mvmd/lib/workspaceapi"
)

// The agent-sandbox marks the node agent reads: the SandboxTemplate a
// Sandbox was made from, and the label a warm pool's Sandbox carries until a
// SandboxClaim adopts it.
const (
	annotationTemplateRef = "agents.x-k8s.io/sandbox-template-ref"
	labelWarmPool         = "agents.x-k8s.io/warm-pool-sandbox"
	// annotationPlugins is ADR 0122's plugin list, whose baked plugins are
	// part of a template's key.
	annotationPlugins = "sandbox.garam.sh/plugins"
)

// identityRelease is the release of the runtime API whose Restore Machine
// takes a hostname, so a restored guest takes a new identity.
const identityRelease = 6

// DefaultTemplateInterval is how often the Templates look for claimed warm
// pool Sandboxes and template snapshots to make or delete.
const DefaultTemplateInterval = time.Second

// templateReadyTimeout bounds the wait for a template VM's guest to be ready.
const templateReadyTimeout = 5 * time.Minute

// causeWarmPool is why a warm pool's VM waits on the node's disk.
const causeWarmPool = "WarmPool"

// ErrTemplateNotFound is a SandboxTemplate the API server does not hold.
var ErrTemplateNotFound = errors.New("sandbox template not found")

// TemplateObject is what the node agent reads of a SandboxTemplate.
type TemplateObject struct {
	Annotations map[string]string
	// Generation is the template's metadata.generation, which a change of
	// its spec raises.
	Generation int64
}

// TemplateReader reads a SandboxTemplate (extensions.agents.x-k8s.io).
type TemplateReader interface {
	SandboxTemplate(ctx context.Context, namespace, name string) (TemplateObject, error)
}

// templateJob is a template VM to boot and snapshot: the parameters every
// Sandbox of the template would boot with, and the plugins baked into it.
type templateJob struct {
	key, template, handler string
	proc                   *ociProcess
	env                    map[string]string
	probes                 []*v1alpha2.Probe
	size                   machineSize
	repository, digest     string
	// generation is the SandboxTemplate's when the job was queued.
	generation int64
	// baked are the plugins merged into the template's VM before its
	// snapshot, in the list's order (ADR 0184).
	baked []readyPlugin
}

// TemplateOptions is how the Templates make and keep template snapshots.
type TemplateOptions struct {
	// Interval zero is DefaultTemplateInterval.
	Interval time.Duration
	// Plugins holds the node's plugins, which a template's snapshot bakes;
	// nil bakes none.
	Plugins *Plugins
	// DiskBudget is the most bytes the node's template snapshots hold
	// together, the least used dropped first past it; zero is no budget.
	DiskBudget uint64
}

// Templates restores each new Sandbox of a SandboxTemplate annotated with
// AnnotationTemplateSnapshot from a snapshot of the template the node made
// once, and wakes a warm pool's Sandbox once a claim adopts it (ADR 0172).
type Templates struct {
	shim      *Shim
	sandboxes SandboxWriter
	templates TemplateReader
	plugins   *Plugins
	budget    uint64
	interval  time.Duration
	log       *slog.Logger
	now       func() time.Time

	mu      sync.Mutex
	pending map[string]templateJob
	// asks holds when each key was asked for by a container's create in the
	// last day; prebakes the combinations a template's sandbox.garam.sh/prebake
	// lists that wait for their plugins' pulls.
	asks     map[string][]time.Time
	prebakes map[string]prebake
}

// NewTemplates answers the Templates of shim's VMs and has shim start a
// Sandbox of an annotated template from its snapshot.
func NewTemplates(shim *Shim, sandboxes SandboxWriter, templates TemplateReader, opts TemplateOptions, log *slog.Logger) *Templates {
	if opts.Interval == 0 {
		opts.Interval = DefaultTemplateInterval
	}
	t := &Templates{
		shim: shim, sandboxes: sandboxes, templates: templates, plugins: opts.Plugins, budget: opts.DiskBudget, interval: opts.Interval, log: log, now: time.Now,
		pending: map[string]templateJob{}, asks: map[string][]time.Time{}, prebakes: map[string]prebake{},
	}
	shim.mu.Lock()
	shim.templates = t
	shim.mu.Unlock()
	return t
}

// Run makes a pass every interval until ctx ends.
func (t *Templates) Run(ctx context.Context) {
	tick := time.NewTicker(t.interval)
	defer tick.Stop()
	for {
		t.pass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// pass wakes the claimed warm pool VMs, queues the prebaked combinations
// whose plugins are pulled, makes one pending template snapshot, deletes the
// superseded ones no VM waits on and keeps the rest within the disk budget.
func (t *Templates) pass(ctx context.Context) {
	for _, sandbox := range t.pooled() {
		obj, err := t.sandboxes.Sandbox(ctx, sandbox.ref)
		if err != nil && !errors.Is(err, ErrSandboxNotFound) {
			t.log.Warn("read a warm pool's Sandbox", "sandbox", sandbox.ref, "error", err)
			continue
		}
		if _, pooled := obj.Labels[labelWarmPool]; pooled && err == nil {
			continue
		}
		if err := t.shim.wakeFor(ctx, sandbox.container); err != nil {
			t.log.Warn("restore a claimed Sandbox from its template snapshot", "sandbox", sandbox.ref, "error", err)
		}
	}
	t.resolvePrebakes(ctx)
	t.keepPresent(ctx)
	if job, ok := t.next(); ok {
		if err := t.make(ctx, job); err != nil {
			t.log.Warn("make a template snapshot", "template", job.template, "key", job.key, "error", err)
		}
		t.mu.Lock()
		delete(t.pending, job.key)
		t.mu.Unlock()
	}
	t.dropSuperseded(ctx)
	t.keepWithinBudget(ctx)
}

type pooledVM struct {
	ref       nodeapi.Sandbox
	container string
}

// pooled lists the containers whose VM waits on the node's disk as a warm
// pool's.
func (t *Templates) pooled() []pooledVM {
	s := t.shim
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []pooledVM
	for _, id := range slices.Sorted(maps.Keys(s.recs.Containers)) {
		c := s.recs.Containers[id]
		if c.FromTemplate == nil || !c.FromTemplate.Pooled || c.Disk == nil || c.Proc.Status != statusRunning {
			continue
		}
		if sandbox, ok := s.recs.Containers[c.SandboxID]; ok && sandbox.Pod.Name != "" {
			out = append(out, pooledVM{ref: nodeapi.Sandbox{Namespace: sandbox.Pod.Namespace, Name: sandbox.Pod.Name}, container: c.ID})
		}
	}
	return out
}

// making answers the identifiers of the template Machines and snapshots
// queued or being made, which no record holds yet.
func (t *Templates) making() map[string]bool {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	ids := map[string]bool{}
	for key := range t.pending {
		ids[templateID(key)] = true
		ids[templateID(key)+bootSnapshotSuffix] = true
	}
	return ids
}

func (t *Templates) next() (templateJob, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, key := range slices.Sorted(maps.Keys(t.pending)) {
		return t.pending[key], true
	}
	return templateJob{}, false
}

// start answers how a new container of a Sandbox starts from a template
// snapshot, or nil when it boots: the Sandbox names no template, the template
// is not annotated, the handler's mvmd cannot give a restore a new identity,
// or the node has no snapshot of the template yet, which it is then asked to
// make. A Sandbox whose plugins bake (ADR 0184) is restored from the snapshot
// of its combination when the node holds one; while it does not, the
// combination is queued when the template prebakes it or it is the third ask
// in a day, and the Sandbox is restored from the template's own snapshot, its
// plugins attached after, as every plugin of tools only is.
func (t *Templates) start(ctx context.Context, sandbox nodeapi.Sandbox, job templateJob) (*templateStart, error) {
	obj, err := t.sandboxes.Sandbox(ctx, sandbox)
	if err != nil {
		if errors.Is(err, ErrSandboxNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("read the Sandbox %s/%s: %w", sandbox.Namespace, sandbox.Name, err)
	}
	name := obj.Annotations[annotationTemplateRef]
	if name == "" {
		return nil, nil
	}
	tmpl, err := t.templates.SandboxTemplate(ctx, sandbox.Namespace, name)
	if errors.Is(err, ErrTemplateNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the SandboxTemplate %s/%s: %w", sandbox.Namespace, name, err)
	}
	if tmpl.Annotations[workspaceapi.AnnotationTemplateSnapshot] != "true" {
		return nil, nil
	}
	info, err := t.shim.runtimes[job.handler].GetRuntimeInfo(ctx, &v1alpha2.GetRuntimeInfoRequest{})
	if err != nil {
		return nil, fmt.Errorf("read runtime info: %w", err)
	}
	if info.GetRelease() < identityRelease {
		t.log.Warn("the Sandbox boots: the handler's mvmd serves a release of the runtime API before a restore's new identity", "sandbox", sandbox, "handler", job.handler, "release", info.GetRelease(), "needs", identityRelease)
		return nil, nil
	}
	job.template = sandbox.Namespace + "/" + name
	job.generation = tmpl.Generation
	if job.key, err = templateKey(job, info); err != nil {
		return nil, err
	}
	t.notePrebakes(job, info, tmpl.Annotations)
	base := job
	list, ok := obj.Annotations[annotationPlugins]
	if !ok {
		list, ok = tmpl.Annotations[annotationPlugins]
	}
	if wanted, err := parsePlugins(list); ok && err == nil {
		if job.baked, ok = t.bakedOf(wanted, info.GetRelease()); ok && len(job.baked) > 0 {
			if job.key, err = templateKey(job, info); err != nil {
				return nil, err
			}
		}
	}
	_, pooled := obj.Labels[labelWarmPool]
	if held, ok := t.held(job.key); ok {
		t.asked(job.key)
		return &templateStart{Key: job.key, Snapshot: held.Snapshot, Hostname: hostnameOf(sandbox.Name), MemoryBytes: held.MemoryBytes, Pooled: pooled}, nil
	}
	if len(job.baked) > 0 && t.asked(job.key) >= bakeAsks {
		t.queue(job)
	}
	held, ok := t.held(base.key)
	if !ok {
		t.queue(base)
		return nil, nil
	}
	t.asked(base.key)
	return &templateStart{Key: base.key, Snapshot: held.Snapshot, Hostname: hostnameOf(sandbox.Name), MemoryBytes: held.MemoryBytes, Pooled: pooled}, nil
}

// queue asks for job's template snapshot to be made, once.
func (t *Templates) queue(job templateJob) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, queued := t.pending[job.key]; !queued {
		t.pending[job.key] = job
	}
}

// held answers the template snapshot of key when the node holds it with
// every layer it baked in the plugin cache, and marks it used now.
func (t *Templates) held(key string) (*templateSnapshot, bool) {
	s := t.shim
	s.mu.Lock()
	defer s.mu.Unlock()
	held, ok := s.recs.Templates[key]
	if !ok || !t.present(held) {
		return nil, false
	}
	held.LastUsed = t.now()
	return held, true
}

// templateKey is the hex SHA-256 of everything a template's VM depends on:
// the handler, its drivers' versions and the Guest Agent they boot, the
// image, the run configuration, probes, vCPUs, memory and root disk every
// Sandbox of the template boots with, and the plugins baked into it (ADR 0122 item 7, ADR 0184). A change to
// any of them is another template snapshot; a plugin of tools only, attached
// after a restore, is none.
func templateKey(job templateJob, info *v1alpha2.GetRuntimeInfoResponse) (string, error) {
	var drivers []string
	for _, d := range info.GetDrivers() {
		drivers = append(drivers, d.GetDriver().GetName()+"@"+d.GetDriver().GetVersion()+"@"+d.GetCpuModel()+"@"+d.GetGuestAgentDigest())
	}
	var probes []json.RawMessage
	for _, p := range job.probes {
		raw, err := protojson.Marshal(p)
		if err != nil {
			return "", fmt.Errorf("encode a probe: %w", err)
		}
		probes = append(probes, raw)
	}
	raw, err := json.Marshal(struct {
		Template, Handler, Image, User, Cwd, Plugins string
		Drivers, Args                                []string
		Env                                          map[string]string
		Probes                                       []json.RawMessage
		CPUs                                         uint32
		MemoryBytes, RootDiskBytes                   uint64
	}{job.template, job.handler, job.repository + "@" + job.digest, job.proc.user(), job.proc.Cwd, combination(job.baked), drivers, job.proc.Args, job.env, probes,
		job.size.resources.GetCpuCount(), job.size.resources.GetMemoryBytes(), job.size.rootDiskBytes})
	if err != nil {
		return "", fmt.Errorf("encode the template's key: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// hostnameOf is a Pod's name as a hostname: its first DNS label, as
// Kubernetes gives a container.
func hostnameOf(pod string) string {
	name, _, _ := strings.Cut(pod, ".")
	if len(name) > 63 {
		name = strings.TrimRight(name[:63], "-")
	}
	return name
}

// templateID is the identifier of a template's Machine and snapshot.
func templateID(key string) string { return "template-" + key[:16] }

// make boots the template's VM, merges the plugins it bakes, waits for its
// guest to be ready, snapshots it, records the pages a restore of that
// snapshot touches into a second one (recordPages), ends it and records the
// snapshot with its size, superseding the older ones of the template's same
// combination.
func (t *Templates) make(ctx context.Context, job templateJob) error {
	runtime := t.shim.runtimes[job.handler]
	id := templateID(job.key)
	vm := &container{ID: id, MachineID: id, Handler: job.handler}
	if err := endMachine(ctx, runtime, id); err != nil {
		return err
	}
	if err := t.shim.createMachine(ctx, runtime, vm, job.proc, job.env, job.probes, job.size, job.repository, job.digest); err != nil {
		return err
	}
	defer func() {
		if err := endMachine(context.WithoutCancel(ctx), runtime, id); err != nil {
			t.log.Warn("end a template's machine", "machine", id, "error", err)
		}
	}()
	if _, err := runtime.StartMachine(ctx, &v1alpha2.StartMachineRequest{MachineId: id}); err != nil {
		return runtimeError("start machine "+id, err)
	}
	if err := bake(ctx, runtime, id, job.baked); err != nil {
		return err
	}
	m, err := t.ready(ctx, runtime, id)
	if err != nil {
		return err
	}
	boot := id + bootSnapshotSuffix
	first, err := runtime.SnapshotMachine(ctx, &v1alpha2.SnapshotMachineRequest{MachineId: id, SnapshotId: boot, RequestId: "snapshot-" + boot})
	if err != nil {
		return runtimeError("snapshot machine "+id, err)
	}
	snap, m := t.recordPages(ctx, runtime, id, snapshotRef{ID: first.GetSnapshotId(), Digest: first.GetDigest()}, m)
	size := snapshotSize(ctx, runtime, snap.ID)
	s := t.shim
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.recs.Templates == nil {
		s.recs.Templates = map[string]*templateSnapshot{}
	}
	for _, held := range s.recs.Templates {
		if held.Template == job.template && held.Combination == combination(job.baked) {
			held.Superseded = true
		}
	}
	s.recs.Templates[job.key] = &templateSnapshot{
		Template: job.template, Handler: job.handler, Snapshot: snap, MemoryBytes: m.GetResources().GetMemoryBytes(), Generation: job.generation,
		Combination: combination(job.baked), Plugins: bakedRecords(job.baked), SizeBytes: size, LastUsed: t.now(),
	}
	t.log.Info("made a template snapshot", "template", job.template, "snapshot", snap.ID)
	return s.save()
}

// bootSnapshotSuffix names the template's first snapshot, the one of its boot,
// after the template's own identifier.
const bootSnapshotSuffix = "-boot"

// recordPages restores the template's first snapshot into its Machine with a
// new identity, which has the handler's mvmd record the pages the restored
// guest touches, waits until that guest is ready and snapshots it again, so
// that the template snapshot carries those pages for every restore of it to
// fetch ahead (ADR 0181). It answers the second snapshot, and the Machine as
// it was ready, once the first is deleted. A step that fails leaves the first
// snapshot as the template's, with the booted Machine, since a snapshot that
// carries no page list is still restored, only without the head start.
func (t *Templates) recordPages(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, id string, first snapshotRef, booted *v1alpha2.Machine) (snapshotRef, *v1alpha2.Machine) {
	err := endMachine(ctx, runtime, id)
	if err == nil {
		_, err = runtime.RestoreMachine(ctx, &v1alpha2.RestoreMachineRequest{MachineId: id, RequestId: "restore-" + id, SnapshotId: first.ID, SnapshotDigest: first.Digest, Hostname: hostnameOf(id)})
		if err != nil {
			err = runtimeError("restore machine "+id, err)
		}
	}
	var m *v1alpha2.Machine
	if err == nil {
		m, err = t.ready(ctx, runtime, id)
	}
	var snap *v1alpha2.SnapshotMachineResponse
	if err == nil {
		snap, err = runtime.SnapshotMachine(ctx, &v1alpha2.SnapshotMachineRequest{MachineId: id, SnapshotId: id, RequestId: "snapshot-" + id})
		if err != nil {
			err = runtimeError("snapshot machine "+id, err)
		}
	}
	if err != nil {
		t.log.Warn("the template snapshot carries no page list to fetch ahead: its boot's snapshot is kept", "machine", id, "snapshot", first.ID, "error", err)
		return first, booted
	}
	if _, err := runtime.DeleteSnapshot(ctx, &v1alpha2.DeleteSnapshotRequest{SnapshotId: first.ID, SnapshotDigest: first.Digest}); err != nil {
		t.log.Warn("delete a template's boot snapshot, which the reclaimer takes later", "snapshot", first.ID, "error", err)
	}
	return snapshotRef{ID: snap.GetSnapshotId(), Digest: snap.GetDigest()}, m
}

// ready waits until the template's Machine runs and every probe of it passes.
func (t *Templates) ready(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, id string) (*v1alpha2.Machine, error) {
	ctx, cancel := context.WithTimeout(ctx, templateReadyTimeout)
	defer cancel()
	for {
		resp, err := runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: id})
		if err != nil {
			return nil, runtimeError("inspect machine "+id, err)
		}
		m := resp.GetMachine()
		if m.GetState() != v1alpha2.MachineState_MACHINE_STATE_RUNNING {
			return nil, fmt.Errorf("the template's machine %s is %s, not running", id, m.GetState())
		}
		if !slices.ContainsFunc(m.GetProbes(), func(p *v1alpha2.ProbeResult) bool {
			return p.GetStatus() != v1alpha2.ProbeStatus_PROBE_STATUS_PASSING
		}) {
			return m, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("the template's guest was not ready within %s: %w", templateReadyTimeout, ctx.Err())
		case <-time.After(t.interval / 2):
		}
	}
}

// dropSuperseded deletes each superseded template snapshot that no container
// is still to be restored from.
func (t *Templates) dropSuperseded(ctx context.Context) {
	s := t.shim
	s.mu.Lock()
	var drop []string
	for key, held := range s.recs.Templates {
		if held.Superseded && !s.waitsOn(held.Snapshot) {
			drop = append(drop, key)
		}
	}
	s.mu.Unlock()
	for _, key := range drop {
		s.mu.Lock()
		held := s.recs.Templates[key]
		s.mu.Unlock()
		if _, err := s.runtimes[held.Handler].DeleteSnapshot(ctx, &v1alpha2.DeleteSnapshotRequest{SnapshotId: held.Snapshot.ID, SnapshotDigest: held.Snapshot.Digest}); err != nil {
			t.log.Warn("delete a superseded template snapshot", "snapshot", held.Snapshot.ID, "error", err)
			return
		}
		s.mu.Lock()
		delete(s.recs.Templates, key)
		err := s.save()
		s.mu.Unlock()
		if err != nil {
			t.log.Warn("save the records", "error", err)
		}
	}
}

// waitsOn says whether a container is still to be restored from snapshot.
// The caller holds s.mu.
func (s *Shim) waitsOn(snapshot snapshotRef) bool {
	for _, c := range s.recs.Containers {
		if c.FromTemplate != nil && c.FromTemplate.Snapshot == snapshot && (c.Proc.Status == statusCreated || c.Disk != nil && c.Disk.Template) {
			return true
		}
	}
	return false
}

// templateStartFor answers how a new container starts from its template's
// snapshot, or nil when it boots or the node agent runs outside a cluster.
func (s *Shim) templateStartFor(ctx context.Context, c *container, job templateJob) (*templateStart, error) {
	s.mu.Lock()
	templates := s.templates
	sandbox, ok := s.recs.Containers[c.SandboxID]
	var p pod
	if ok {
		p = sandbox.Pod
	}
	s.mu.Unlock()
	if templates == nil || p.Namespace == "" || p.Name == "" {
		return nil, nil
	}
	return templates.start(ctx, nodeapi.Sandbox{Namespace: p.Namespace, Name: p.Name}, job)
}

// templateDisk answers the VM of a template's snapshot as one asleep on the
// node's disk: a warm pool's waits there, and any other is restored from it
// with a new identity.
func templateDisk(from *templateStart) diskSleep {
	return diskSleep{Snapshot: from.Snapshot, MemoryBytes: from.MemoryBytes, Ended: true, Template: true, Hostname: from.Hostname}
}

// poolFromTemplate starts a warm pool's container: its VM waits on the
// node's disk, as a VM asleep there, until a wake restores it. The caller
// holds s.mu.
func poolFromTemplate(c *container) {
	disk := templateDisk(c.FromTemplate)
	disk.Since, disk.Cause = time.Now(), causeWarmPool
	c.Disk = &disk
}
