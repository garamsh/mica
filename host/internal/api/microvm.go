package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/garamsh/mvmd/host/internal/mvmd"
	"github.com/garamsh/mvmd/lib/hostapi"
)

// callTimeout bounds a create, which pulls an image and boots the Machine (mvmd's own bounds are
// shorter than this), and a delete.
const callTimeout = 5 * time.Minute

// defaultGrace is how long a stop gives the guest when the caller names no grace, and maxGrace the
// most it may name, which leaves the stop room within callTimeout.
const (
	defaultGrace = 10 * time.Second
	maxGrace     = hostapi.MaxGraceSeconds
)

// maxBody bounds a request body. An OS-form body carries the seed's user-data in base64, and the
// seed volume may be as large as mvmd takes (1 MiB), which is more than a quarter larger here.
const maxBody = 4 << 20

// view is the API's form of a Machine. The network is that of hostd's persisted membership, which a
// microVM attached to a network has whoever made it.
func (s *Server) view(m mvmd.Machine, sizes map[string]uint64) hostapi.MicroVM {
	v := hostapi.MicroVM{
		Name: m.ID, MachineID: m.ID, State: m.State, Failure: m.Failure, Addresses: m.Addresses,
		ImageDigest: m.ImageDigest, CPU: m.CPU, Memory: m.MemoryBytes, RootDiskBytes: m.RootDiskBytes,
		Disks: []hostapi.DiskSpec{}, NetworkPolicy: m.Policy, BootSet: m.BootSet, Cmdline: m.Cmdline,
		RestartOnBoot: m.RestartOnBoot, Fenced: m.Fenced, FenceLapsedAt: m.FenceLapsedAt, HostStop: s.hostStop(m),
	}
	if v.Addresses == nil {
		v.Addresses = []string{}
	}
	if x, ok := s.memberOf(m); ok {
		v.Network = x.Network
	}
	if d := m.HostDirectory; d != nil {
		v.HostDirectory = &hostapi.HostDirectory{Path: d.Path, MountPath: d.MountPath}
	}
	for _, d := range m.Disks {
		v.Disks = append(v.Disks, hostapi.DiskSpec{Name: diskName(m.ID, d.ID), SizeBytes: sizes[d.ID], ReadOnly: d.ReadOnly, MountPath: d.MountPath})
	}
	return v
}

func diskSizes(ctx context.Context, rt mvmd.Runtime) (map[string]uint64, error) {
	disks, err := rt.ListDisks(ctx)
	if err != nil {
		return nil, err
	}
	sizes := make(map[string]uint64, len(disks))
	for _, d := range disks {
		sizes[d.ID] = d.SizeBytes
	}
	return sizes, nil
}

// fail answers the error of a call to mvmd with the status that names its cause.
func (s *Server) fail(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	switch {
	case errors.Is(err, mvmd.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, mvmd.ErrConflict), errors.Is(err, mvmd.ErrPrecondition):
		status = http.StatusConflict
	case errors.Is(err, mvmd.ErrInvalid):
		status = http.StatusUnprocessableEntity
	case errors.Is(err, mvmd.ErrUnavailable):
		status = http.StatusServiceUnavailable
	case errors.Is(err, context.DeadlineExceeded):
		status = http.StatusGatewayTimeout
	}
	if status == http.StatusBadGateway {
		s.deps.Log.Error("mvmd failed a call", "err", err.Error())
	}
	writeJSON(w, status, hostapi.ErrorBody{Error: err.Error()})
}

