package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/trust"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// DefaultPluginInterval is how often the Plugins look at the plugin lists of
// the node's Sandboxes.
const DefaultPluginInterval = 5 * time.Second

// PluginOptions is what the Plugins reach plugins through.
type PluginOptions struct {
	// Registry reads plugins from their registries.
	Registry PluginRegistry
	// Policies reads the TrustPolicy their signatures are checked against.
	Policies TrustPolicyReader
	// Dir is the plugin cache's directory, made when absent.
	Dir string
	// Endpoint is the node API's address the Reporter writes, by which a
	// Sandbox another node took is told from one that left; empty when the
	// node serves no node API.
	Endpoint string
	// Interval zero is DefaultPluginInterval.
	Interval time.Duration
	// Computers turns on the devices the lists name, nil on a node that
	// turns on none.
	Computers *Computers
}

// Plugins brings the plugins of each Sandbox whose VM the node runs to its
// list (ADR 0122 items 2, 9, 10): the Sandbox's sandbox.garam.sh/plugins, or its
// SandboxTemplate's when the Sandbox has none. It pulls each enabled plugin
// pinned by digest into the node's cache once its signatures pass the
// TrustPolicy, attaches its layers to the VM and has the guest merge the list
// (ADR 0122 items 3, 4), restarts the VM once per value of
// AnnotationRestartRequested (item 11), writes each plugin's state in
// AnnotationPluginsStatus and ConditionPlugins, takes both off a Sandbox with
// no list or whose Pod left the node, and removes from the cache the blobs no
// list, no VM and no template snapshot uses any more (item 2).
type Plugins struct {
	shim      *Shim
	sandboxes SandboxWriter
	templates TemplateReader
	puller    *pluginPuller
	computers *Computers
	endpoint  string
	interval  time.Duration
	log       *slog.Logger
	now       func() time.Time

	// works are the reconciles and withdrawals of each Sandbox.
	works apart[nodeapi.Sandbox]
	// known holds the blobs a reclaim found in use, which a later one that
	// finds them unused removes.
	known map[string]bool

	// mu guards what follows. Under it the shim's mu and the puller's are
	// taken, never the other way.
	mu sync.Mutex
	// reported holds the Sandboxes a status was written on.
	reported map[nodeapi.Sandbox]bool
	// vms holds what the works keep of each Sandbox's VM from one to the next.
	vms map[nodeapi.Sandbox]*pluginVM
}

// pluginVM is what the Plugins know of a Sandbox's VM. The Sandbox's work, of
// which one runs at a time, has it alone but for what the Plugins' mu guards.
type pluginVM struct {
	machineID string
	// boots is heldVM's.
	boots int
	// applied is the list the VM's guest merged last, as appliedKey names it,
	// empty when none is known, as after one that failed; unsupported is set
	// once the runtime refused its restart nested virtualization.
	applied     string
	unsupported bool
	// into holds the containers, by their names in the Machine, that a plugin
	// may be merged into.
	into map[string]bool
	// refused holds the plugins the VM's guest refused for its base, by name
	// and manifest digest, with the refusal, so each is not offered it again.
	refused map[string]string
	// restarted is the AnnotationRestartRequested value the VM was last
	// restarted for.
	restarted string

	// What follows is guarded by the Plugins' mu and is what a reclaim keeps.
	// listed is set once the running work, or the last, has read the list,
	// which wanted then is, with ready the plugins it takes from the cache.
	listed bool
	wanted []wantedPlugin
	ready  []readyPlugin
	// layers are those the VM had attached when it was last inspected, which
	// inspected says it was.
	layers    []string
	inspected bool
}

// NewPlugins answers the Plugins of shim's VMs, opening the cache in
// opts.Dir. templates is nil where there are no SandboxTemplates. It is called
// before the shim serves anything.
func NewPlugins(shim *Shim, sandboxes SandboxWriter, templates TemplateReader, opts PluginOptions, log *slog.Logger) (*Plugins, error) {
	cache, err := openPluginCache(opts.Dir)
	if err != nil {
		return nil, err
	}
	if opts.Interval == 0 {
		opts.Interval = DefaultPluginInterval
	}
	p := &Plugins{
		shim: shim, sandboxes: sandboxes, templates: templates, computers: opts.Computers, endpoint: opts.Endpoint, interval: opts.Interval, log: log, now: time.Now,
		reported: map[nodeapi.Sandbox]bool{}, vms: map[nodeapi.Sandbox]*pluginVM{}, known: map[string]bool{},
	}
	// A blob a node agent before this one kept is unused until a list or a
	// VM is seen to use it.
	if entries, err := os.ReadDir(filepath.Join(opts.Dir, "sha256")); err == nil {
		for _, e := range entries {
			p.known["sha256:"+e.Name()] = true
		}
	}
	shim.plugins = p
	p.puller = &pluginPuller{reg: opts.Registry, policies: opts.Policies, cache: cache, log: log, now: func() time.Time { return p.now() }, pulls: map[string]*pluginPull{}}
	return p, nil
}

