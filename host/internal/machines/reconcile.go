package machines

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"time"

	"github.com/garamsh/mvmd/lib/hostapi"
	"github.com/garamsh/mvmd/lib/machineapi"
	"github.com/garamsh/mvmd/lib/routeapi"
)

// The microVM states the host reports.
const (
	vmCreated = "created"
	vmRunning = "running"
	vmPaused  = "paused"
	vmFaulted = "faulted"
)

// The reasons a Machine waits or failed for, which its status reads.
const (
	reasonSnapshotPending = "waiting for the snapshot it is restored from to be taken"
	reasonSnapshotGone    = "the snapshot it is restored from is gone or failed"
)

// microVMName and diskSnapshotName are the names the reconciler gives a Machine's microVM and a
// snapshot's disk snapshots on the host, which it alone makes there.
var (
	microVMName      = regexp.MustCompile(`^` + machineapi.MachinePrefix + `([0-9a-f]{16})-0$`)
	diskSnapshotName = regexp.MustCompile(`^s-([0-9a-f]{16})-[0-9]+$`)
)

// Run reconciles at the interval, and at once after each write of the API, until ctx ends.
func (s *Server) Run(ctx context.Context) {
	t := time.NewTicker(s.o.Interval)
	defer t.Stop()
	for {
		if err := s.Reconcile(ctx); err != nil && ctx.Err() == nil {
			s.o.Log.Warn("a pass of the Machine reconciler failed", "err", err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.wake:
		}
	}
}

// Reconcile makes the host hold what the records ask, once: each Machine's microVM made, started,
// stopped or deleted, each pending snapshot taken, what no record names deleted, and the proxy's
// routes put.
func (s *Server) Reconcile(ctx context.Context) error {
	var errs []error
	// The secrets reach the gateway before the create of a Machine that binds one, so that its
	// workspace's CA is in its guest from its first boot; a create the gateway refuses for want of
	// one is 409, which the next pass retries. They are given before the microVMs are listed, which
	// they do not need, so a delete or a narrowing of a secret reaches the gateway while mvmd's list
	// fails.
	if err := s.giveSecrets(ctx); err != nil {
		errs = append(errs, fmt.Errorf("give the egress gateway the secrets: %w", err))
	}
	if err := s.takeRecords(); err != nil {
		errs = append(errs, fmt.Errorf("take the egress gateway's records: %w", err))
	}
	list, err := s.o.Host.MicroVMs(ctx)
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("list the microVMs: %w", err))...)
	}
	vms := map[string]hostapi.MicroVM{}
	for _, vm := range list {
		vms[vm.Name] = vm
	}
	s.mu.Lock()
	ms := make([]machine, 0, len(s.rec.Machines))
	for _, k := range slices.Sorted(maps.Keys(s.rec.Machines)) {
		ms = append(ms, *s.rec.Machines[k])
	}
	s.mu.Unlock()

	p := &pass{s: s}
	ids := map[string]bool{}
	for i := range ms {
		m := &ms[i]
		ids[m.ID] = true
		vm, ok := vms[m.microVM()]
		var err error
		switch {
		case m.Status.Phase == machineapi.PhaseDeleting:
			err = s.remove(ctx, m, ok)
		case !ok:
			err = p.create(ctx, m)
		default:
			err = s.converge(ctx, m, vm)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("the Machine %s/%s: %w", m.Caller, m.Name, err))
		}
	}
	for name := range vms {
		if id := microVMName.FindStringSubmatch(name); id != nil && !ids[id[1]] {
			if err := s.o.Host.DeleteMicroVM(ctx, name); err != nil && !notFound(err) {
				errs = append(errs, fmt.Errorf("delete the microVM %s no Machine names: %w", name, err))
			}
		}
	}
	errs = append(errs, s.takeSnapshots(ctx)...)
	if s.o.Routes {
		errs = append(errs, s.putRoutes(ctx))
	}
	return errors.Join(errs...)
}