func (s *Server) createMicroVM(w http.ResponseWriter, r *http.Request) {
	var req hostapi.CreateRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() {
		writeJSON(w, http.StatusBadRequest, hostapi.ErrorBody{Error: "the body is not one JSON object of the fields the API names"})
		return
	}
	p, fields, msg := validate(req)
	if bad := checkGateway(req.Gateway, req.Files, isOSForm(req), req.Network); len(bad) > 0 {
		fields, msg = append(fields, bad...), "the request is invalid"
	}
	if bad := checkLimits(req); len(bad) > 0 {
		fields, msg = append(fields, bad...), "the request is invalid"
	}
	if len(fields) == 0 {
		if bad := s.checkHostDirectory(r.Context(), req); len(bad) > 0 {
			fields, msg = append(fields, bad...), "the request is invalid"
		}
	}
	if len(fields) > 0 {
		writeJSON(w, http.StatusUnprocessableEntity, hostapi.ErrorBody{Error: msg, Fields: fields})
		return
	}
	if d := req.HostDirectory; d != nil {
		p.create.HostDirectory = &mvmd.HostDirectory{Path: d.Path, MountPath: d.MountPath}
	}
	if s.refuseForbidden(w, req.NetworkPolicy.Egress) {
		return
	}
	p.noStart = req.NoStart
	p.create.Annotations = createAnnotations(req)
	if p.create.BootSet != "" && !s.deps.MachineGateway.IsValid() {
		writeJSON(w, http.StatusNotImplemented, hostapi.ErrorBody{Error: "this host was started with no --machine-gateway, so it cannot write the network-config of an OS-form microVM"})
		return
	}
	if req.Network != "" && !s.checkNetwork(w, req.Network) {
		return
	}
	gate := gated(isOSForm(req), req.Network)
	if gate {
		if s.noEgress(w) {
			return
		}
		s.gateThrough(&p)
	}
	ctx, cancel := context.WithTimeout(r.Context(), callTimeout)
	defer cancel()
	rt := s.deps.Runtime

	existing, err := rt.InspectMachine(ctx, req.Name)
	switch {
	case err == nil:
		sizes, err := diskSizes(ctx, rt)
		if err != nil {
			s.fail(w, err)
			return
		}
		// The gateway's CA is compared by its variables and not by its files, whose bundle holds the
		// host's roots as they were at the create.
		if gate && hasAuthority(existing) {
			p.create.Env = withAuthorityEnv(p.create.Env)
			existing.Files = withoutAuthority(existing.Files)
		}
		if !matches(existing, sizes, p) {
			writeJSON(w, http.StatusConflict, hostapi.ErrorBody{Error: "a microVM named " + req.Name + " exists with another body"})
			return
		}
		// The gateway is fixed at the create, so a repeat with another one would widen a live
		// Machine's reach.
		if gate {
			if held, ok := s.deps.Egress.Workspace(req.Name); !sameGateway(held, ok, req.Gateway) {
				writeJSON(w, http.StatusConflict, hostapi.ErrorBody{Error: "a microVM named " + req.Name + " exists with another gateway"})
				return
			}
		}
		// The first attempt may have ended after the create and before the start. A fenced microVM
		// is started by its caller, once it has renewed the fence, and so is one asked not started.
		if !existing.Fenced && !p.noStart && (existing.State == mvmd.StateCreated || existing.State == mvmd.StateStopped) {
			if existing, err = rt.StartMachine(ctx, req.Name); err != nil {
				s.fail(w, err)
				return
			}
			s.clearStop(req.Name)
		}
		// A repeat attaches again, which a host that restarted since needs.
		if err := s.attach(ctx, req.Network, existing); err != nil {
			s.networkFail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, s.view(existing, sizes))
		return
	case !errors.Is(err, mvmd.ErrNotFound):
		s.fail(w, err)
		return
	}

	// A stop kept for an earlier microVM of the name is not this one's.
	s.clearStop(req.Name)
	// Every create on no network takes its address under the gateway's lock (ADR 0098).
	create := rt.CreateMachine
	put := false
	if s.deps.Egress != nil && req.Network == "" {
		create = s.createLocked(req.Gateway, gate, &put)
	}
	m, sizes, err := s.provision(ctx, p, create)
	if err != nil && put {
		// A Machine made whose start failed keeps its workspace, so that a repeat starts it; one
		// not made, or removed again, leaves none.
		s.removeWorkspace(req.Name)
	}
	var gerr gatewayError
	switch {
	case errors.As(err, &gerr):
		s.gatewayFail(w, gerr.err)
		return
	case err != nil && req.HostDirectory != nil && errors.Is(err, mvmd.ErrPrecondition):
		// mvmd says the node allows no directory, which Info said it did a moment ago or the Driver
		// cannot give one: the request's field is what it cannot do, 422 as for any other host that
		// gives none (ADR 0110 item 7), and not the 409 of a state that may change.
		writeJSON(w, http.StatusUnprocessableEntity, hostapi.ErrorBody{Error: err.Error(), Fields: []string{"hostDirectory"}})
		return
	case err != nil:
		s.fail(w, err)
		return
	}
	undo := func() {
		// An imported disk is not this request's to remove: the import made it.
		var ids []string
		for _, d := range p.disks {
			if !d.Imported {
				ids = append(ids, diskID(p.create.ID, d.Name))
			}
		}
		// The microVM runs unless it is fenced or asked not started, and mvmd deletes only a Machine
		// that does not.
		s.dropMade(m.ID, ids, m.State == mvmd.StateRunning || !p.create.Fenced && !p.noStart)
		if put {
			s.removeWorkspace(req.Name)
		}
	}
	if err := s.attach(ctx, req.Network, m); err != nil {
		undo()
		s.networkFail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, s.view(m, sizes))
}

