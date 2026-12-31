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
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mica/lib/nodeapi"
	v1alpha2 "github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/workspaceapi"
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

// templateJob is a template VM to boot and snapshot: the Pod every Sandbox of
// the template runs, its containers as the first Pod's creates made them, and
// the plugins baked into it.
type templateJob struct {
	// key names the job's snapshot, and base the one of the same Pod with no
	// plugin baked, whose containers' creates the job takes.
	key, base, template, handler string
	// sandboxID is the sandbox that asked for the job.
	sandboxID string
	plan      *podPlan
	// generation is the SandboxTemplate's when the job was queued.
	generation int64
	// made is templatesMadeBy of the handler when the job was queued.
	made string
	// baked are the plugins merged into the template's VM before its
	// snapshot, in the list's order (ADR 0184).
	baked []readyPlugin
	// creates are the Pod's containers in the order the template's VM runs
	// them: init containers, then the others; set when the job is taken.
	creates []templateCreate
}

// templateCreate is a container's create as the first Pod made it, and the
// repository its image is pulled from.
type templateCreate struct {
	req        *v1alpha2.CreateContainerRequest
	repository string
}

// templatePlan collects the creates of the first Pod's containers, of which a
// template's VM runs the same.
type templatePlan struct {
	total   int
	creates []templateCreate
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
	// servicesTimeout bounds the wait for a template VM's baked services to
	// listen.
	servicesTimeout time.Duration
	log             *slog.Logger
	now             func() time.Time
	// wakes are the restores of claimed Sandboxes, by the sandbox's id.
	wakes apart[string]

	mu      sync.Mutex
	pending map[string]templateJob
	// plans holds the creates of the first Pod of each base key, and owners
	// the base key each sandbox collects them for.
	plans  map[string]*templatePlan
	owners map[string]string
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
		shim: shim, sandboxes: sandboxes, templates: templates, plugins: opts.Plugins, budget: opts.DiskBudget, interval: opts.Interval, servicesTimeout: servicesReadyTimeout, log: log, now: time.Now,
		pending: map[string]templateJob{}, plans: map[string]*templatePlan{}, owners: map[string]string{}, asks: map[string][]time.Time{}, prebakes: map[string]prebake{},
	}
	shim.mu.Lock()
	shim.templates = t
	shim.mu.Unlock()
	return t
}

// Run wakes the claimed warm pool VMs and makes the template snapshots, each
// every interval until ctx ends and neither waiting for the other: a snapshot
// takes as long as its template's VM needs to be ready.
func (t *Templates) Run(ctx context.Context) {
	defer t.wakes.wait()
	var waking sync.WaitGroup
	waking.Go(func() { t.every(ctx, t.wakeClaimed) })
	t.every(ctx, t.makeSnapshots)
	waking.Wait()
}