// pass is what one pass learns of the host: its region, labels and free capacity, read once when a
// Machine is to be made, less what the pass made.
type pass struct {
	s    *Server
	host *hostapi.Host
}

// set applies fn to the record of m as it was read, when no write has changed its generation
// since, and logs an event when the status changed. A record deleted or rewritten meanwhile is left.
func (s *Server) set(m *machine, fn func(*machine)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.rec.Machines[key(m.Caller, m.Name)]
	if cur == nil || cur.ID != m.ID || cur.Status.Generation != m.Status.Generation || cur.Status.Phase == machineapi.PhaseDeleting && m.Status.Phase != machineapi.PhaseDeleting {
		return nil
	}
	before := *cur
	fn(cur)
	*m = *cur
	switch {
	case cur.Status.Phase != before.Status.Phase || cur.Status.Reason != before.Status.Reason || cur.Status.ObservedGeneration != before.Status.ObservedGeneration:
		s.emit(machineapi.EventStatus, cur)
	case cur.Placed == before.Placed && cur.Refused == before.Refused && cur.Address == before.Address:
		return nil
	}
	return s.save()
}

func setPhase(phase machineapi.Phase, reason string) func(*machine) {
	return func(r *machine) {
		r.Status.Phase, r.Status.Reason = phase, reason
		r.Status.ObservedGeneration = r.Status.Generation
	}
}