// provision makes what the plan describes and starts the Machine, unless it is fenced or the plan
// asks it not started. The image form pulls the image,
// makes the disks, then the Machine. The OS form makes the data disk, then the Machine, then the
// seed, whose network-config needs the address mvmd gave the Machine, and attaches the seed
// read-only before the start. A failure before the start removes what this request made, and no
// more: a disk or Machine whose creation was refused belongs to another request.
func (s *Server) provision(ctx context.Context, p plan, create func(context.Context, mvmd.Create) (mvmd.Machine, error)) (mvmd.Machine, map[string]uint64, error) {
	rt := s.deps.Runtime
	osForm := p.create.BootSet != ""
	if p.repository != "" {
		if err := rt.Pull(ctx, p.repository, p.create.ImageDigest); err != nil {
			return mvmd.Machine{}, nil, err
		}
	}
	sizes := map[string]uint64{}
	var made []string
	if err := s.takeImported(ctx, p, sizes); err != nil {
		return mvmd.Machine{}, nil, err
	}
	for _, d := range p.disks {
		id := diskID(p.create.ID, d.Name)
		if d.Imported {
			continue
		}
		// The OS form's data disk has no file system: the Node's init formats a blank one as its
		// data disk, and refuses the boot of one mvmd has made ext4 with no label and no verity.
		makeDisk := rt.CreateDisk
		switch {
		case osForm:
			makeDisk = func(ctx context.Context, id string, size uint64) error { return rt.CreateRawDisk(ctx, id, size, nil) }
		case d.FromSnapshot != "":
			makeDisk = func(ctx context.Context, id string, size uint64) error {
				return rt.CreateDiskFrom(ctx, id, size, d.FromSnapshot)
			}
		}
		if err := makeDisk(ctx, id, d.SizeBytes); err != nil {
			s.dropMade("", made, false)
			return mvmd.Machine{}, nil, err
		}
		made = append(made, id)
		sizes[id] = d.SizeBytes
	}
	m, err := create(ctx, p.create)
	if err != nil {
		// A create that made the Machine and then failed, as at the gateway, leaves it to remove.
		s.dropMade(m.ID, made, false)
		return mvmd.Machine{}, nil, err
	}
	// An mvmd that predates the requested address (mvmd#817) ignores the field and gives another one.
	// The Node's certificates name the requested address, so a Machine that does not hold it is
	// removed and the request fails, and nothing runs at an address the certificates do not name.
	if want := p.create.RequestedIPv4; want != "" && !slices.Contains(m.Addresses, want) {
		s.dropMade(m.ID, made, false)
		return mvmd.Machine{}, nil, fmt.Errorf("%w: mvmd gave the Machine %v and not the requested %s; %w", mvmd.ErrConflict, m.Addresses, want, errAddressIgnored)
	}
	if osForm {
		seedID, seedSize, err := s.makeSeed(ctx, p, m, &made)
		if err != nil {
			s.dropMade(m.ID, made, false)
			return mvmd.Machine{}, nil, err
		}
		sizes[seedID] = seedSize
	}
	if p.create.Fenced || p.noStart {
		return m, sizes, nil
	}
	started, err := rt.StartMachine(ctx, m.ID)
	if errors.Is(err, mvmd.ErrPrecondition) {
		// A concurrent identical request started it.
		started, err = rt.InspectMachine(ctx, m.ID)
	}
	if err != nil {
		return mvmd.Machine{}, nil, err
	}
	return started, sizes, nil
}

