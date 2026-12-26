package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/garamsh/sluice/egressapi"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/garamsh/mica/lib/nodeapi"
	v1alpha2 "github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// DefaultEgressInterval is how often the Egress looks at the node's VMs and
// the cluster's EgressPolicies and ModelProviders for the gateway's table.
const DefaultEgressInterval = 5 * time.Second

// EgressPolicyReader lists the EgressPolicies of every namespace.
type EgressPolicyReader interface {
	EgressPolicies(ctx context.Context) ([]workspaceapi.EgressPolicy, error)
}

// SandboxOwnerKind and SandboxOwnerGroup name the owner reference of a Pod that a Sandbox
// (agents.x-k8s.io) makes.
const (
	sandboxOwnerKind  = "Sandbox"
	sandboxOwnerGroup = "agents.x-k8s.io"
)

// GatewayTable is the egress gateway's control API as the node agent uses
// it; *egressapi.Client is one.
type GatewayTable interface {
	SetTable(ctx context.Context, t egressapi.Table) error
	Health(ctx context.Context) (egressapi.Health, error)
	Keys(ctx context.Context) ([]egressapi.Key, error)
}

// EgressOptions is what the gateway's table holds besides the workspaces.
type EgressOptions struct {
	// Listen is the address the gateway listens on, which micad's
	// network.gateway.address names.
	Listen netip.Addr
	// Forbidden are the installation's own ranges, its Services', Pods' and
	// nodes', which no destination may resolve into. Empty, no workspace is
	// given the internet.
	Forbidden []netip.Prefix
	// Internal are the destinations, each "<name>:<port>", that may resolve
	// into an internal address for a workspace whose policy's hosts name the
	// same one.
	Internal []string
	// SecretNamespace is the gateway's namespace, which holds the Secrets
	// the ModelProviders name; empty, no provider is read or bound.
	SecretNamespace string
}

// Egress gives the egress gateway the node's workspaces (ADR 0118 items 6
// and 7): each VM by its address and the Pod's uid, with the hosts of the
// EgressPolicy its Pod's AnnotationEgressPolicy names and the ModelProviders
// its routes name, each provider's key read from its Secret and sealed to the
// gateway's key (ADR 0229). The gateway knows nothing of Kubernetes; the
// table is all it is told. A policy's internet and connections are in the
// table as well (ADR 0231).
type Egress struct {
	shim      *Shim
	pods      PodReader
	sandboxes SandboxReader
	policies  EgressPolicyReader
	providers ModelProviderStore
	gateway   GatewayTable
	opts      EgressOptions
	interval  time.Duration
	log       *slog.Logger

	// facts holds, by Pod uid, what the Pod and its Sandbox say of the
	// workspace, read again once older than factsResync.
	facts map[string]podFacts
	now   func() time.Time
	// set is the table the gateway took last; nil before it took one.
	set *egressapi.Table
	// refused holds the policies whose hosts were refused, by namespace/name
	// and resource version, so each is logged once.
	refused map[string]string
	// sealedProviders holds the key of each ready provider as it was sealed
	// last, by provider name.
	sealedProviders map[string]providerSealed
	// keyless is set while the gateway answers no key, so that is logged
	// once.
	keyless bool
}

// NewEgress answers an Egress over shim's VMs. interval zero is
// DefaultEgressInterval.
func NewEgress(shim *Shim, pods PodReader, sandboxes SandboxReader, policies EgressPolicyReader, providers ModelProviderStore, gateway GatewayTable, opts EgressOptions, interval time.Duration, log *slog.Logger) *Egress {
	if interval == 0 {
		interval = DefaultEgressInterval
	}
	return &Egress{shim: shim, pods: pods, sandboxes: sandboxes, policies: policies, providers: providers, gateway: gateway, opts: opts, interval: interval, log: log,
		facts: map[string]podFacts{}, now: time.Now, refused: map[string]string{}, sealedProviders: map[string]providerSealed{}}
}