// Run looks at the Sandboxes every interval until ctx ends, then waits for the
// works and the pulls it started. A reclaim comes an interval after a look, whose
// works have read their lists by then.
func (p *Plugins) Run(ctx context.Context) {
	defer p.puller.wait()
	defer p.works.wait()
	tick := time.NewTicker(p.interval)
	defer tick.Stop()
	for {
		p.look(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			p.reclaim()
		}
	}
}

// look starts the reconcile of each Sandbox the node holds a VM of and the
// withdrawal of the status from those it no longer holds.
func (p *Plugins) look(ctx context.Context) {
	held := p.shim.heldVMs()
	running := map[string]bool{}
	for _, h := range held {
		running[h.key] = !h.stopped
	}
	p.computers.keep(running)
	for _, sandbox := range slices.SortedFunc(maps.Keys(held), compareSandbox) {
		p.works.start(sandbox, func() {
			if err := p.reconcile(ctx, sandbox, held[sandbox]); err != nil {
				p.log.Warn("report the plugins on the Sandbox", "namespace", sandbox.Namespace, "name", sandbox.Name, "error", err)
			}
		})
	}
	p.mu.Lock()
	// What a work still uses of a VM that left stays until it ends.
	maps.DeleteFunc(p.vms, func(sandbox nodeapi.Sandbox, _ *pluginVM) bool {
		_, still := held[sandbox]
		return !still && !p.works.busy(sandbox)
	})
	reported := slices.SortedFunc(maps.Keys(p.reported), compareSandbox)
	p.mu.Unlock()
	for _, sandbox := range reported {
		if _, still := held[sandbox]; still {
			continue
		}
		p.works.start(sandbox, func() {
			if err := p.withdraw(ctx, sandbox); err != nil {
				p.log.Warn("withdraw the plugins' status from the Sandbox", "namespace", sandbox.Namespace, "name", sandbox.Name, "error", err)
				return
			}
			p.setReported(sandbox, false)
		})
	}
}

// vmOf answers what is kept of the Sandbox's VM for a work that begins, anew for
// another Machine than the last.
func (p *Plugins) vmOf(sandbox nodeapi.Sandbox, h heldVM) *pluginVM {
	p.mu.Lock()
	defer p.mu.Unlock()
	vm := p.vms[sandbox]
	if vm == nil || vm.machineID != h.machineID {
		vm = &pluginVM{machineID: h.machineID, boots: h.boots, refused: map[string]string{}, into: map[string]bool{}}
		p.vms[sandbox] = vm
	}
	if vm.boots != h.boots {
		vm.boots = h.boots
		vm.forgetMerged()
	}
	vm.listed = false
	return vm
}

// forgetMerged has vm be one whose guest booted again and merged nothing.
func (vm *pluginVM) forgetMerged() {
	vm.applied = ""
	clear(vm.into)
	clear(vm.refused)
}

// takeList has vm want the plugins of wanted and answers their states and those
// it takes from the cache. Under mu, so that no reclaim comes between the look at
// the cache and the note of what is used.
func (p *Plugins) takeList(ctx context.Context, vm *pluginVM, wanted []wantedPlugin) ([]pluginStatus, []readyPlugin) {
	p.mu.Lock()
	defer p.mu.Unlock()
	statuses, ready := p.statuses(ctx, wanted)
	vm.listed, vm.wanted, vm.ready = true, wanted, slices.Clone(ready)
	return statuses, ready
}

func (p *Plugins) setReported(sandbox nodeapi.Sandbox, on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if on {
		p.reported[sandbox] = true
	} else {
		delete(p.reported, sandbox)
	}
}