// makeSeed creates the seed disk of an OS-form Machine from the address mvmd gave it, and attaches
// it read-only. made gains the disk once its creation succeeded.
func (s *Server) makeSeed(ctx context.Context, p plan, m mvmd.Machine, made *[]string) (string, uint64, error) {
	rt := s.deps.Runtime
	if len(m.Addresses) == 0 {
		return "", 0, errors.New("mvmd gave the Machine no address")
	}
	addr, err := netip.ParseAddr(m.Addresses[0])
	if err != nil {
		return "", 0, err
	}
	info, err := rt.Info(ctx)
	if err != nil {
		return "", 0, err
	}
	var prefix netip.Prefix
	for _, c := range info.MachinePrefixes {
		if pf, err := netip.ParsePrefix(c); err == nil && pf.Contains(addr) {
			prefix = netip.PrefixFrom(addr, pf.Bits())
		}
	}
	if !prefix.IsValid() {
		return "", 0, errors.New("the Machine's address is in none of the prefixes mvmd reports")
	}
	vol, err := seedVolume(m.ID, p.userData, prefix, s.deps.MachineGateway)
	if err != nil {
		return "", 0, err
	}
	id := diskID(m.ID, seedDiskName)
	if err := rt.CreateRawDisk(ctx, id, 0, vol); err != nil {
		return "", 0, err
	}
	*made = append(*made, id)
	if _, err := rt.AttachDisk(ctx, m.ID, mvmd.Attachment{ID: id, ReadOnly: true}); err != nil {
		return "", 0, err
	}
	return id, uint64(len(vol)), nil
}

// cleanupTimeout bounds what a request undoes after it failed.
const cleanupTimeout = 30 * time.Second

// cleanupContext returns the context an undo runs in. It carries the parent's values and not its
// cancellation, because the request may have failed by being
// cancelled, and an undo run in its context would fail at once and leave what it made.
func cleanupContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), cleanupTimeout)
}

// takeImported checks that the host holds each disk the plan names imported, at its size and with
// no holder, and records its size. It makes nothing, so a failure leaves nothing to remove.
func (s *Server) takeImported(ctx context.Context, p plan, sizes map[string]uint64) error {
	if !slices.ContainsFunc(p.disks, func(d hostapi.DiskSpec) bool { return d.Imported }) {
		return nil
	}
	disks, err := s.deps.Runtime.ListDisks(ctx)
	if err != nil {
		return err
	}
	for _, d := range p.disks {
		if !d.Imported {
			continue
		}
		id := diskID(p.create.ID, d.Name)
		i := slices.IndexFunc(disks, func(h mvmd.Disk) bool { return h.ID == id })
		switch {
		case i < 0:
			return fmt.Errorf("%w: the host holds no imported disk %s", mvmd.ErrConflict, id)
		case disks[i].SizeBytes != d.SizeBytes:
			return fmt.Errorf("%w: the imported disk %s is %d bytes, not %d", mvmd.ErrConflict, id, disks[i].SizeBytes, d.SizeBytes)
		case disks[i].Holder != "":
			return fmt.Errorf("%w: the imported disk %s is attached to %s", mvmd.ErrConflict, id, disks[i].Holder)
		}
		sizes[id] = d.SizeBytes
	}
	return nil
}

// dropMade deletes what a request made that did not end in a started Machine: the Machine, when
// this request made it, and then the disks by ID. With stop set it stops the Machine first, since
// mvmd deletes only one that does not run. It uses a context of its own, since the request's may
// be what ended.
func (s *Server) dropMade(machine string, disks []string, stop bool) {
	ctx, cancel := cleanupContext(context.Background())
	defer cancel()
	if machine != "" && stop {
		_ = s.deps.Runtime.StopMachine(ctx, machine, defaultGrace)
	}
	if machine != "" {
		if err := s.deps.Runtime.DeleteMachine(ctx, machine); err != nil {
			s.deps.Log.Error("cannot remove a microVM that was not started", "machine", machine, "err", err.Error())
		}
	}
	for _, id := range disks {
		if err := s.deps.Runtime.DeleteDisk(ctx, id); err != nil && !errors.Is(err, mvmd.ErrNotFound) {
			s.deps.Log.Error("cannot remove a disk of a microVM that was not created", "disk", id, "err", err.Error())
		}
	}
}