// every calls pass now and every interval until ctx ends.
func (t *Templates) every(ctx context.Context, pass func(context.Context)) {
	tick := time.NewTicker(t.interval)
	defer tick.Stop()
	for {
		pass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// wakeClaimed starts the restore of the VM of each warm pool's Sandbox a claim
// adopted or that is gone.
func (t *Templates) wakeClaimed(ctx context.Context) {
	for _, sandbox := range t.pooled() {
		t.wakes.start(sandbox.id, func() { t.wakeIfClaimed(ctx, sandbox) })
	}
}

func (t *Templates) wakeIfClaimed(ctx context.Context, sandbox pooledVM) {
	obj, err := t.sandboxes.Sandbox(ctx, sandbox.ref)
	if err != nil && !errors.Is(err, ErrSandboxNotFound) {
		t.log.Warn("read a warm pool's Sandbox", "sandbox", sandbox.ref, "error", err)
		return
	}
	if _, pooled := obj.Labels[labelWarmPool]; pooled && err == nil {
		return
	}
	if err := t.shim.wakeFor(ctx, sandbox.id); err != nil {
		t.log.Warn("restore a claimed Sandbox from its template snapshot", "sandbox", sandbox.ref, "error", err)
	}
}

// makeSnapshots queues the prebaked combinations whose plugins are pulled,
// makes one pending template snapshot, deletes the superseded ones no VM
// waits on and keeps the rest within the disk budget.
func (t *Templates) makeSnapshots(ctx context.Context) {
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
	ref nodeapi.Sandbox
	id  string
}

// pooled lists the sandboxes whose VM waits on the node's disk as a warm
// pool's.
func (t *Templates) pooled() []pooledVM {
	s := t.shim
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []pooledVM
	for _, id := range slices.Sorted(maps.Keys(s.recs.Containers)) {
		c := s.recs.Containers[id]
		if c.Kind != kindSandbox || c.FromTemplate == nil || !c.FromTemplate.Pooled || c.Disk == nil || c.Proc.Status != statusRunning || c.Pod.Name == "" {
			continue
		}
		out = append(out, pooledVM{ref: nodeapi.Sandbox{Namespace: c.Pod.Namespace, Name: c.Pod.Name}, id: c.ID})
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

// next answers the first queued job whose Pod's containers have all been
// created once, with their creates.
func (t *Templates) next() (templateJob, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, key := range slices.Sorted(maps.Keys(t.pending)) {
		job := t.pending[key]
		plan := t.plans[job.base]
		if plan == nil || len(plan.creates) < plan.total {
			continue
		}
		job.creates = orderCreates(job.plan.layout, plan.creates)
		return job, true
	}
	return templateJob{}, false
}

// orderCreates sorts creates into the order the template's VM runs the
// containers: init containers, sidecars, then the regular ones, each in the
// Pod's order.
func orderCreates(layout *podLayout, creates []templateCreate) []templateCreate {
	index := func(c templateCreate) int {
		for i, l := range layout.Containers {
			if l.Name == c.req.GetKubernetesName() {
				return i
			}
		}
		return len(layout.Containers)
	}
	out := slices.Clone(creates)
	slices.SortStableFunc(out, func(a, b templateCreate) int { return index(a) - index(b) })
	return out
}

// own has the sandbox's container creates collected for base's Pod, unless
// they are already collected or another sandbox collects them.
func (t *Templates) own(sandboxID, base string, total int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.plans[base]; !ok {
		t.plans[base] = &templatePlan{total: total}
		t.owners[sandboxID] = base
	}
}

// collect takes the create of a container of the sandbox, which its Pod's
// template runs the same, until the Pod's containers are all taken.
func (t *Templates) collect(sandboxID string, req *v1alpha2.CreateContainerRequest, repository string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	base, ok := t.owners[sandboxID]
	if !ok {
		return
	}
	plan := t.plans[base]
	plan.creates = append(plan.creates, templateCreate{req: req, repository: repository})
	if len(plan.creates) >= plan.total {
		delete(t.owners, sandboxID)
	}
}

// start answers how a new container of a Sandbox starts from a template
// snapshot, or nil when it boots: the Sandbox names no template, the template
// is not annotated, the handler's micad cannot give a restore a new identity,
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
		t.log.Warn("the Sandbox boots: the handler's micad serves a release of the runtime API before a restore's new identity", "sandbox", sandbox, "handler", job.handler, "release", info.GetRelease(), "needs", identityRelease)
		return nil, nil
	}
	job.template = sandbox.Namespace + "/" + name
	job.generation = tmpl.Generation
	job.made = templatesMadeBy(info)
	if job.key, err = templateKey(job, info); err != nil {
		return nil, err
	}
	job.base = job.key
	t.own(job.sandboxID, job.base, len(job.plan.layout.Containers))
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
		return &templateStart{Key: job.key, Snapshot: held.Snapshot, Hostname: hostnameOf(sandbox.Name), MemoryBytes: held.MemoryBytes, Pooled: pooled, Env: held.Env, Template: job.template, Combination: held.Combination}, nil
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
	return &templateStart{Key: base.key, Snapshot: held.Snapshot, Hostname: hostnameOf(sandbox.Name), MemoryBytes: held.MemoryBytes, Pooled: pooled, Env: held.Env, Template: base.template}, nil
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
	if !ok || held.Superseded || !t.present(held) {
		return nil, false
	}
	held.LastUsed = t.now()
	return held, true
}

// envDigest answers a digest of a container's environment as its create
// carries it, which the kubelet resolved: references, expansions and the
// variables of its Services included, and not HOSTNAME, which containerd sets
// to the Pod's name: a restore gives the guest the new Pod's name as its
// hostname, and a process already running from the template keeps the
// template's HOSTNAME.
func envDigest(env []*v1alpha2.EnvVar) string {
	pairs := make([]string, 0, len(env))
	for _, e := range env {
		if e.GetName() == "HOSTNAME" {
			continue
		}
		pairs = append(pairs, e.GetName()+"="+e.GetValue())
	}
	slices.Sort(pairs)
	sum := sha256.Sum256([]byte(strings.Join(pairs, "\x00")))
	return hex.EncodeToString(sum[:])
}

// envDigests answers the digest of each create's environment by its
// container's Kubernetes name.
func envDigests(creates []templateCreate) map[string]string {
	out := make(map[string]string, len(creates))
	for _, c := range creates {
		out[c.req.GetKubernetesName()] = envDigest(c.req.GetEnv())
	}
	return out
}

// perPodMountPaths are the paths every Pod's containers have mounted from the
// Pod itself: the host's files, and the termination message.
var perPodMountPaths = []string{"/etc/hosts", "/etc/hostname", "/etc/resolv.conf", "/dev/termination-log"}

// perPodMount answers whether a volumeMount is one of the Pod's own, whose
// name or contents differ from one Pod to the next: the projected
// service-account token (kube-api-access-<random>), or a file of perPodMountPaths.
func perPodMount(m corev1.VolumeMount) bool {
	return strings.HasPrefix(m.Name, tokenVolumePrefix) || slices.Contains(perPodMountPaths, path.Clean(m.MountPath))
}

// keyed answers containers as the template key sees them: without the mounts
// that are each Pod's own and the termination message path, which would make
// every Pod's key its own. The image, command, args, environment, other
// mounts and resources stay.
func keyed(containers []corev1.Container) []corev1.Container {
	out := make([]corev1.Container, len(containers))
	for i, c := range containers {
		c.VolumeMounts = slices.DeleteFunc(slices.Clone(c.VolumeMounts), perPodMount)
		c.TerminationMessagePath = ""
		out[i] = c
	}
	return out
}

// templateKey is the hex SHA-256 of everything a template's VM depends on:
// the handler, its drivers' versions and the Guest Agent they boot, the
// handler's default kernel, the Pod's security context and containers (each's role and spec, so an
// image, command, environment or limit that changes is another key), its
// volumes, the vCPUs, memory and root
// disk every Sandbox of the template boots with, and the plugins baked into it
// (ADR 0122 item 7, ADR 0184). A change to any of them is another template
// snapshot; a plugin of tools only, attached after a restore, is none.
func templateKey(job templateJob, info *v1alpha2.GetRuntimeInfoResponse) (string, error) {
	drivers, kernel := keyedRuntime(info)
	var volumes []json.RawMessage
	for _, v := range job.plan.volumes {
		raw, err := protojson.Marshal(v)
		if err != nil {
			return "", fmt.Errorf("encode a volume: %w", err)
		}
		volumes = append(volumes, raw)
	}
	spec := job.plan.spec
	raw, err := json.Marshal(struct {
		Form                       int
		Template, Handler, Plugins string
		Kernel                     string
		Drivers                    []string
		Init, Containers           []corev1.Container
		Volumes                    []json.RawMessage
		SecurityContext            *corev1.PodSecurityContext
		Roles                      []layoutContainer
		Share                      bool
		CPUs                       uint32
		MemoryBytes, RootDiskBytes uint64
	}{templateKeyForm, job.template, job.handler, combination(job.baked), kernel, drivers, keyed(spec.InitContainers), keyed(spec.Containers), volumes, spec.SecurityContext, job.plan.layout.Containers, job.plan.share,
		job.plan.size.resources.GetCpuCount(), job.plan.size.resources.GetMemoryBytes(), job.plan.size.rootDiskBytes})
	if err != nil {
		return "", fmt.Errorf("encode the template's key: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// keyedRuntime is what a template's key takes from its handler: its drivers
// and its default kernel. A restore takes a snapshot of any kernel (ADR 0209),
// so without the kernel a template would go on giving new Sandboxes the kernel
// of before an upgrade.
func keyedRuntime(info *v1alpha2.GetRuntimeInfoResponse) (drivers []string, kernel string) {
	for _, d := range info.GetDrivers() {
		drivers = append(drivers, d.GetDriver().GetName()+"@"+d.GetDriver().GetVersion()+"@"+d.GetCpuModel()+"@"+d.GetGuestAgentDigest())
	}
	for _, k := range info.GetKernels() {
		if k.GetIsDefault() {
			kernel = k.GetDigest()
		}
	}
	return drivers, kernel
}

// templateKeyForm is raised when templateKey takes another input, or the node
// agent makes a template's VM otherwise from the same input, so the snapshots
// made under the keys of before are reclaimed. 2: a container is made with its
// additional groups.
const templateKeyForm = 2

// templatesMadeBy names templateKeyForm and what a key takes from a handler.
// No key names a snapshot made under another value again.
func templatesMadeBy(info *v1alpha2.GetRuntimeInfoResponse) string {
	drivers, kernel := keyedRuntime(info)
	sum := sha256.Sum256(fmt.Appendf(nil, "%d %q %q", templateKeyForm, drivers, kernel))
	return hex.EncodeToString(sum[:])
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

// make boots the template's VM, merges the plugins it bakes, waits for their
// services to listen and its guest to be ready, snapshots it, records the pages a restore of that
// snapshot touches into a second one (recordPages), ends it and records the
// snapshot with its size, superseding the older ones of the template's same
// combination.
func (t *Templates) make(ctx context.Context, job templateJob) error {
	runtime := t.shim.runtimes[job.handler]
	id := templateID(job.key)
	if err := endMachine(ctx, runtime, id); err != nil {
		return err
	}
	if err := t.shim.createMachine(ctx, runtime, machineMake{id: id, pod: t.shim.podOf(job.sandboxID), handler: job.handler, size: job.plan.size, volumes: job.plan.volumes, pulls: job.plan.pulls, share: job.plan.share}); err != nil {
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
	if err := t.run(ctx, runtime, id, job); err != nil {
		return err
	}
	names := map[string]string{}
	for _, c := range job.creates {
		names[c.req.GetKubernetesName()] = c.req.GetName()
	}
	if err := bake(ctx, runtime, id, job.baked, names, job.plan.layout.Main); err != nil {
		return err
	}
	t.awaitServices(ctx, runtime, id, job)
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
		Combination: combination(job.baked), Plugins: bakedRecords(job.baked), Env: envDigests(job.creates), SizeBytes: size, LastUsed: t.now(), Made: job.made,
	}
	t.log.Info("made a template snapshot", "template", job.template, "snapshot", snap.ID)
	return s.save()
}

// run creates the Pod's containers in the template's Machine as the first Pod
// created them and starts them: each init container to its exit with status
// zero, before the next, then the sidecars and the regular containers.
func (t *Templates) run(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, id string, job templateJob) error {
	for _, c := range job.creates {
		req := proto.Clone(c.req).(*v1alpha2.CreateContainerRequest)
		req.MachineId = id
		if err := t.shim.pullImage(ctx, runtime, t.shim.podOf(job.sandboxID), &v1alpha2.ImageRef{Repository: c.repository, Digest: req.GetImageDigest()}); err != nil {
			return err
		}
		if err := t.shim.createInRuntime(ctx, runtime, job.handler, req); err != nil {
			return runtimeError("create container "+req.GetName()+" in machine "+id, err)
		}
		if _, err := runtime.StartContainer(ctx, &v1alpha2.StartContainerRequest{MachineId: id, Name: req.GetName()}); err != nil {
			return runtimeError("start container "+req.GetName()+" in machine "+id, err)
		}
		if l, _ := job.plan.layout.find(req.GetKubernetesName()); l.Role == roleInit {
			if err := t.exited(ctx, runtime, id, req.GetName()); err != nil {
				return err
			}
		}
	}
	return nil
}

// exited waits until the container ends, and fails unless its exit status is
// zero.
func (t *Templates) exited(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, id, name string) error {
	ctx, cancel := context.WithTimeout(ctx, templateReadyTimeout)
	defer cancel()
	for {
		resp, err := runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: id})
		if err != nil {
			return runtimeError("inspect machine "+id, err)
		}
		for _, held := range resp.GetMachine().GetContainers() {
			if held.GetName() != name || held.GetState() != v1alpha2.ContainerState_CONTAINER_STATE_EXITED {
				continue
			}
			if code := held.GetExit().GetExitCode(); code != 0 || held.GetExit().GetTermSignal() != 0 {
				return fmt.Errorf("the template's init container %s ended with status %d", name, code)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the template's init container %s did not end within %s: %w", name, templateReadyTimeout, ctx.Err())
		case <-time.After(t.interval / 2):
		}
	}
}

// bootSnapshotSuffix names the template's first snapshot, the one of its boot,
// after the template's own identifier.
const bootSnapshotSuffix = "-boot"

// recordPages restores the template's first snapshot into its Machine with a
// new identity, which has the handler's micad record the pages the restored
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
		if c.Kind == kindSandbox && c.FromTemplate != nil && c.FromTemplate.Snapshot == snapshot && (c.Proc.Status == statusCreated || c.Disk != nil && c.Disk.Template) {
			return true
		}
	}
	return false
}

// templateStartFor answers how a new sandbox starts from its template's
// snapshot, or nil when it boots, the node agent runs outside a cluster, the
// Pod's spec is not read, or the Pod has a field reference the template's VM
// cannot know the value of.
func (s *Shim) templateStartFor(ctx context.Context, c *container, plan *podPlan) (*templateStart, error) {
	s.mu.Lock()
	templates := s.templates
	s.mu.Unlock()
	if templates == nil || c.Pod.Namespace == "" || c.Pod.Name == "" || plan.spec == nil || hasFieldRef(*plan.spec) || len(plan.claims) > 0 {
		return nil, nil
	}
	return templates.start(ctx, nodeapi.Sandbox{Namespace: c.Pod.Namespace, Name: c.Pod.Name}, templateJob{handler: c.Handler, plan: plan, sandboxID: c.ID})
}

// templateDisk answers the VM of a template's snapshot as one asleep on the
// node's disk: a warm pool's waits there, and any other is restored from it
// with a new identity.
func templateDisk(from *templateStart) diskSleep {
	return diskSleep{Snapshot: from.Snapshot, MemoryBytes: from.MemoryBytes, Ended: true, Template: true, Hostname: from.Hostname}
}

// logTemplateRestore says which template snapshot the VM of the Sandbox of pod
// was restored from: the template's own or a plugin combination's.
func (s *Shim) logTemplateRestore(pod pod, from templateStart) {
	source := "template"
	if from.Combination != "" {
		source = "combination"
	}
	attrs := []any{"source", source, "snapshot", from.Snapshot.ID, "template", from.Template, "namespace", pod.Namespace, "sandbox", pod.Name}
	if from.Combination != "" {
		attrs = append(attrs, "combination", from.Combination)
	}
	s.log.Info("restored a Sandbox's VM from a template snapshot", attrs...)
}

// poolFromTemplate starts a warm pool's container: its VM waits on the
// node's disk, as a VM asleep there, until a wake restores it. The caller
// holds s.mu.
func poolFromTemplate(c *container) {
	disk := templateDisk(c.FromTemplate)
	disk.Since, disk.Cause = time.Now(), causeWarmPool
	c.Disk = &disk
}
