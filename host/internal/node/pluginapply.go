package node

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/plugin"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// The Sandbox annotations of ADR 0122 item 11: a caller asks for a restart of
// the VM by giving AnnotationRestartRequested a new value, and the node agent
// records the value it acted on in AnnotationRestartObserved.
const (
	AnnotationRestartRequested = "sandbox.garam.sh/restart-requested"
	AnnotationRestartObserved  = "sandbox.garam.sh/restart-observed"
)

// featurePlugins is the Guest Agent feature Apply plugins needs (ADR 0122
// item 16).
const featurePlugins = "plugins/v1"

// restartGrace is how long a restart's stop waits for the guest to go down.
const restartGrace = 30 * time.Second

// guestRefused reads the plugin a runtime's refusal of Apply plugins names
// when the guest refused it for its base (runtime-api.md, RA-176).
var guestRefused = regexp.MustCompile(`the guest refused plugin "([^"]+)"`)

// readyPlugin is a plugin of a Sandbox's list the node holds, at its place in
// the list's statuses.
type readyPlugin struct {
	at     int
	want   wantedPlugin
	pulled pulledPlugin
	// in is the name in the Machine of the container whose root the plugin
	// is merged into, once it is known.
	in string
	// on are its devices that are turned on.
	on []deviceOn
}

// layers are the digests of the plugin's usr layer and, when it has one, its
// etc layer.
func (r readyPlugin) layers() []string {
	out := []string{r.pulled.usr.String()}
	if r.pulled.etc != nil {
		out = append(out, r.pulled.etc.String())
	}
	return out
}

