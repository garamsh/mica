package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/garamsh/sluice/egressapi"
	"golang.org/x/mod/semver"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/garamsh/mica/lib/nodeapi"
	v1alpha2 "github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// DefaultEgressInterval is how often the Egress looks at the node's VMs and
// the cluster's EgressPolicies and ModelProviders for the gateway's table.
const DefaultEgressInterval = 5 * time.Second

// passTimeout bounds making and setting one table, so that a gateway or a
// micad that hangs holds up no other pass, nor a door that waits for its own.
const passTimeout = 30 * time.Second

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
	// Authority answers the certificate of a workspace's CA, in PEM, and an
	// *egressapi.Error of status 404 for one the gateway made no CA for.
	Authority(ctx context.Context, id string) (string, error)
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
	// NodeAPI is the node API's address and port on this node, as
	// NodeAPIService answers it; the zero value opens none.
	NodeAPI netip.AddrPort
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
	// sources holds, by Pod uid, the address its Machine last answered; mu
	// guards it while the addresses are read side by side.
	mu      sync.Mutex
	sources map[string]sourceRead
	now     func() time.Time
	// set is the table the gateway took last; nil before it took one.
	set *egressapi.Table
	// refused holds the policies whose hosts were refused, by namespace/name
	// and resource version, so each is logged once.
	refused map[string]string
	// unfit holds, by workspace, why the gateway would refuse what it was
	// last given, so each reason is logged once.
	unfit map[string]string
	// sealedProviders holds the key of each ready provider as it was sealed
	// last, by provider name.
	sealedProviders map[string]providerSealed
	// keyless is set while the gateway answers no key, so that is logged
	// once.
	keyless bool
	// doors are the sockets of containers that are no VM; nil for none.
	doors DoorKeeper
	// unserved holds, by door, why the last table does not carry all its
	// policy names.
	unserved map[string]error
	// addressed is whether the gateway takes an address in a secret's hosts
	// and the table's hostServices; it is what the last health said.
	addressed bool
	// untrusted is set while a door may lack the certificate of the CA the
	// gateway made for it.
	untrusted bool
	// turn holds a value while a table is being set.
	turn chan struct{}
}

// NewEgress answers an Egress over shim's VMs. interval zero is
// DefaultEgressInterval.
func NewEgress(shim *Shim, pods PodReader, sandboxes SandboxReader, policies EgressPolicyReader, providers ModelProviderStore, gateway GatewayTable, opts EgressOptions, interval time.Duration, log *slog.Logger) *Egress {
	if interval == 0 {
		interval = DefaultEgressInterval
	}
	return &Egress{shim: shim, pods: pods, sandboxes: sandboxes, policies: policies, providers: providers, gateway: gateway, opts: opts, interval: interval, log: log,
		facts: map[string]podFacts{}, sources: map[string]sourceRead{}, now: time.Now, refused: map[string]string{}, unfit: map[string]string{}, sealedProviders: map[string]providerSealed{}, turn: make(chan struct{}, 1)}
}