// matches reports whether the Machine mvmd holds is the one the plan would create: the same
// image or boot set, resources, root disk, network policy, routed prefixes, restart on boot, fence,
// working directory, environment names, files and disks, each disk of the same size and mount path.
// What mvmd does not report is not compared: the command, args, user, environment values, files'
// contents, the snapshot a disk was made from, and an OS-form Machine's seed contents, which hold
// the address mvmd chose.
func matches(m mvmd.Machine, sizes map[string]uint64, p plan) bool {
	c := p.create
	if m.ImageDigest != c.ImageDigest || m.CPU != c.CPU || m.MemoryBytes != c.MemoryBytes || m.RootDiskBytes != c.RootDiskBytes ||
		m.RestartOnBoot != c.RestartOnBoot || m.Fenced != c.Fenced || m.WorkingDir != c.WorkingDir || !sameAnnotations(m.Annotations, c.Annotations) {
		return false
	}
	if !slices.Equal(slices.Sorted(slices.Values(m.EnvNames)), slices.Sorted(maps.Keys(c.Env))) || !sameFiles(m.Files, c.Files) {
		return false
	}
	if (m.HostDirectory == nil) != (c.HostDirectory == nil) ||
		(c.HostDirectory != nil && m.HostDirectory.MountPath != c.HostDirectory.MountPath) {
		return false
	}
	if !samePolicy(m.Policy, c.Policy) || m.BootSet != c.BootSet || m.Cmdline != c.Cmdline ||
		!slices.Equal(m.RoutedPrefixes, c.RoutedPrefixes) || (c.RequestedIPv4 != "" && !slices.Contains(m.Addresses, c.RequestedIPv4)) {
		return false
	}
	wantDisks := slices.Clone(c.Disks)
	if c.BootSet != "" {
		wantDisks = append(wantDisks, mvmd.Attachment{ID: diskID(c.ID, seedDiskName), ReadOnly: true})
	}
	byID := func(a, b mvmd.Attachment) int { return strings.Compare(a.ID, b.ID) }
	have, want := slices.SortedFunc(slices.Values(m.Disks), byID), slices.SortedFunc(slices.Values(wantDisks), byID)
	if !slices.Equal(have, want) {
		return false
	}
	for _, d := range p.disks {
		if sizes[diskID(c.ID, d.Name)] != d.SizeBytes {
			return false
		}
	}
	return true
}

// sameFiles reports whether mvmd's report of a Machine's files is of the files given: the same
// paths, modes and sizes, in any order.
func sameFiles(have []mvmd.FileInfo, want []hostapi.File) bool {
	if len(have) != len(want) {
		return false
	}
	byPath := make(map[string]mvmd.FileInfo, len(have))
	for _, f := range have {
		byPath[f.Path] = f
	}
	for _, f := range want {
		h, ok := byPath[f.Path]
		if !ok || h.Mode != f.Mode || h.SizeBytes != uint64(len(f.Content)) {
			return false
		}
	}
	return true
}

// samePolicy compares two policies, an absent list being an empty one.
func samePolicy(a, b mvmd.Policy) bool {
	norm := func(r []mvmd.Rule) []mvmd.Rule {
		out := make([]mvmd.Rule, 0, len(r))
		for _, x := range r {
			if len(x.Ports) == 0 {
				x.Ports = nil
			}
			out = append(out, x)
		}
		return out
	}
	return reflect.DeepEqual(norm(a.Egress), norm(b.Egress)) && reflect.DeepEqual(norm(a.Ingress), norm(b.Ingress))
}

func (s *Server) getMicroVM(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	m, err := s.deps.Runtime.InspectMachine(ctx, r.PathValue("name"))
	if err != nil {
		s.fail(w, err)
		return
	}
	sizes, err := diskSizes(ctx, s.deps.Runtime)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.view(m, sizes))
}

func (s *Server) listMicroVMs(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	machines, err := s.deps.Runtime.ListMachines(ctx)
	if err != nil {
		s.fail(w, err)
		return
	}
	sizes, err := diskSizes(ctx, s.deps.Runtime)
	if err != nil {
		s.fail(w, err)
		return
	}
	out := make([]hostapi.MicroVM, 0, len(machines))
	for _, m := range machines {
		out = append(out, s.view(m, sizes))
	}
	slices.SortFunc(out, func(a, b hostapi.MicroVM) int { return strings.Compare(a.Name, b.Name) })
	writeJSON(w, http.StatusOK, map[string]any{"microvms": out})
}

// stopMicroVM stops the Machine if it runs, giving its guest the grace the optional body names. A
// Machine that is not running is answered as it is, so a repeat is 200; mvmd restarts none that was
// stopped, after a host's boot or otherwise.
func (s *Server) stopMicroVM(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var req hostapi.StopRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) || dec.More() {
		writeJSON(w, http.StatusBadRequest, hostapi.ErrorBody{Error: "the body is not one JSON object of the fields the API names"})
		return
	}
	if req.GraceSeconds > maxGrace {
		writeJSON(w, http.StatusUnprocessableEntity, hostapi.ErrorBody{Error: fmt.Sprintf("graceSeconds is at most %d", maxGrace), Fields: []string{"graceSeconds"}})
		return
	}
	grace := defaultGrace
	if req.GraceSeconds > 0 {
		grace = time.Duration(req.GraceSeconds) * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), callTimeout)
	defer cancel()
	rt := s.deps.Runtime
	m, err := rt.InspectMachine(ctx, name)
	if err != nil {
		s.fail(w, err)
		return
	}
	if m.State == mvmd.StateRunning || m.State == mvmd.StatePaused {
		if err := rt.StopMachine(ctx, name, grace); err != nil && !errors.Is(err, mvmd.ErrPrecondition) {
			s.fail(w, err)
			return
		}
		if m, err = rt.InspectMachine(ctx, name); err != nil {
			s.fail(w, err)
			return
		}
	}
	s.answerMicroVM(ctx, w, m)
}