// applyPlugins brings the VM h to the plugins of ready (ADR 0122 items 3, 4,
// 6, 16) and writes each one's state in statuses: it attaches their layers
// from the node's cache, has the guest merge the whole list when it differs
// from the one applied last, and detaches the layers no plugin applied uses.
// A plugin that needs hardware the VM was not started with, or a VM whose
// Guest Agent does not state plugins/v1, is RestartRequired; a VM that does
// not run keeps each plugin's last state.
func (p *Plugins) applyPlugins(ctx context.Context, h heldVM, vm *pluginVM, ready []readyPlugin, statuses []pluginStatus, previous []pluginStatus) {
	set := func(r readyPlugin, state PluginState, reason, format string, args ...any) {
		statuses[r.at].State, statuses[r.at].Reason, statuses[r.at].Message = state, reason, fmt.Sprintf(format, args...)
	}
	resp, err := h.runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: h.machineID})
	if err != nil || resp.GetMachine().GetState() != v1alpha2.MachineState_MACHINE_STATE_RUNNING || h.stopped {
		for _, r := range ready {
			if old, ok := statusOf(previous, r.want.Name, statuses[r.at].Digest); ok {
				statuses[r.at].State, statuses[r.at].Reason, statuses[r.at].Message = old.State, old.Reason, old.Message
				continue
			}
			set(r, PluginPulling, ReasonWaitingForVM, "%s is on the node; the VM is not running", r.want.Ref)
		}
		return
	}
	m := resp.GetMachine()
	attached := map[string]bool{}
	for _, l := range m.GetLayers() {
		attached[l.GetDigest()] = true
	}
	p.saw(vm, attached)
	defer p.recordLayers(h, vm)
	if !slices.Contains(m.GetGuestAgent().GetFeatures(), featurePlugins) {
		for _, r := range ready {
			set(r, PluginRestartRequired, ReasonAgentLacksPlugins, "the VM's Guest Agent does not state %s; a restart boots the node's agent", featurePlugins)
		}
		p.detachUnused(ctx, h, m, nil)
		return
	}
	var apply []readyPlugin
	for _, r := range ready {
		req := r.pulled.config.Requires
		switch {
		case req.GPU:
			set(r, PluginRestartRequired, ReasonNeedsHardware, "it needs a GPU, which this node's runtime cannot give a VM yet")
		case req.NestedVirtualization && vm.unsupported:
			set(r, PluginFailed, ReasonHardwareUnsupported, "it needs nested virtualization, which the node's runtime refused at the VM's restart")
		case req.NestedVirtualization && !m.GetHardware().GetNestedVirtualization():
			set(r, PluginRestartRequired, ReasonNeedsHardware, "it needs nested virtualization, which a restart gives the VM")
		case req.MemoryBytes > m.GetResources().GetMemoryBytes():
			set(r, PluginFailed, ReasonNeedsMemory, "it needs %d bytes of memory and the VM has %d; give the Pod more memory", req.MemoryBytes, m.GetResources().GetMemoryBytes())
		case vm.refused[pluginKey(r)] != "":
			// Offered again it is refused again, and the list merged twice.
			set(r, PluginFailed, ReasonBaseMismatch, "%s", vm.refused[pluginKey(r)])
		default:
			name := cmp.Or(r.want.Container, h.main)
			switch {
			case h.layout != nil && !h.layout.has(name):
				set(r, PluginFailed, ReasonApplyFailed, "the Pod has no container %q to merge it into", name)
			case h.running[name] == "":
				set(r, PluginPulling, ReasonWaitingForVM, "%s is on the node; container %q is not running", r.want.Ref, name)
			default:
				r.in = h.running[name]
				apply = append(apply, r)
			}
		}
	}
	apply = slices.DeleteFunc(apply, func(r readyPlugin) bool {
		for _, d := range r.layers() {
			if attached[d] {
				continue
			}
			if _, err := h.runtime.AttachLayer(ctx, &v1alpha2.AttachLayerRequest{MachineId: h.machineID, Digest: d}); err != nil {
				set(r, PluginFailed, ReasonAttachFailed, "attach the layer %s: %v", d, err)
				return true
			}
			attached[d] = true
		}
		return false
	})
	notes := p.chooseDevices(m, apply)
	p.saw(vm, attached)
	for {
		key := appliedKey(apply)
		// A guest with no layer attached, and no list that failed, has
		// nothing merged.
		if vm.applied == key || vm.applied == "" && len(apply) == 0 && len(attached) == 0 && len(vm.into) == 0 {
			break
		}
		groups := h.groupsOf(apply, vm.into)
		err := h.applyAll(ctx, groups)
		if err == nil {
			vm.applied, vm.into = key, map[string]bool{}
			for _, r := range apply {
				vm.into[r.in] = true
			}
			break
		}
		// The guest may have merged any of it: the next list is sent
		// whatever it is, to every container named until then.
		vm.applied = ""
		for in := range groups {
			vm.into[in] = true
		}
		if name := refusedPlugin(err); name != "" {
			if i := slices.IndexFunc(apply, func(r readyPlugin) bool { return r.want.Name == name }); i >= 0 {
				set(apply[i], PluginFailed, ReasonBaseMismatch, "the VM's guest refused it: %v", err)
				vm.refused[pluginKey(apply[i])] = statuses[apply[i].at].Message
				apply = slices.Delete(apply, i, i+1)
				notes = p.chooseDevices(m, apply)
				continue
			}
		}
		for _, r := range apply {
			set(r, PluginFailed, ReasonApplyFailed, "apply the plugins: %v", err)
		}
		return
	}
	var on []deviceOn
	for _, r := range apply {
		on = append(on, r.on...)
	}
	p.computers.set(ctx, h, on, m.GetSharedMemoryBytes() > 0)
	for i, r := range apply {
		merged := fmt.Sprintf("%s %s merged", r.pulled.config.Name, r.pulled.config.Version)
		if r.pulled.unchecked != nil {
			// A plugin taken under a TrustPolicy whose signers cannot be read
			// says so for as long as it is applied.
			merged += ", its signature " + verdictText(r.pulled)
		}
		state, reason, devices := p.deviceState(h, r, notes[i])
		if devices != "" {
			merged += "; " + devices
		}
		if _, unknown := r.pulled.config.GuestServices(); len(unknown) > 0 {
			merged += "; " + strings.Join(unknown, "; ")
		}
		set(r, state, reason, "%s", merged)
	}
	p.detachUnused(ctx, h, &v1alpha2.Machine{Layers: layersOf(attached)}, apply)
}