// Run sets the gateway's table every interval until ctx ends.
func (e *Egress) Run(ctx context.Context) {
	tick := time.NewTicker(e.interval)
	defer tick.Stop()
	for {
		if err := e.Sync(ctx); err != nil && ctx.Err() == nil {
			e.log.Warn("the egress gateway's table is not set", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// containersSince is the gateway's first release whose table names a container;
// one before it refuses the whole table for it (sluice ADR 0035).
const containersSince = "v0.1.0-dev.16"

// addressesSince is the gateway's first release that takes an address in a
// secret's hosts and the table's hostServices; one before it refuses the whole
// table for either (sluice ADR 0037).
const addressesSince = "v0.1.0-dev.18"

// sync sets the table the node's VMs and doors call for, when the gateway holds
// another or none. A table that cannot be made leaves the one the gateway
// holds.
func (e *Egress) sync(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, passTimeout)
	defer cancel()
	// The gateway may have been replaced by one of another release.
	health, unwell := e.gateway.Health(ctx)
	e.addressed = semver.Compare(health.Version, addressesSince) >= 0
	t, err := e.table(ctx, semver.Compare(health.Version, containersSince) >= 0)
	if err != nil {
		return err
	}
	if unwell != nil {
		e.set = nil
		return fmt.Errorf("the gateway's health: %w", unwell)
	}
	if e.set == nil || !sameTable(*e.set, t) || !health.Table {
		if err := e.setTable(ctx, t); err != nil {
			return err
		}
	}
	if err := e.unlockDoors(ctx); err != nil {
		return err
	}
	if e.untrusted {
		e.trustDoors(ctx)
	}
	return nil
}

// setTable has the gateway take t.
func (e *Egress) setTable(ctx context.Context, t egressapi.Table) error {
	if err := e.gateway.SetTable(ctx, t); err != nil {
		e.set = nil
		return err
	}
	e.set, e.untrusted = &t, true
	return nil
}

// table makes the gateway's table from the node's VMs that run and its doors,
// naming the doors' containers where the gateway knows them.
func (e *Egress) table(ctx context.Context, containers bool) (egressapi.Table, error) {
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
		if !e.addressed && slices.ContainsFunc(hosts, isAddress) {
			if e.refused[key] != p.ResourceVersion {
				e.log.Warn("an EgressPolicy names an address, which the gateway on this node takes from release "+addressesSince+": it is left out", "namespace", p.Namespace, "name", p.Name)
				e.refused[key] = p.ResourceVersion
			}
			hosts = slices.DeleteFunc(hosts, isAddress)
		} else {
			delete(e.refused, key)
		}
		spec := p.Spec
		spec.Hosts = hosts
		specs[key] = spec
	}

	t := draft{ready: ready, bound: map[string]bool{}, connected: map[string]egressapi.Secret{},
		Table: egressapi.Table{Listen: e.opts.Listen, Forbidden: slices.Clone(e.opts.Forbidden), Workspaces: []egressapi.Workspace{}}}
	if e.addressed && e.opts.NodeAPI.IsValid() {
		t.HostServices = []string{e.opts.NodeAPI.String()}
	}
	if t.WorkspacePrefixes, err = e.machinePrefixes(ctx); err != nil {
		return egressapi.Table{}, err
	}

	held := e.shim.heldVMs()
	uids := map[string]bool{}
	sandboxes := slices.SortedFunc(maps.Keys(held), compareSandbox)
	// Every address is read before a workspace is put in: the gateway refuses a
	// table that gives one address to two, so a kept address another holds now
	// is known first.
	sources := e.sourcesOf(ctx, held)
	taken := map[netip.Addr]bool{}
	for _, h := range held {
		uids[h.podUID] = true
		if s, known := sources[h.podUID]; known && s.answered {
			taken[s.addr] = true
		}
	}
	for _, sandbox := range sandboxes {
		h := held[sandbox]
		s, known := sources[h.podUID]
		if !known {
			continue
		}
		// A kept address another workspace is at is left out.
		if !s.answered {
			if taken[s.addr] {
				delete(e.sources, h.podUID)
				continue
			}
			taken[s.addr] = true
		}
		source, fresh := s.addr, s.fresh
		f, gone := e.factsOf(ctx, sandbox.Namespace, sandbox.Name, h.podUID)
		if gone {
			continue
		}
		bare := egressapi.Workspace{ID: h.podUID, Source: source, Hosts: []string{}}
		given := rights{w: bare}
		if fresh {
			var spec workspaceapi.EgressPolicySpec
			if f.policy != "" {
				spec = specs[sandbox.Namespace+"/"+f.policy]
			}
			w := bare
			w.Sandbox, w.Principal = f.sandbox, f.principal
			given = e.rightsOf(w, spec, ready)
		}
		e.noteUnfit(h.podUID, sandbox.Namespace, sandbox.Name, t.add(given, bare, maxTable))
	}
	doors, err := e.addDoors(&t, specs, containers)
	if err != nil {
		return egressapi.Table{}, err
	}
	t.Secrets = t.secrets()
	maps.DeleteFunc(e.facts, func(uid string, _ podFacts) bool { return !uids[uid] })
	maps.DeleteFunc(e.sources, func(uid string, _ sourceRead) bool { return !uids[uid] })
	maps.DeleteFunc(e.unfit, func(id, _ string) bool { return !uids[id] && !doors[id] })
	return t.Table, nil
}

// draft is a table being made, with the secrets its workspaces bind: the names
// of those of ready, and the connections' by name.
type draft struct {
	egressapi.Table
	ready     map[string]egressapi.Secret
	bound     map[string]bool
	connected map[string]egressapi.Secret
}

// rights are a workspace with what its policy gives it: the names of the
// ModelProviders it binds and the secrets of its connections.
type rights struct {
	w       egressapi.Workspace
	names   map[string]bool
	secrets map[string]egressapi.Secret
}

// secrets are the secrets the workspaces bind.
func (d *draft) secrets() []egressapi.Secret {
	return secretsOf(rights{names: d.bound, secrets: d.connected}, d.ready)
}

// secretsOf are the secrets given binds.
func secretsOf(given rights, ready map[string]egressapi.Secret) []egressapi.Secret {
	var out []egressapi.Secret
	for _, name := range slices.Sorted(maps.Keys(given.names)) {
		out = append(out, ready[name])
	}
	for _, name := range slices.Sorted(maps.Keys(given.secrets)) {
		out = append(out, given.secrets[name])
	}
	return out
}

// add puts a workspace into the table with the rights given, or, where the
// gateway would refuse them or they take more than most bytes of the table, as
// bare, which has none, and answers why. One that cannot be put in with no right
// either, as one at an address outside every Machine prefix, is left out.
func (d *draft) add(given rights, bare egressapi.Workspace, most int) error {
	refused := d.checkAlone(given, most)
	if refused != nil {
		given = rights{w: bare}
		if d.checkAlone(given, most) != nil {
			return refused
		}
	}
	maps.Copy(d.bound, given.names)
	maps.Copy(d.connected, given.secrets)
	d.Workspaces = append(d.Workspaces, given.w)
	return refused
}

// checkAlone is the gateway's check of the table with given's as its one
// workspace, beside the secrets it binds, which take most bytes at most. The
// gateway refuses a table whole, so what it would refuse of one workspace is
// found before that one is put in.
func (d *draft) checkAlone(given rights, most int) error {
	t := d.Table
	t.Workspaces, t.Secrets = []egressapi.Workspace{given.w}, secretsOf(given, d.ready)
	if _, err := t.Check(); err != nil {
		return err
	}
	b, err := json.Marshal([]any{t.Workspaces, t.Secrets})
	if err != nil {
		return err
	}
	if len(b) > most {
		return fmt.Errorf("it takes %d bytes of the gateway's table, and it may take %d", len(b), most)
	}
	return nil
}

// noteUnfit logs, once, why the gateway would refuse what the workspace of id
// is given; nil is one it takes.
func (e *Egress) noteUnfit(id, namespace, name string, err error) {
	if err == nil {
		delete(e.unfit, id)
		return
	}
	if e.unfit[id] != err.Error() {
		e.log.Warn("the gateway would refuse what a workspace is given: it is given no right", "id", id, "namespace", namespace, "name", name, "error", err)
		e.unfit[id] = err.Error()
	}
}

// rightsOf answers w with what spec gives it.
func (e *Egress) rightsOf(w egressapi.Workspace, spec workspaceapi.EgressPolicySpec, ready map[string]egressapi.Secret) rights {
	w = e.reachOf(w, spec)
	names, secrets := map[string]bool{}, map[string]egressapi.Secret{}
	bindRoutes(&w, withoutBoth(spec.Routes, spec.Connections), ready, names)
	e.bindConnections(&w, spec, secrets)
	return rights{w: w, names: names, secrets: secrets}
}

// reachOf answers w with the destinations spec gives it.
func (e *Egress) reachOf(w egressapi.Workspace, spec workspaceapi.EgressPolicySpec) egressapi.Workspace {
	w.Hosts = append(w.Hosts, spec.Hosts...)
	w.Internet = spec.Internet && len(e.opts.Forbidden) > 0
	w.Internal = internalOf(e.opts.Internal, spec.Hosts)
	return w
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
		if _, err := egressapi.ParseHost(h); err != nil {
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

// sourceRead is the address a Machine last answered and when.
type sourceRead struct {
	machine string
	addr    netip.Addr
	read    time.Time
}

// vmSource is a VM's IPv4 address, which the gateway knows its connections by.
// answered is false for one micad did not answer now, and fresh false for one
// kept past readKept, whose VM stays at it with no right.
type vmSource struct {
	addr            netip.Addr
	answered, fresh bool
}

// sourcesOf answers the address of each running VM of held, by Pod uid, reading
// them side by side.
func (e *Egress) sourcesOf(ctx context.Context, held map[nodeapi.Sandbox]heldVM) map[string]vmSource {
	out := map[string]vmSource{}
	var reads sync.WaitGroup
	for _, h := range held {
		if h.stopped {
			continue
		}
		reads.Go(func() {
			if s, known := e.source(ctx, h); known {
				e.mu.Lock()
				defer e.mu.Unlock()
				out[h.podUID] = s
			}
		})
	}
	reads.Wait()
	return out
}

// source is the address of h's VM; known is false for a VM micad does not hold,
// such as one asleep on the node's disk. Where micad does not answer, the
// address it answered last stands.
func (e *Egress) source(ctx context.Context, h heldVM) (vmSource, bool) {
	resp, err := h.runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: h.machineID})
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case err == nil:
		for _, a := range resp.GetMachine().GetAddresses() {
			addr, err := netip.ParseAddr(a)
			if prefix, perr := netip.ParsePrefix(a); perr == nil {
				addr, err = prefix.Addr(), nil
			}
			if err == nil && addr.Is4() {
				e.sources[h.podUID] = sourceRead{machine: h.machineID, addr: addr, read: e.now()}
				return vmSource{addr: addr, answered: true, fresh: true}, true
			}
		}
	case v1alpha2.KindOf(err) != v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND:
		e.log.Warn("inspect a VM", "machine", h.machineID, "error", err)
		if last, ok := e.sources[h.podUID]; ok && last.machine == h.machineID {
			return vmSource{addr: last.addr, fresh: e.now().Sub(last.read) < readKept}, true
		}
		return vmSource{}, false
	}
	delete(e.sources, h.podUID)
	return vmSource{}, false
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

// factsResync is how long what a Pod and its Sandbox give is used before it is read again, so a
// principal set on the Sandbox after its Pod started, or taken off, is seen. readKept is how long
// after its last read what a Pod, its Sandbox or its Machine gave still stands while reading it
// fails. What is taken back while the reads fail is taken from the gateway by the first table made
// after readKept: about 30 seconds after the last read, with the table's interval, and as much later
// as the table takes to be read.
const (
	factsResync = 15 * time.Second
	readKept    = 25 * time.Second
)

// factsOf answers what the Pod and its Sandbox give, reading them again once factsResync has
// passed; gone is a Pod the API server no longer holds. Where they are not read, what was read last
// stands until readKept, and then nothing is given: the facts are empty.
func (e *Egress) factsOf(ctx context.Context, namespace, name, uid string) (f podFacts, gone bool) {
	last, held := e.facts[uid]
	if held && e.now().Sub(last.read) < factsResync {
		return last, false
	}
	f, err := e.readFacts(ctx, namespace, name, uid)
	switch {
	case errors.Is(err, ErrPodNotFound):
		delete(e.facts, uid)
		return podFacts{}, true
	case err != nil:
		e.log.Warn("the EgressPolicy of the Pod", "namespace", namespace, "name", name, "error", err)
		if held && e.now().Sub(last.read) < readKept {
			return last, false
		}
		return podFacts{}, false
	}
	e.facts[uid] = f
	return f, false
}

// readFacts reads the Pod and its Sandbox. A Pod of another uid than the VM's is not the VM's Pod,
// which is gone. A Sandbox that is not there, or whose uid is not the owner reference's, gives no
// identity.
func (e *Egress) readFacts(ctx context.Context, namespace, name, uid string) (podFacts, error) {
	pod, err := e.pods.Pod(ctx, namespace, name)
	if err != nil {
		return podFacts{}, err
	}
	if pod.UID != uid {
		return podFacts{}, fmt.Errorf("%w: the Pod's uid is %q, the VM's %q", ErrPodNotFound, pod.UID, uid)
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