// Run sets the gateway's table every interval until ctx ends.
func (e *Egress) Run(ctx context.Context) {
	tick := time.NewTicker(e.interval)
	defer tick.Stop()
	for {
		if err := e.sync(ctx); err != nil && ctx.Err() == nil {
			e.log.Warn("the egress gateway's table is not set", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// sync sets the table the node's VMs call for, when the gateway holds
// another or none. A table that cannot be made leaves the one the gateway
// holds.
func (e *Egress) sync(ctx context.Context) error {
	t, err := e.table(ctx)
	if err != nil {
		return err
	}
	if e.set != nil && sameTable(*e.set, t) {
		health, err := e.gateway.Health(ctx)
		if err == nil && health.Table {
			return nil
		}
	}
	if err := e.gateway.SetTable(ctx, t); err != nil {
		e.set = nil
		return err
	}
	e.set = &t
	return nil
}

// table makes the gateway's table from the node's VMs that run.
func (e *Egress) table(ctx context.Context) (egressapi.Table, error) {
	policies, err := e.policies.EgressPolicies(ctx)
	if err != nil {
		return egressapi.Table{}, fmt.Errorf("list EgressPolicies: %w", err)
	}
	ready := map[string]egressapi.Secret{}
	if e.opts.SecretNamespace != "" {
		if ready, err = e.readyProviders(ctx); err != nil {
			return egressapi.Table{}, err
		}
	}
	specs := map[string]workspaceapi.EgressPolicySpec{}
	for _, p := range policies {
		key := p.Namespace + "/" + p.Name
		hosts, err := checkHosts(p.Spec.Hosts)
		if err != nil {
			if e.refused[key] != p.ResourceVersion {
				e.log.Warn("an EgressPolicy's hosts are refused: its workspaces reach no host", "namespace", p.Namespace, "name", p.Name, "error", err)
				e.refused[key] = p.ResourceVersion
			}
			continue
		}
		delete(e.refused, key)
		spec := p.Spec
		spec.Hosts = hosts
		specs[key] = spec
	}

	t := egressapi.Table{Listen: e.opts.Listen, Forbidden: slices.Clone(e.opts.Forbidden), Workspaces: []egressapi.Workspace{}}
	if t.WorkspacePrefixes, err = e.machinePrefixes(ctx); err != nil {
		return egressapi.Table{}, err
	}

	held := e.shim.heldVMs()
	uids := map[string]bool{}
	bound := map[string]bool{}
	connected := map[string]egressapi.Secret{}
	for _, sandbox := range slices.SortedFunc(maps.Keys(held), compareSandbox) {
		h := held[sandbox]
		uids[h.podUID] = true
		if h.stopped {
			continue
		}
		source, ok := e.source(ctx, h)
		if !ok {
			continue
		}
		f, err := e.factsOf(ctx, sandbox.Namespace, sandbox.Name, h.podUID)
		if err != nil {
			e.log.Warn("the EgressPolicy of the Pod", "namespace", sandbox.Namespace, "name", sandbox.Name, "error", err)
			continue
		}
		var spec workspaceapi.EgressPolicySpec
		if f.policy != "" {
			spec = specs[sandbox.Namespace+"/"+f.policy]
		}
		w := egressapi.Workspace{ID: h.podUID, Source: source, Hosts: []string{}, Sandbox: f.sandbox, Principal: f.principal}
		w.Hosts = append(w.Hosts, spec.Hosts...)
		w.Internet = spec.Internet && len(e.opts.Forbidden) > 0
		w.Internal = internalOf(e.opts.Internal, spec.Hosts)
		bindRoutes(&w, withoutBoth(spec.Routes, spec.Connections), ready, bound)
		e.bindConnections(&w, spec, connected)
		t.Workspaces = append(t.Workspaces, w)
	}
	for _, name := range slices.Sorted(maps.Keys(bound)) {
		t.Secrets = append(t.Secrets, ready[name])
	}
	for _, name := range slices.Sorted(maps.Keys(connected)) {
		t.Secrets = append(t.Secrets, connected[name])
	}
	maps.DeleteFunc(e.facts, func(uid string, _ podFacts) bool { return !uids[uid] })
	return t, nil
}

// bindRoutes binds w to each ready ModelProvider of names, by the provider's
// placeholder, marking each it binds in bound. It adds no host to w's: a
// model is reached at the gateway's LLM listener alone. A name that is also a
// connection's of the policy is taken out of names before, by withoutBoth.
func bindRoutes(w *egressapi.Workspace, names []string, ready map[string]egressapi.Secret, bound map[string]bool) {
	for _, name := range names {
		s, ok := ready[name]
		if !ok || slices.ContainsFunc(w.Bindings, func(b egressapi.Binding) bool { return b.Secret == s.SecretRef }) {
			continue
		}
		w.Bindings = append(w.Bindings, egressapi.Binding{Placeholder: workspaceapi.RoutePlaceholder(name), Secret: s.SecretRef})
		bound[name] = true
	}
}

// checkHosts answers the hosts when the gateway takes every one of them.
func checkHosts(hosts []string) ([]string, error) {
	if len(hosts) > egressapi.MaxHosts {
		return nil, fmt.Errorf("names more than %d hosts", egressapi.MaxHosts)
	}
	for _, h := range hosts {
		if _, err := egressapi.ParseDestination(h); err != nil {
			return nil, err
		}
	}
	return slices.Clone(hosts), nil
}

// machinePrefixes are the Machine prefixes every handler's micad reports, which
// each workspace's source is in and no destination of the gateway's may resolve
// into.
func (e *Egress) machinePrefixes(ctx context.Context) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, handler := range slices.Sorted(maps.Keys(e.shim.runtimes)) {
		info, err := e.shim.runtimes[handler].GetRuntimeInfo(ctx, &v1alpha2.GetRuntimeInfoRequest{})
		if err != nil {
			return nil, fmt.Errorf("runtime info of handler %s: %w", handler, err)
		}
		for _, s := range info.GetMachinePrefixes() {
			p, err := netip.ParsePrefix(s)
			if err != nil {
				return nil, fmt.Errorf("handler %s reports the Machine prefix %q: %w", handler, s, err)
			}
			out = append(out, p.Masked())
		}
	}
	return out, nil
}

// source answers the VM's IPv4 address, which the gateway knows its
// connections by; false for a VM micad does not run now, such as one asleep on
// the node's disk.
func (e *Egress) source(ctx context.Context, h heldVM) (netip.Addr, bool) {
	resp, err := h.runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: h.machineID})
	if err != nil {
		return netip.Addr{}, false
	}
	for _, a := range resp.GetMachine().GetAddresses() {
		addr, err := netip.ParseAddr(a)
		if prefix, perr := netip.ParsePrefix(a); perr == nil {
			addr, err = prefix.Addr(), nil
		}
		if err == nil && addr.Is4() {
			return addr, true
		}
	}
	return netip.Addr{}, false
}

// podFacts is what the node agent reads of a workspace besides its VM: the name its Pod's
// AnnotationEgressPolicy gives, empty for none, and the Sandbox that owns the Pod with the
// principal on it (ADR 0174 item 7), both nil and empty unless the Pod has a Sandbox owner whose
// AnnotationPrincipal is set.
type podFacts struct {
	policy    string
	sandbox   *egressapi.Sandbox
	principal string
	read      time.Time
}

// factsResync is how long what a Pod and its Sandbox give is kept before it is read again, so a
// principal set on the Sandbox after its Pod started, or taken off, is seen.
const factsResync = 30 * time.Second

// factsOf answers what the Pod and its Sandbox give, reading each again once factsResync has
// passed. A Sandbox that cannot be read leaves the facts unread, to be tried again on the next
// pass; one that is not there, or whose uid is not the owner reference's, gives no identity.
func (e *Egress) factsOf(ctx context.Context, namespace, name, uid string) (podFacts, error) {
	if f, ok := e.facts[uid]; ok && e.now().Sub(f.read) < factsResync {
		return f, nil
	}
	pod, err := e.pods.Pod(ctx, namespace, name)
	if err != nil {
		return podFacts{}, err
	}
	if pod.UID != uid {
		return podFacts{}, fmt.Errorf("the Pod's uid is %q, the VM's %q", pod.UID, uid)
	}
	f := podFacts{policy: pod.Annotations[workspaceapi.AnnotationEgressPolicy], read: e.now()}
	if owner, ok := sandboxOwner(pod.Owners); ok && e.sandboxes != nil {
		obj, err := e.sandboxes.Sandbox(ctx, nodeapi.Sandbox{Namespace: namespace, Name: owner.Name})
		switch {
		case errors.Is(err, ErrSandboxNotFound):
		case err != nil:
			return podFacts{}, fmt.Errorf("read the Sandbox %s/%s: %w", namespace, owner.Name, err)
		case obj.UID == string(owner.UID) && obj.Annotations[workspaceapi.AnnotationPrincipal] != "":
			f.sandbox = &egressapi.Sandbox{Namespace: namespace, Name: owner.Name, UID: obj.UID}
			f.principal = obj.Annotations[workspaceapi.AnnotationPrincipal]
		}
	}
	e.facts[uid] = f
	return f, nil
}

// sandboxOwner answers the owner reference of a Sandbox of agent-sandbox, if the Pod has one.
func sandboxOwner(owners []metav1.OwnerReference) (metav1.OwnerReference, bool) {
	for _, o := range owners {
		if o.Kind != sandboxOwnerKind {
			continue
		}
		if g, _, _ := strings.Cut(o.APIVersion, "/"); g == sandboxOwnerGroup {
			return o, true
		}
	}
	return metav1.OwnerReference{}, false
}

// sameTable reports whether two tables of the node agent's are the same.
func sameTable(a, b egressapi.Table) bool { return reflect.DeepEqual(a, b) }