// saw keeps the layers attached to vm.
func (p *Plugins) saw(vm *pluginVM, attached map[string]bool) {
	layers := slices.Sorted(maps.Keys(attached))
	p.mu.Lock()
	defer p.mu.Unlock()
	vm.layers, vm.inspected = layers, true
}

// recordLayers keeps in h's records the layers its VM was seen with, when
// they changed.
func (p *Plugins) recordLayers(h heldVM, vm *pluginVM) {
	layers := vm.layers
	if slices.Equal(layers, h.layers) {
		return
	}
	p.shim.update(h.key, func(c *container) { c.PluginLayers = layers })
}

// detachUnused detaches each layer of m no plugin of apply uses. A layer the
// guest still holds open is detached on a later pass.
func (p *Plugins) detachUnused(ctx context.Context, h heldVM, m *v1alpha2.Machine, apply []readyPlugin) {
	used := map[string]bool{}
	for _, r := range apply {
		for _, d := range r.layers() {
			used[d] = true
		}
	}
	for _, l := range m.GetLayers() {
		if used[l.GetDigest()] {
			continue
		}
		if _, err := h.runtime.DetachLayer(ctx, &v1alpha2.DetachLayerRequest{MachineId: h.machineID, Digest: l.GetDigest()}); err != nil {
			p.log.Warn("detach a plugin layer", "machine", h.machineID, "layer", l.GetDigest(), "error", err)
		}
	}
}

func layersOf(digests map[string]bool) []*v1alpha2.Layer {
	out := make([]*v1alpha2.Layer, 0, len(digests))
	for d := range digests {
		out = append(out, &v1alpha2.Layer{Digest: d})
	}
	return out
}

// appliedKey names a list of plugins as the guest merges it: each one's name
// and manifest digest and the devices whose drivers it runs, in order.
func appliedKey(apply []readyPlugin) string {
	var b strings.Builder
	b.WriteString("applied:")
	for _, r := range apply {
		b.WriteString(r.in + "/" + pluginKey(r))
		for _, d := range r.on {
			b.WriteString("+" + d.Kind)
		}
		b.WriteString(";")
	}
	return b.String()
}

// groupsOf is apply by container, each its own plugins in order, with none for
// a running container of into that apply does not name. With no container
// named, the main one has none.
func (h heldVM) groupsOf(apply []readyPlugin, into map[string]bool) map[string][]readyPlugin {
	groups := map[string][]readyPlugin{}
	for _, r := range apply {
		groups[r.in] = append(groups[r.in], r)
	}
	for _, in := range h.running {
		if _, named := groups[in]; !named && into[in] {
			groups[in] = nil
		}
	}
	if len(groups) == 0 {
		groups[h.running[h.main]] = nil
	}
	return groups
}

// applyAll has the guest merge the plugins of each container into its root, and
// unmerge every plugin of a container that has none.
func (h heldVM) applyAll(ctx context.Context, groups map[string][]readyPlugin) error {
	for _, in := range slices.Sorted(maps.Keys(groups)) {
		if _, err := h.runtime.ApplyPlugins(ctx, &v1alpha2.ApplyPluginsRequest{MachineId: h.machineID, Container: in, Plugins: guestPlugins(groups[in])}); err != nil {
			return err
		}
	}
	return nil
}

// pluginKey names one plugin by its name and manifest digest.
func pluginKey(r readyPlugin) string { return r.want.Name + "@" + r.want.Digest.String() }