// list answers the plugin list that applies to the Sandbox obj and where it
// is written, false when neither the Sandbox nor its SandboxTemplate has one.
func (p *Plugins) list(ctx context.Context, sandbox nodeapi.Sandbox, obj SandboxObject) (string, string, bool, error) {
	if value, ok := obj.Annotations[AnnotationPlugins]; ok {
		return value, "the Sandbox's " + AnnotationPlugins, true, nil
	}
	name := obj.Annotations[annotationTemplateRef]
	if name == "" || p.templates == nil {
		return "", "", false, nil
	}
	tmpl, err := p.templates.SandboxTemplate(ctx, sandbox.Namespace, name)
	if errors.Is(err, ErrTemplateNotFound) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, fmt.Errorf("read the SandboxTemplate %s/%s: %w", sandbox.Namespace, name, err)
	}
	value, ok := tmpl.Annotations[AnnotationPlugins]
	return value, "the SandboxTemplate " + name + "'s " + AnnotationPlugins, ok, nil
}

// reconcile writes the state of the plugins the Sandbox's list wants. A list
// that is not ADR 0122 item 9's form sets ConditionPlugins false and leaves
// the statuses as they were.
func (p *Plugins) reconcile(ctx context.Context, sandbox nodeapi.Sandbox, h heldVM) error {
	vm := p.vmOf(sandbox, h)
	obj, err := p.sandboxes.Sandbox(ctx, sandbox)
	if errors.Is(err, ErrSandboxNotFound) {
		p.takeList(ctx, vm, nil)
		return nil
	}
	if err != nil {
		return err
	}
	value, from, ok, err := p.list(ctx, sandbox, obj)
	if err != nil {
		return err
	}
	var wanted []wantedPlugin
	var parseErr error
	var statuses []pluginStatus
	var ready []readyPlugin
	if ok {
		wanted, parseErr = parsePlugins(value)
	}
	if parseErr != nil {
		wanted = nil
	}
	statuses, ready = p.takeList(ctx, vm, wanted)
	pulling := 0
	for _, s := range statuses {
		if s.State == PluginPulling {
			pulling++
		}
	}
	// A restart waits for the plugins still pulled, whose hardware it gives.
	rv, err := p.restartIfAsked(ctx, sandbox, h, vm, obj, ready, pulling > len(ready))
	if err != nil {
		return err
	}
	obj.ResourceVersion = rv
	if !ok {
		if len(vm.layers) > 0 || p.computers.gaveMemory(h.key) {
			// The list was taken off: the guest unmerges every plugin and
			// the layers are detached.
			p.applyPlugins(ctx, h, vm, nil, nil, nil)
		}
		if err := p.clear(ctx, sandbox, obj); err != nil {
			return err
		}
		p.setReported(sandbox, false)
		return nil
	}
	p.setReported(sandbox, true)
	var cond metav1.Condition
	if parseErr != nil {
		cond = metav1.Condition{
			Type: ConditionPlugins, Status: metav1.ConditionFalse, Reason: ReasonPluginsInvalid, Message: message(from + ": " + parseErr.Error()),
			LastTransitionTime: metav1.NewTime(p.now()),
		}
	} else {
		if rv, err = p.markEngine(ctx, sandbox, obj, ready); err != nil {
			return err
		}
		var previous []pluginStatus
		_ = json.Unmarshal([]byte(obj.Annotations[AnnotationPluginsStatus]), &previous)
		p.applyPlugins(ctx, h, vm, ready, statuses, previous)
		for i := range statuses {
			statuses[i].Message = message(statuses[i].Message)
		}
		keepSince(statuses, obj.Annotations[AnnotationPluginsStatus])
		cond = pluginsCondition(statuses, p.now())
		raw, err := json.Marshal(statuses)
		if err != nil {
			return err
		}
		if s := string(raw); obj.Annotations[AnnotationPluginsStatus] != s {
			if rv, err = p.sandboxes.SetAnnotation(ctx, sandbox, rv, AnnotationPluginsStatus, &s); err != nil {
				return fmt.Errorf("set %s: %w", AnnotationPluginsStatus, err)
			}
		}
	}
	// Who waits for the condition reaches the computer next: its address is
	// there by then.
	if cond.Status == metav1.ConditionTrue && p.endpoint != "" && obj.Annotations[AnnotationNodeEndpoint] != p.endpoint {
		if rv, err = p.sandboxes.SetAnnotation(ctx, sandbox, rv, AnnotationNodeEndpoint, &p.endpoint); err != nil {
			return fmt.Errorf("set %s: %w", AnnotationNodeEndpoint, err)
		}
	}
	conditions := slices.Clone(obj.Conditions)
	if !meta.SetStatusCondition(&conditions, cond) {
		return nil
	}
	if _, err := p.sandboxes.SetConditions(ctx, sandbox, rv, conditions); err != nil {
		return fmt.Errorf("set %s: %w", ConditionPlugins, err)
	}
	return nil
}

