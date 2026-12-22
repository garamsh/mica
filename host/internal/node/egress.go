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
// the cluster's EgressPolicies and EgressRoutes for the gateway's table.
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
	// Forbidden are prefixes no destination may resolve into, beside the
	// Machine prefixes each handler's micad reports.
	Forbidden []netip.Prefix
	// SecretNamespace is the gateway's namespace, which holds the Secrets
	// the EgressRoutes name; empty, no route is read or bound.
	SecretNamespace string
}

// Egress gives the egress gateway the node's workspaces (ADR 0118 items 6
// and 7): each VM by its address and the Pod's uid, with the hosts of the
// EgressPolicy its Pod's AnnotationEgressPolicy names and the EgressRoutes
// it names, each route's credential read from its Secret and sealed to the
// gateway's key (ADR 0175). The gateway knows nothing of Kubernetes; the
// table is all it is told.
type Egress struct {
	shim      *Shim
	pods      PodReader
	sandboxes SandboxReader
	policies  EgressPolicyReader
	routes    EgressRouteStore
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
	// sealedRoutes holds the value of each ready route as it was sealed
	// last, by route name.
	sealedRoutes map[string]routeSealed
	// keyless is set while the gateway answers no key, so that is logged
	// once.
	keyless bool
}

// NewEgress answers an Egress over shim's VMs. interval zero is
// DefaultEgressInterval.
func NewEgress(shim *Shim, pods PodReader, sandboxes SandboxReader, policies EgressPolicyReader, routes EgressRouteStore, gateway GatewayTable, opts EgressOptions, interval time.Duration, log *slog.Logger) *Egress {
	if interval == 0 {
		interval = DefaultEgressInterval
	}
	return &Egress{shim: shim, pods: pods, sandboxes: sandboxes, policies: policies, routes: routes, gateway: gateway, opts: opts, interval: interval, log: log,
		facts: map[string]podFacts{}, now: time.Now, refused: map[string]string{}, sealedRoutes: map[string]routeSealed{}}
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
		if ready, err = e.readyRoutes(ctx); err != nil {
			return egressapi.Table{}, err
		}
	}
	hostsOf := map[string][]string{}
	routesOf := map[string][]string{}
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
		hostsOf[key] = hosts
		routesOf[key] = p.Spec.Routes
	}

	t := egressapi.Table{Listen: e.opts.Listen, Forbidden: slices.Clone(e.opts.Forbidden), Workspaces: []egressapi.Workspace{}}
	prefixes, err := e.machinePrefixes(ctx)
	if err != nil {
		return egressapi.Table{}, err
	}
	t.Forbidden = append(t.Forbidden, prefixes...)

	held := e.shim.heldVMs()
	uids := map[string]bool{}
	bound := map[string]bool{}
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
		hosts := hostsOf[sandbox.Namespace+"/"+f.policy]
		if f.policy == "" || hosts == nil {
			hosts = []string{}
		}
		w := egressapi.Workspace{ID: h.podUID, Source: source, Hosts: hosts, Sandbox: f.sandbox, Principal: f.principal}
		e.bindRoutes(&w, routesOf[sandbox.Namespace+"/"+f.policy], ready, bound)
		t.Workspaces = append(t.Workspaces, w)
	}
	for _, name := range slices.Sorted(maps.Keys(bound)) {
		t.Secrets = append(t.Secrets, ready[name])
	}
	maps.DeleteFunc(e.facts, func(uid string, _ podFacts) bool { return !uids[uid] })
	return t, nil
}

// bindRoutes binds w to each ready route of names, by the route's
// placeholder, and lets it reach the route's hosts, marking each route it
// binds in bound. A workspace whose hosts would then be more than the
// gateway takes binds none.
func (e *Egress) bindRoutes(w *egressapi.Workspace, names []string, ready map[string]egressapi.Secret, bound map[string]bool) {
	hosts := slices.Clone(w.Hosts)
	var bindings []egressapi.Binding
	for _, name := range names {
		s, ok := ready[name]
		if !ok {
			continue
		}
		if s.Provider == egressapi.ProviderBroker && (w.Sandbox == nil || w.Principal == "") {
			continue
		}
		bindings = append(bindings, egressapi.Binding{Placeholder: workspaceapi.RoutePlaceholder(name), Secret: s.SecretRef})
		for _, h := range s.Hosts {
			if !slices.Contains(hosts, h) {
				hosts = append(hosts, h)
			}
		}
	}
	if len(hosts) > egressapi.MaxHosts {
		e.log.Warn("a workspace's hosts and its routes' hosts are more than the gateway takes: it binds no route", "workspace", w.ID, "max", egressapi.MaxHosts)
		return
	}
	for _, b := range bindings {
		bound[b.Secret.Name] = true
	}
	w.Hosts, w.Bindings = hosts, bindings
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
// no destination of the gateway's may resolve into.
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
// AnnotationPrincipal is set, so that no broker secret is bound for a workspace without them.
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