// refusedPlugin answers the plugin a refusal of Apply plugins names as one
// the guest refused for its base, or "".
func refusedPlugin(err error) string {
	if v1alpha2.KindOf(err) != v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED {
		return ""
	}
	if m := guestRefused.FindStringSubmatch(err.Error()); m != nil {
		return m[1]
	}
	return ""
}

// guestPlugins is the runtime API's list of apply, in its order.
func guestPlugins(apply []readyPlugin) []*v1alpha2.Plugin {
	out := make([]*v1alpha2.Plugin, 0, len(apply))
	for _, r := range apply {
		c := r.pulled.config
		gp := &v1alpha2.Plugin{
			Name: r.want.Name, UsrLayer: r.pulled.usr.String(),
			Base:     &v1alpha2.PluginBase{OsId: c.Base.OSID, OsVersionId: c.Base.OSVersionID, Architecture: c.Base.Architecture},
			Services: pluginServices(c, r.on),
		}
		if r.pulled.etc != nil {
			gp.EtcLayer = r.pulled.etc.String()
		}
		out = append(out, gp)
	}
	return out
}

var restartPolicies = map[plugin.RestartPolicy]v1alpha2.RestartPolicy{
	plugin.RestartNo:        v1alpha2.RestartPolicy_RESTART_POLICY_NO,
	plugin.RestartOnFailure: v1alpha2.RestartPolicy_RESTART_POLICY_ON_FAILURE,
	plugin.RestartAlways:    v1alpha2.RestartPolicy_RESTART_POLICY_ALWAYS,
}

// pluginServices are the services of a plugin that run: a driver's program
// only while its device is on.
func pluginServices(c plugin.Config, on []deviceOn) []*v1alpha2.PluginService {
	services, _ := c.GuestServices()
	drivers := driverServices(c)
	out := make([]*v1alpha2.PluginService, 0, len(services))
	for _, s := range services {
		if drivers[s.Name] && !slices.ContainsFunc(on, func(d deviceOn) bool { return d.Service == s.Name }) {
			continue
		}
		out = append(out, &v1alpha2.PluginService{Name: s.Name, Argv: s.Argv, Restart: restartPolicies[s.Restart]})
	}
	return out
}

func statusOf(statuses []pluginStatus, name, digest string) (pluginStatus, bool) {
	i := slices.IndexFunc(statuses, func(s pluginStatus) bool { return s.Name == name && s.Digest == digest })
	if i < 0 {
		return pluginStatus{}, false
	}
	return statuses[i], true
}

// errHardwareUnsupported is a restart whose start the node's runtime refused
// the hardware of, so the VM was started without it.
var errHardwareUnsupported = errors.New("the node's runtime cannot give the hardware")

// restartVM stops the awake VM h and starts it again with hardware, keeping
// its root disk (ADR 0122 item 11). The watch takes neither the stop nor what
// it reads meanwhile as the container's end. A runtime that cannot give the
// hardware has the VM started without it, and errHardwareUnsupported is
// answered.
func (s *Shim) restartVM(ctx context.Context, h heldVM, hardware *v1alpha2.Hardware) error {
	defer s.sleep.turning(h.key)()
	defer s.sleep.use(h.key)()
	// They are opened again once the plugins are merged again.
	s.computers.sleep(h.key)
	s.mu.Lock()
	s.restarts[h.machineID]++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.restarts[h.machineID]++
		s.mu.Unlock()
	}()
	if _, err := h.runtime.StopMachine(ctx, &v1alpha2.StopMachineRequest{MachineId: h.machineID, GracePeriod: durationpb.New(restartGrace)}); err != nil {
		return fmt.Errorf("stop the VM: %w", err)
	}
	_, err := h.runtime.StartMachine(ctx, &v1alpha2.StartMachineRequest{MachineId: h.machineID, Hardware: hardware})
	unsupported := v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_UNSUPPORTED
	if unsupported {
		refused := err
		if _, err = h.runtime.StartMachine(ctx, &v1alpha2.StartMachineRequest{MachineId: h.machineID, Hardware: &v1alpha2.Hardware{}}); err != nil {
			return fmt.Errorf("start the VM without the hardware it was refused: %w", err)
		}
		err = fmt.Errorf("%w: %v", errHardwareUnsupported, refused)
	} else if err != nil {
		return fmt.Errorf("start the VM: %w", err)
	}
	if rerr := s.replayContainers(ctx, h); rerr != nil {
		return errors.Join(err, rerr)
	}
	return err
}