// markEngine marks the Sandbox obj as one with an engine inside before the first plugin of ready that is
// an engine is merged into its VM (ADR 0256), and answers its resource version.
func (p *Plugins) markEngine(ctx context.Context, sandbox nodeapi.Sandbox, obj SandboxObject, ready []readyPlugin) (string, error) {
	engine := slices.ContainsFunc(ready, func(r readyPlugin) bool { return r.pulled.config.Engine })
	if !engine || workspaceapi.EngineInside(obj.Annotations) {
		return obj.ResourceVersion, nil
	}
	marked := "true"
	rv, err := p.sandboxes.SetAnnotation(ctx, sandbox, obj.ResourceVersion, workspaceapi.AnnotationEngineInside, &marked)
	if err != nil {
		return "", fmt.Errorf("set %s: %w", workspaceapi.AnnotationEngineInside, err)
	}
	return rv, nil
}

// statuses answers the state of each plugin of wanted, in its order,
// starting the pulls it needs, and the enabled plugins the node holds, whose
// state applyPlugins writes.
func (p *Plugins) statuses(ctx context.Context, wanted []wantedPlugin) ([]pluginStatus, []readyPlugin) {
	out := make([]pluginStatus, 0, len(wanted))
	var ready []readyPlugin
	now := metav1.NewTime(p.now())
	for _, w := range wanted {
		s := pluginStatus{Name: w.Name, Since: now}
		if w.Pinned {
			s.Digest = w.Digest.String()
		}
		switch {
		case !w.Enabled:
			s.State, s.Reason, s.Message = PluginDisabled, ReasonPluginDisabled, "the list turns it off"
		case !w.Pinned:
			s.State, s.Reason, s.Message = PluginFailed, ReasonPluginNotPinned, fmt.Sprintf("the ref %q names no sha256 digest, repository@sha256:<hex>", w.Ref)
		default:
			pulled, failure, done := p.puller.outcome(ctx, w)
			switch {
			case !done:
				s.State, s.Reason, s.Message = PluginPulling, ReasonPluginPulling, "pulling "+w.Ref
			case failure != nil:
				s.State, s.Reason, s.Message = PluginFailed, failure.reason, failure.message
			default:
				s.State, s.Reason = PluginPulling, ReasonPluginPulling
				s.Message = fmt.Sprintf("%s %s for %s %s %s is on the node, its signature %s",
					pulled.config.Name, pulled.config.Version, pulled.config.Base.OSID, pulled.config.Base.OSVersionID, pulled.config.Base.Architecture, verdictText(pulled))
				ready = append(ready, readyPlugin{at: len(out), want: w, pulled: pulled})
			}
		}
		out = append(out, s)
	}
	return out, ready
}

// verdictText says what the signatures of a pulled plugin showed, an
// unverified one reported though the TrustPolicy allows it, and one not
// checked with why.
func verdictText(pulled pulledPlugin) string {
	if pulled.unchecked != nil {
		return fmt.Sprintf("not checked, since %v", pulled.unchecked)
	}
	if pulled.verdict.Signer != "" {
		return fmt.Sprintf("%s by %s", pulled.verdict.Outcome, pulled.verdict.Signer)
	}
	return pulled.verdict.Outcome.String()
}

// beginTries is how often begin writes again what another wrote meanwhile.
const beginTries = 5