// startMicroVM starts the Machine unless it runs, which is answered as it is, so a repeat is 200.
// A Machine mvmd refuses to start in its state is 409 with mvmd's reason.
func (s *Server) startMicroVM(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	ctx, cancel := context.WithTimeout(r.Context(), callTimeout)
	defer cancel()
	rt := s.deps.Runtime
	m, err := rt.InspectMachine(ctx, name)
	if err != nil {
		s.fail(w, err)
		return
	}
	if m.State != mvmd.StateRunning {
		if m, err = rt.StartMachine(ctx, name); errors.Is(err, mvmd.ErrPrecondition) {
			// A concurrent start may have won.
			var now mvmd.Machine
			if now, err = rt.InspectMachine(ctx, name); err == nil && now.State != mvmd.StateRunning {
				err = mvmd.ErrPrecondition
			}
			m = now
		}
		if err != nil {
			s.fail(w, err)
			return
		}
		s.clearStop(name)
	}
	// A microVM made without a start may have had no address before it: a Machine's is admitted now.
	if _, member := s.memberOf(m); !member {
		if err := s.admit(ctx, m); err != nil {
			s.fail(w, err)
			return
		}
	}
	s.answerMicroVM(ctx, w, m)
}

// answerMicroVM writes 200 with the microVM as it is.
func (s *Server) answerMicroVM(ctx context.Context, w http.ResponseWriter, m mvmd.Machine) {
	sizes, err := diskSizes(ctx, s.deps.Runtime)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.view(m, sizes))
}

// deleteMicroVM stops the Machine if it runs, deletes it, and deletes the disks that were made
// with it. An absent name is 404, whether it never existed or this is the retry of a delete that
// succeeded; a retry also removes the disks a delete that stopped half way left.
func (s *Server) deleteMicroVM(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	ctx, cancel := context.WithTimeout(r.Context(), callTimeout)
	defer cancel()
	rt := s.deps.Runtime
	m, err := rt.InspectMachine(ctx, name)
	if errors.Is(err, mvmd.ErrNotFound) {
		s.removeOrphans(ctx, name)
		// A retry takes off the workspace a delete the gateway failed left.
		if !s.dropWorkspace(ctx, w, name) {
			return
		}
		s.fail(w, err)
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	if m.State == mvmd.StateRunning || m.State == mvmd.StatePaused {
		if err := rt.StopMachine(ctx, name, defaultGrace); err != nil && !errors.Is(err, mvmd.ErrPrecondition) {
			s.fail(w, err)
			return
		}
	}
	if err := rt.DeleteMachine(ctx, name); err != nil {
		s.fail(w, err)
		return
	}
	s.clearStop(name)
	s.detach(ctx, m)
	if !s.dropWorkspace(ctx, w, name) {
		return
	}
	kept, err := s.snapshotDisks(ctx, "")
	if err != nil {
		s.fail(w, err)
		return
	}
	for _, d := range m.Disks {
		if kept[d.ID] {
			continue
		}
		if err := rt.DeleteDisk(ctx, d.ID); err != nil && !errors.Is(err, mvmd.ErrNotFound) {
			s.fail(w, err)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// removeOrphans deletes the unattached disks that carry the name's prefix and that no snapshot
// needs.
func (s *Server) removeOrphans(ctx context.Context, name string) {
	disks, err := s.deps.Runtime.ListDisks(ctx)
	if err != nil {
		return
	}
	kept, err := s.snapshotDisks(ctx, "")
	if err != nil {
		return
	}
	for _, d := range disks {
		if strings.HasPrefix(d.ID, name+".") && d.Holder == "" && !kept[d.ID] {
			if err := s.deps.Runtime.DeleteDisk(ctx, d.ID); err != nil {
				s.deps.Log.Error("cannot remove a disk left by a delete", "disk", d.ID, "err", err.Error())
			}
		}
	}
}