// replayContainers starts again the containers that ran in the VM h before its
// restart, each on the writable layer the restart kept (RA-195; ADR 0193 item
// 1.6): the restart ended each container with its VM, and the runtime starts
// it again under its name. A container that had ended before the restart, an
// init container that had run, is not started again.
func (s *Shim) replayContainers(ctx context.Context, h heldVM) error {
	s.mu.Lock()
	var replay []*container
	for _, c := range s.recs.containersOf(h.key) {
		if c.Proc.Status == statusRunning && len(c.Run) > 0 {
			replay = append(replay, c)
		}
	}
	s.mu.Unlock()
	var errs []error
	for _, c := range replay {
		s.mu.Lock()
		name := c.Name
		c.Proc.Relayed = 0
		err := s.save()
		s.mu.Unlock()
		if err != nil {
			errs = append(errs, err)
		}
		if _, err := h.runtime.StartContainer(ctx, &v1alpha2.StartContainerRequest{MachineId: h.machineID, Name: name}); err != nil {
			errs = append(errs, runtimeError("start container "+name+" in machine "+h.machineID, err))
		}
	}
	return errors.Join(errs...)
}

// restartIfAsked restarts the VM h once per value of the Sandbox's
// AnnotationRestartRequested, giving it the hardware ready's enabled plugins
// need, and records the value in AnnotationRestartObserved once the VM runs
// again. A VM that sleeps or is stopped is restarted once it is awake, and
// one whose list has plugins still pulled once they are pulled. It answers the
// Sandbox's resource version after its writes.
func (p *Plugins) restartIfAsked(ctx context.Context, sandbox nodeapi.Sandbox, h heldVM, vm *pluginVM, obj SandboxObject, ready []readyPlugin, pulling bool) (string, error) {
	rv := obj.ResourceVersion
	requested := obj.Annotations[AnnotationRestartRequested]
	if requested == "" || requested == obj.Annotations[AnnotationRestartObserved] {
		return rv, nil
	}
	// A restart whose write of the value failed, such as on a Sandbox
	// changed while the VM restarted, writes it again without restarting.
	if vm.restarted == requested {
		return p.sandboxes.SetAnnotation(ctx, sandbox, rv, AnnotationRestartObserved, &requested)
	}
	if pulling || h.stopped || h.disk != nil {
		return rv, nil
	}
	if _, asleep, _ := p.shim.sleep.asleep(h.key); asleep {
		return rv, nil
	}
	hardware := &v1alpha2.Hardware{}
	for _, r := range ready {
		if r.pulled.config.Requires.NestedVirtualization {
			hardware.NestedVirtualization = true
		}
	}
	err := p.shim.restartVM(ctx, h, hardware)
	switch {
	case errors.Is(err, errHardwareUnsupported):
		vm.unsupported = true
		p.log.Warn("restart the VM without the hardware its plugins need", "namespace", sandbox.Namespace, "name", sandbox.Name, "error", err)
	case err != nil:
		return rv, fmt.Errorf("restart the VM for %s %q: %w", AnnotationRestartRequested, requested, err)
	default:
		vm.unsupported = false
	}
	// The guest booted again and merged nothing.
	vm.applied = ""
	clear(vm.into)
	clear(vm.refused)
	vm.restarted = requested
	return p.sandboxes.SetAnnotation(ctx, sandbox, rv, AnnotationRestartObserved, &requested)
}