// begin takes the status off the Sandbox of a Pod whose VM is about to be
// made: it is of a VM before, which the Plugins may not have seen leave, and
// the Pod is ready before they look at the new one.
func (p *Plugins) begin(ctx context.Context, pod pod) error {
	if p == nil || pod.Namespace == "" || pod.Name == "" {
		return nil
	}
	sandbox := nodeapi.Sandbox{Namespace: pod.Namespace, Name: pod.Name}
	var err error
	for range beginTries {
		var obj SandboxObject
		obj, err = p.sandboxes.Sandbox(ctx, sandbox)
		if errors.Is(err, ErrSandboxNotFound) {
			return nil
		}
		if err == nil {
			err = p.clear(ctx, sandbox, obj)
		}
		if !errors.Is(err, ErrSandboxConflict) {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("take the plugins' status of the VM before off the Sandbox %s/%s: %w", sandbox.Namespace, sandbox.Name, err)
	}
	return nil
}

// withdraw takes the status off the Sandbox of a Pod that left the node,
// unless another node's endpoint is on it, which the status is then that
// node's.
func (p *Plugins) withdraw(ctx context.Context, sandbox nodeapi.Sandbox) error {
	obj, err := p.sandboxes.Sandbox(ctx, sandbox)
	if errors.Is(err, ErrSandboxNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if endpoint, ok := obj.Annotations[AnnotationNodeEndpoint]; ok && endpoint != p.endpoint {
		return nil
	}
	return p.clear(ctx, sandbox, obj)
}

// clear takes AnnotationPluginsStatus and ConditionPlugins off the Sandbox
// obj.
func (p *Plugins) clear(ctx context.Context, sandbox nodeapi.Sandbox, obj SandboxObject) error {
	rv := obj.ResourceVersion
	var err error
	if _, ok := obj.Annotations[AnnotationPluginsStatus]; ok {
		if rv, err = p.sandboxes.SetAnnotation(ctx, sandbox, rv, AnnotationPluginsStatus, nil); err != nil {
			return fmt.Errorf("remove %s: %w", AnnotationPluginsStatus, err)
		}
	}
	conditions := slices.Clone(obj.Conditions)
	if !meta.RemoveStatusCondition(&conditions, ConditionPlugins) {
		return nil
	}
	if _, err := p.sandboxes.SetConditions(ctx, sandbox, rv, conditions); err != nil {
		return fmt.Errorf("remove %s: %w", ConditionPlugins, err)
	}
	return nil
}

// reclaim removes from the cache each blob one found in use before and no list,
// no VM and no template snapshot uses now (ADR 0122 item 2); a blob a pull wrote
// since is kept until a reclaim has seen it in use. It waits for the list of
// each Sandbox to be read, not for its work to end.
func (p *Plugins) reclaim() {
	held := p.shim.heldVMs()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.puller.busy() {
		return
	}
	used, complete := p.usedLocked(held)
	if !complete {
		return
	}
	for d := range p.known {
		if used[d] {
			continue
		}
		digest, err := trust.ParseDigest(d)
		if err == nil {
			err = os.Remove(p.puller.cache.path(digest))
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			p.log.Warn("remove an unused plugin blob", "digest", d, "error", err)
			continue
		}
		delete(p.known, d)
		p.puller.forget(d)
	}
	for d := range used {
		p.known[d] = true
	}
}

// usedLocked answers the blobs in use, false when the list of a Sandbox of held
// was not read. The caller holds p.mu.
func (p *Plugins) usedLocked(held map[nodeapi.Sandbox]heldVM) (map[string]bool, bool) {
	used := map[string]bool{}
	for sandbox, h := range held {
		vm := p.vms[sandbox]
		if vm == nil || !vm.listed {
			return nil, false
		}
		// A VM not running, as a stopped or sleeping one, is not inspected: the
		// layers it was last seen with, which its records keep across a restart
		// of the node agent, stay in use.
		if vm.machineID != h.machineID || !vm.inspected {
			for _, d := range h.layers {
				used[d] = true
			}
		}
	}
	for _, vm := range p.vms {
		// The blobs of every plugin the list names stay, turned off or not, so
		// turning one on again reads nothing from its registry.
		for _, w := range vm.wanted {
			for _, d := range p.puller.blobs(w) {
				used[d.String()] = true
			}
		}
		for _, r := range vm.ready {
			for _, d := range r.pulled.blobs {
				used[d.String()] = true
			}
		}
		for _, d := range vm.layers {
			used[d] = true
		}
	}
	// A template snapshot's restore attaches the layers it baked.
	p.shim.mu.Lock()
	defer p.shim.mu.Unlock()
	for _, template := range p.shim.recs.Templates {
		for _, tp := range template.Plugins {
			for _, d := range tp.Blobs {
				used[d] = true
			}
		}
	}
	return used, true
}