// remove deletes the Machine's microVM and its volumes, then its record.
func (s *Server) remove(ctx context.Context, m *machine, has bool) error {
	if has {
		if err := s.o.Host.DeleteMicroVM(ctx, m.microVM()); err != nil && !notFound(err) {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := key(m.Caller, m.Name)
	if cur := s.rec.Machines[k]; cur == nil || cur.ID != m.ID {
		return nil
	}
	delete(s.rec.Machines, k)
	s.emit(machineapi.EventDeleted, m)
	return s.save()
}

// create makes the Machine's microVM when the host meets its shape: started when it is desired
// running, and left created, never booted, when it is desired stopped.
func (p *pass) create(ctx context.Context, m *machine) error {
	s := p.s
	if m.Refused == m.Status.Generation {
		return nil
	}
	if reason, err := p.unmet(ctx, m); err != nil || reason != "" {
		if err != nil {
			return err
		}
		return s.set(m, func(r *machine) { r.Status.Phase, r.Status.Reason = machineapi.PhasePending, reason })
	}
	// A secret deleted after the create's check leaves the binding (#933), and the gateway takes no
	// workspace that binds a secret it was never given: the Machine waits for the secret, made once
	// the caller puts it again.
	if reason := s.unboundSecret(m); reason != "" {
		return s.set(m, func(r *machine) { r.Status.Phase, r.Status.Reason = machineapi.PhasePending, reason })
	}
	req, reason := s.request(m)
	switch reason {
	case "":
	case reasonSnapshotPending:
		return s.set(m, func(r *machine) { r.Status.Phase, r.Status.Reason = machineapi.PhasePending, reason })
	default:
		return s.set(m, setPhase(machineapi.PhaseFailed, reason))
	}
	vm, err := s.o.Host.CreateMicroVM(ctx, req)
	if refused(err) {
		var he *hostapi.Error
		errors.As(err, &he)
		return s.set(m, func(r *machine) {
			setPhase(machineapi.PhaseFailed, "the host refused the Machine: "+he.Message)(r)
			r.Refused = r.Status.Generation
		})
	}
	if err != nil {
		return fmt.Errorf("create %s: %w", req.Name, err)
	}
	p.host.Free.CPU -= min(p.host.Free.CPU, m.Spec.CPU)
	p.host.Free.Memory -= min(p.host.Free.Memory, m.Spec.MemoryBytes)
	if err := s.set(m, func(r *machine) { r.Placed = true }); err != nil {
		return err
	}
	return s.converge(ctx, m, vm)
}

// unmet is why the host cannot hold the Machine, its region, labels, GPU or free capacity, or "" when
// it can. The disks are the host's to refuse, which fails the Machine.
func (p *pass) unmet(ctx context.Context, m *machine) (string, error) {
	if p.host == nil {
		h, err := p.s.o.Host.Host(ctx)
		if err != nil {
			return "", fmt.Errorf("read the host: %w", err)
		}
		p.host = &h
	}
	h, shape := p.host, m.Spec.Shape
	switch {
	case shape.Region != "" && shape.Region != h.Region:
		return fmt.Sprintf("the host is in the region %q, not %q", h.Region, shape.Region), nil
	case shape.GPU != nil:
		return "the host has no GPU to attach", nil
	}
	for _, k := range slices.Sorted(maps.Keys(shape.Labels)) {
		v, ok := h.Labels[k]
		if !ok {
			v, ok = h.ReportedLabels[k]
		}
		if !ok || v != shape.Labels[k] {
			return fmt.Sprintf("the host has not the label %s=%s", k, shape.Labels[k]), nil
		}
	}
	if m.Spec.CPU > h.Free.CPU || m.Spec.MemoryBytes > h.Free.Memory {
		return fmt.Sprintf("the host has %d CPUs and %d bytes of memory free, not the %d and %d the Machine asks", h.Free.CPU, h.Free.Memory, m.Spec.CPU, m.Spec.MemoryBytes), nil
	}
	return "", nil
}

// request is the host API's body for the Machine's microVM, as orch's reconciler makes it: restarted
// after a reboot, its volumes as disks at their paths, from the snapshot's disk snapshots for a
// restore. A restore that cannot be made yet or at all answers why instead.
func (s *Server) request(m *machine) (hostapi.CreateRequest, string) {
	spec := m.Spec
	restart := true
	req := hostapi.CreateRequest{
		Name: m.microVM(), Image: spec.Image, CPU: spec.CPU, Memory: spec.MemoryBytes, RootDiskBytes: spec.RootDiskBytes,
		Env: spec.Env, Command: spec.Command, Args: spec.Args, User: spec.User, WorkingDir: spec.WorkingDir, RestartOnBoot: &restart,
		NoStart: spec.State == machineapi.StateStopped, Gateway: gateway(m), EgressLimits: egressLimits(spec.EgressLimits),
		Owner: &hostapi.Owner{Caller: m.Caller, Machine: m.Name},
	}
	if d := spec.HostDirectory; d != nil {
		req.HostDirectory = &hostapi.HostDirectory{Path: d.Path, MountPath: d.MountPath}
	}
	for _, rule := range spec.NetworkPolicy.Egress {
		out := hostapi.Rule{Prefix: rule.Prefix, Protocol: rule.Protocol}
		for _, pr := range rule.Ports {
			out.Ports = append(out.Ports, hostapi.PortRange{First: uint32(pr.First), Last: uint32(pr.Last)})
		}
		req.NetworkPolicy.Egress = append(req.NetworkPolicy.Egress, out)
	}
	// The services admit the gateway, the host's proxy, to their own ports and nothing else. Another
	// Machine of the host keeps its own address on the way, so it is not admitted (ADR 0082).
	if gw := s.o.Gateway; gw.IsValid() {
		for _, svc := range spec.Services {
			port := uint32(svc.Port)
			req.NetworkPolicy.Ingress = append(req.NetworkPolicy.Ingress, hostapi.Rule{
				Prefix: netip.PrefixFrom(gw, gw.BitLen()).String(), Protocol: "tcp", Ports: []hostapi.PortRange{{First: port, Last: port}},
			})
		}
	}
	for _, f := range spec.Files {
		req.Files = append(req.Files, hostapi.File{Path: f.Path, Mode: f.Mode, Content: f.Content})
	}
	var snap *snapshot
	if from := spec.FromSnapshot; from != nil {
		s.mu.Lock()
		if have := s.rec.Snapshots[key(m.Caller, from.Snapshot)]; have != nil {
			c := *have
			snap = &c
		}
		s.mu.Unlock()
		switch {
		case snap == nil || snap.Snapshot.Phase == machineapi.SnapshotFailed:
			return hostapi.CreateRequest{}, reasonSnapshotGone
		case snap.Snapshot.Phase == machineapi.SnapshotPending:
			return hostapi.CreateRequest{}, reasonSnapshotPending
		}
	}
	for _, v := range spec.Volumes {
		d := hostapi.DiskSpec{Name: v.Name, SizeBytes: v.SizeBytes, MountPath: v.MountPath}
		if snap != nil {
			i := slices.IndexFunc(snap.Snapshot.Spec.Volumes, func(w machineapi.Volume) bool { return w.Name == v.Name })
			if i < 0 {
				return hostapi.CreateRequest{}, fmt.Sprintf("the snapshot has no volume %s", v.Name)
			}
			d.FromSnapshot = diskSnapshot(snap.ID, i)
		}
		req.Disks = append(req.Disks, d)
	}
	return req, ""
}

// converge starts or stops the microVM to the desired state and records the phase it reached.
func (s *Server) converge(ctx context.Context, m *machine, vm hostapi.MicroVM) error {
	running := vm.State == vmRunning || vm.State == vmPaused
	var err error
	switch {
	case m.Spec.State == machineapi.StateStopped && running:
		if err := s.set(m, setPhase(machineapi.PhaseStopping, "")); err != nil {
			return err
		}
		vm, err = s.o.Host.StopMicroVM(ctx, m.microVM(), hostapi.StopRequest{GraceSeconds: min(m.StopGraceSeconds, hostapi.MaxGraceSeconds)})
	case m.Spec.State != machineapi.StateStopped && !running && vm.HostStop != nil && m.Status.ObservedGeneration == m.Status.Generation:
		// The host stopped the Machine on its own, which ran under this generation (ADR 0107): its
		// desired state becomes stopped, in a generation already observed, until its caller starts it.
		reason := "the host stopped the Machine: " + vm.HostStop.Detail
		return s.set(m, func(r *machine) {
			r.Spec.State = machineapi.StateStopped
			r.Status.Generation++
			setPhase(phaseOf(vm), reason)(r)
			r.Status.StopReason = vm.HostStop.Reason
		})
	case m.Spec.State != machineapi.StateStopped && !running:
		if err := s.set(m, setPhase(machineapi.PhaseStarting, "")); err != nil {
			return err
		}
		vm, err = s.o.Host.StartMicroVM(ctx, m.microVM())
	}
	if err != nil {
		return fmt.Errorf("%s: %w", m.microVM(), err)
	}
	phase := phaseOf(vm)
	if vm.State == vmCreated && m.Spec.State == machineapi.StateStopped {
		phase = machineapi.PhaseStopped
	}
	reason := ""
	switch {
	case phase == machineapi.PhaseFailed:
		reason = vm.Failure
	case phase == machineapi.PhaseStopped && m.Status.StopReason != "":
		// A Machine its host stopped keeps saying why until its caller starts it.
		reason = m.Status.Reason
	}
	address := privateAddress(vm)
	return s.set(m, func(r *machine) {
		setPhase(phase, reason)(r)
		r.Placed = true
		if address.IsValid() {
			r.Address = address
		}
	})
}

func phaseOf(vm hostapi.MicroVM) machineapi.Phase {
	switch vm.State {
	case vmRunning, vmPaused:
		return machineapi.PhaseRunning
	case vmCreated:
		return machineapi.PhaseStarting
	case vmFaulted:
		return machineapi.PhaseFailed
	}
	return machineapi.PhaseStopped
}

// privateAddress is the first IPv4 address the host reports of the microVM, the one mvmd gave it.
func privateAddress(vm hostapi.MicroVM) netip.Addr {
	for _, a := range vm.Addresses {
		addr, err := netip.ParseAddr(a)
		if err != nil {
			p, perr := netip.ParsePrefix(a)
			if perr != nil {
				continue
			}
			addr = p.Addr()
		}
		if addr.Is4() {
			return addr
		}
	}
	return netip.Addr{}
}

// takeSnapshots takes each pending snapshot whose Machine has its microVM, one disk snapshot per volume,
// and deletes the disk snapshots of snapshots no record names.
func (s *Server) takeSnapshots(ctx context.Context) []error {
	s.mu.Lock()
	type take struct {
		snap    snapshot
		microVM string
	}
	var pending []take
	ids := map[string]bool{}
	for _, k := range slices.Sorted(maps.Keys(s.rec.Snapshots)) {
		snap := s.rec.Snapshots[k]
		ids[snap.ID] = true
		if snap.Snapshot.Phase != machineapi.SnapshotPending {
			continue
		}
		if m := s.rec.Machines[key(snap.Caller, snap.Snapshot.Machine)]; m != nil && m.ID == snap.Snapshot.MachineID && m.Placed {
			pending = append(pending, take{*snap, m.microVM()})
		}
	}
	s.mu.Unlock()

	var errs []error
	for _, t := range pending {
		var err error
		for i, v := range t.snap.Snapshot.Spec.Volumes {
			if _, err = s.o.Host.SnapshotDisk(ctx, t.microVM, v.Name, hostapi.DiskSnapshotRequest{Name: diskSnapshot(t.snap.ID, i)}); err != nil {
				break
			}
		}
		phase, reason := machineapi.SnapshotReady, ""
		switch {
		case refused(err):
			var he *hostapi.Error
			errors.As(err, &he)
			phase, reason = machineapi.SnapshotFailed, "the host refused the snapshot: "+he.Message
		case err != nil:
			errs = append(errs, fmt.Errorf("the snapshot %s/%s: %w", t.snap.Caller, t.snap.Snapshot.Name, err))
			continue
		}
		s.mu.Lock()
		if cur := s.rec.Snapshots[key(t.snap.Caller, t.snap.Snapshot.Name)]; cur != nil && cur.ID == t.snap.ID {
			cur.Snapshot.Phase, cur.Snapshot.Reason = phase, reason
			errs = append(errs, s.save())
		}
		s.mu.Unlock()
	}
	disks, err := s.o.Host.DiskSnapshots(ctx)
	if err != nil {
		return append(errs, fmt.Errorf("list the disk snapshots: %w", err))
	}
	s.mu.Lock()
	for _, snap := range s.rec.Snapshots {
		ids[snap.ID] = true
	}
	s.mu.Unlock()
	for _, d := range disks {
		if id := diskSnapshotName.FindStringSubmatch(d.Name); id != nil && !ids[id[1]] {
			if err := s.o.Host.DeleteDiskSnapshot(ctx, d.Name); err != nil && !notFound(err) {
				errs = append(errs, fmt.Errorf("delete the disk snapshot %s: %w", d.Name, err))
			}
		}
	}
	return errs
}

// putRoutes puts the proxy's table: each placed Machine's services under their stable names and
// their aliases, as orch builds it. A service open to its caller only goes with the caller trust
// read from the signer, and is left out when that cannot be read (ADR 0082 item 4). The revision
// moves when the routes do.
func (s *Server) putRoutes(ctx context.Context) error {
	s.mu.Lock()
	routes := s.routes()
	s.mu.Unlock()
	var errs []error
	var trust *routeapi.CallerTrust
	if slices.ContainsFunc(routes, callerOnly) {
		var err error
		if trust, err = s.callerTrust(ctx); err != nil {
			errs = append(errs, fmt.Errorf("leave out the caller-only routes: %w", err))
			routes = slices.DeleteFunc(routes, callerOnly)
		}
	}
	s.mu.Lock()
	if !slices.Equal(routes, s.lastRoutes) || s.rec.RoutesRevision == 0 {
		s.rec.RoutesRevision++
		if err := s.save(); err != nil {
			s.mu.Unlock()
			return errors.Join(append(errs, err)...)
		}
		s.lastRoutes = routes
	}
	t := routeapi.Table{Revision: s.rec.RoutesRevision, SentAt: s.o.Now().UTC(), Routes: routes, Callers: trust}
	s.mu.Unlock()
	if _, err := s.o.Host.PutRoutes(ctx, t); err != nil {
		errs = append(errs, fmt.Errorf("put the routes: %w", err))
	}
	return errors.Join(errs...)
}

func callerOnly(r routeapi.Route) bool { return r.Caller != "" }

// routes is the routing table of the records, with s.mu held.
func (s *Server) routes() []routeapi.Route {
	byID := map[string]*machine{}
	out := []routeapi.Route{}
	for _, m := range s.rec.Machines {
		if !m.Address.IsValid() || m.Status.Phase == machineapi.PhaseDeleting {
			continue
		}
		byID[m.ID] = m
		for i, svc := range m.Spec.Services {
			service := svc.Name
			if i == 0 {
				service = ""
			}
			out = append(out, s.route(machineapi.StableName(m.ID, service, s.o.Zone), m, svc))
		}
	}
	for _, a := range s.rec.Aliases {
		m := byID[a.MachineID]
		if m == nil {
			continue
		}
		i := slices.IndexFunc(m.Spec.Services, func(v machineapi.Service) bool { return v.Name == a.Alias.Service })
		if i < 0 {
			continue
		}
		rt := s.route(a.Alias.Hostname, m, m.Spec.Services[i])
		rt.Certificate, rt.Key = a.Request.Certificate, a.Request.Key
		out = append(out, rt)
	}
	out = slices.DeleteFunc(out, func(r routeapi.Route) bool {
		_, err := r.Check()
		return err != nil
	})
	slices.SortFunc(out, func(a, b routeapi.Route) int { return cmp.Compare(a.Hostname, b.Hostname) })
	return out
}

// route is the route of hostname to m's service svc, its caller's alone where svc is callerOnly
// or the host makes every service so.
func (s *Server) route(hostname string, m *machine, svc machineapi.Service) routeapi.Route {
	p := routeapi.RouteHTTP
	if svc.Protocol == machineapi.ServiceTCP {
		p = routeapi.RouteTCP
	}
	rt := routeapi.Route{
		Hostname: hostname, Machine: m.ID, Address: m.Address, Port: int(svc.Port), Protocol: p,
		ProxyProtocol: svc.ProxyProtocol, Running: m.Status.Phase == machineapi.PhaseRunning,
	}
	if svc.CallerOnly || s.o.CallerOnly {
		rt.Caller = m.Caller
	}
	return rt
}

// refused is a host's answer that the same request will meet again: a 4xx other than a conflict,
// a missing name or a rate limit.
func refused(err error) bool {
	var he *hostapi.Error
	if !errors.As(err, &he) || he.Status < 400 || he.Status >= 500 {
		return false
	}
	switch he.Status {
	case http.StatusConflict, http.StatusNotFound, http.StatusTooManyRequests:
		return false
	}
	return true
}

func notFound(err error) bool {
	var he *hostapi.Error
	return errors.As(err, &he) && he.Status == http.StatusNotFound
}

// egressLimits are the spec's egress limits in the host API's form (ADR 0105); nil asks for none.
func egressLimits(l *machineapi.EgressLimits) *hostapi.EgressLimits {
	if l == nil {
		return nil
	}
	return &hostapi.EgressLimits{BandwidthMbps: l.BandwidthMbps, Connections: l.Connections}
}
