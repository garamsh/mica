package machines

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/garamsh/mvmd/lib/hostapi"
	"github.com/garamsh/mvmd/lib/machineapi"
)

func (s *Server) address(id string) machineapi.Address {
	return machineapi.Address{Name: machineapi.StableName(id, "", s.o.Zone)}
}

func (s *Server) create(caller, name string, spec machineapi.Spec) (machineapi.Machine, bool, error) {
	if err := machineapi.CheckName(name); err != nil {
		return machineapi.Machine{}, false, refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "name: %v", err)
	}
	if err := spec.Check(); err != nil {
		return machineapi.Machine{}, false, refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "%v", err)
	}
	if err := spec.CheckForbidden(s.o.Forbidden); err != nil {
		return machineapi.Machine{}, false, refuse(http.StatusUnprocessableEntity, machineapi.CodeEgressForbidden, "%v", err)
	}
	if spec.HostDirectory != nil {
		// The reconciler makes the microVM later, so the refusal of a host that gives no directory is
		// made here, where the caller reads it (ADR 0110 item 7).
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		h, err := s.o.Host.Host(ctx)
		if err != nil {
			return machineapi.Machine{}, false, refuse(http.StatusServiceUnavailable, machineapi.CodeUnavailable, "the host's mvmd could not be asked whether it allows a host directory")
		}
		if !h.Mvmd.HostDirectory {
			return machineapi.Machine{}, false, refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "spec.hostDirectory: this host's mvmd allows no host directory")
		}
	}
	if spec.State == "" {
		spec.State = machineapi.StateRunning
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.rec.Machines[key(caller, name)]; m != nil {
		switch {
		case m.Status.Phase == machineapi.PhaseDeleting:
			return machineapi.Machine{}, false, refuse(http.StatusConflict, machineapi.CodeDeleting, "the Machine %s is being deleted, and its name is held until its volumes are gone", name)
		case !machineapi.SameSpec(m.Spec, spec):
			return machineapi.Machine{}, false, refuse(http.StatusConflict, machineapi.CodeConflict, "the Machine %s exists with another spec", name)
		}
		return m.read(), false, nil
	}
	if src := spec.FromSnapshot; src != nil {
		snap := s.rec.Snapshots[key(caller, src.Snapshot)]
		if snap == nil {
			return machineapi.Machine{}, false, refuse(http.StatusUnprocessableEntity, machineapi.CodeSnapshotNotFound, "no snapshot %s", src.Snapshot)
		}
		if err := machineapi.MatchVolumes(snap.Snapshot.Spec.Volumes, spec.Volumes); err != nil {
			return machineapi.Machine{}, false, refuse(http.StatusUnprocessableEntity, machineapi.CodeSnapshotMismatch, "%v", err)
		}
	}
	for i, b := range spec.SecretBindings {
		if s.rec.Secrets[key(caller, b.Secret)] == nil {
			return machineapi.Machine{}, false, refuse(http.StatusUnprocessableEntity, machineapi.CodeSecretNotFound, "spec.secretBindings[%d].secret: no secret %s", i, b.Secret)
		}
	}
	id := newID()
	m := &machine{Caller: caller, Name: name, ID: id, Spec: spec, Status: machineapi.Status{
		Phase: machineapi.PhasePending, Address: s.address(id), Generation: 1, Capabilities: capabilities(spec),
	}}
	s.rec.Machines[key(caller, name)] = m
	s.emit(machineapi.EventStatus, m)
	if err := s.save(); err != nil {
		return machineapi.Machine{}, false, err
	}
	return m.read(), true, nil
}

// owned returns the caller's Machine name; another caller's is not found. It is called with s.mu held.
func (s *Server) owned(caller, name string) (*machine, error) {
	m := s.rec.Machines[key(caller, name)]
	if m == nil {
		return nil, refuse(http.StatusNotFound, machineapi.CodeNotFound, "no Machine %s", name)
	}
	return m, nil
}

func (s *Server) machine(caller, name string) (machineapi.Machine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.owned(caller, name)
	if err != nil {
		return machineapi.Machine{}, err
	}
	return m.read(), nil
}

func (s *Server) machines(caller string) machineapi.MachineList {
	s.mu.Lock()
	defer s.mu.Unlock()
	var seq uint64
	if l := s.rec.Logs[caller]; l != nil {
		seq = l.Seq
	}
	out := machineapi.MachineList{Machines: []machineapi.Machine{}, Cursor: strconv.FormatUint(seq, 10)}
	for _, k := range slices.Sorted(maps.Keys(s.rec.Machines)) {
		if m := s.rec.Machines[k]; m.Caller == caller {
			out.Machines = append(out.Machines, m.read())
		}
	}
	return out
}

// setState sets the desired state; a repeat changes nothing.
func (s *Server) setState(caller, name string, want machineapi.State, grace uint32) (machineapi.Machine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.owned(caller, name)
	if err != nil {
		return machineapi.Machine{}, err
	}
	if m.Status.Phase == machineapi.PhaseDeleting {
		return machineapi.Machine{}, refuse(http.StatusConflict, machineapi.CodeDeleting, "the Machine %s is being deleted", name)
	}
	if m.Spec.State == want {
		return m.read(), nil
	}
	m.Spec.State = want
	m.StopGraceSeconds = grace
	m.Status.Generation++
	m.Status.Phase, m.Status.Reason, m.Status.StopReason = machineapi.PhaseStarting, "", ""
	if want == machineapi.StateStopped {
		m.Status.Phase = machineapi.PhaseStopping
	}
	s.emit(machineapi.EventStatus, m)
	if err := s.save(); err != nil {
		return machineapi.Machine{}, err
	}
	return m.read(), nil
}

func (s *Server) deleteMachine(caller, name string) (machineapi.Machine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.owned(caller, name)
	if err != nil {
		return machineapi.Machine{}, err
	}
	if m.Status.Phase == machineapi.PhaseDeleting {
		return m.read(), nil
	}
	for h, a := range s.rec.Aliases {
		if a.Caller == caller && a.Request.Machine == name {
			delete(s.rec.Aliases, h)
		}
	}
	m.Status.Phase, m.Status.Reason = machineapi.PhaseDeleting, ""
	s.emit(machineapi.EventStatus, m)
	if err := s.save(); err != nil {
		return machineapi.Machine{}, err
	}
	return m.read(), nil
}

// running returns the microVM and spec of the caller's Machine name when it runs, for an exec or a
// file call.
func (s *Server) running(caller, name string) (string, machineapi.Spec, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.owned(caller, name)
	if err != nil {
		return "", machineapi.Spec{}, err
	}
	if m.Status.Phase != machineapi.PhaseRunning {
		return "", machineapi.Spec{}, refuse(http.StatusConflict, machineapi.CodeNotRunning, "the Machine %s is %s, not running", name, m.Status.Phase)
	}
	return m.microVM(), m.Spec, nil
}

// An exec runs as the entrypoint does: the Machine's env, user and working directory are sent with
// each, as orch sends them.
func (s *Server) exec(ctx context.Context, caller, name string, r machineapi.ExecRequest) (machineapi.ExecResult, error) {
	if err := r.Check(); err != nil {
		return machineapi.ExecResult{}, refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "%v", err)
	}
	vm, spec, err := s.running(caller, name)
	if err != nil {
		return machineapi.ExecResult{}, err
	}
	out, err := s.o.Host.Exec(ctx, vm, hostapi.ExecRequest{Command: r.Command, TimeoutSeconds: r.TimeoutSeconds, Env: spec.Env, User: spec.User, WorkingDir: spec.WorkingDir})
	if err != nil {
		return machineapi.ExecResult{}, guestError(name, err)
	}
	return machineapi.ExecResult{ExitCode: out.ExitCode, Signal: out.Signal, TimedOut: out.TimedOut, Stdout: out.Stdout, Stderr: out.Stderr}, nil
}

// sessionEnv is what a session's start carries as an exec's does: the Machine's env, user and
// working directory.
func (s *Server) startExec(ctx context.Context, caller, name, id string, r machineapi.ExecSessionRequest) (machineapi.ExecSession, error) {
	if err := r.Check(); err != nil {
		return machineapi.ExecSession{}, refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "%v", err)
	}
	if err := machineapi.CheckName(id); err != nil {
		return machineapi.ExecSession{}, refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "id: %v", err)
	}
	vm, spec, err := s.running(caller, name)
	if err != nil {
		return machineapi.ExecSession{}, err
	}
	out, err := s.o.Host.StartExecSession(ctx, vm, id, hostapi.ExecSessionRequest{Command: r.Command, TimeoutSeconds: r.TimeoutSeconds, Stdin: r.Stdin, Env: spec.Env, User: spec.User, WorkingDir: spec.WorkingDir})
	if err != nil {
		return machineapi.ExecSession{}, sessionError(name, err)
	}
	return sessionOf(out), nil
}

func (s *Server) execOutput(ctx context.Context, caller, name, id string, after uint64) (io.ReadCloser, error) {
	vm, _, err := s.session(caller, name, id)
	if err != nil {
		return nil, err
	}
	body, err := s.o.Host.ExecSessionOutput(ctx, vm, id, after)
	if err != nil {
		return nil, sessionError(name, err)
	}
	return body, nil
}

func (s *Server) execInput(ctx context.Context, caller, name, id string, r machineapi.ExecInputRequest) (machineapi.ExecInputResult, error) {
	if err := r.Check(); err != nil {
		return machineapi.ExecInputResult{}, refuse(http.StatusRequestEntityTooLarge, machineapi.CodeInvalid, "%v", err)
	}
	vm, _, err := s.session(caller, name, id)
	if err != nil {
		return machineapi.ExecInputResult{}, err
	}
	out, err := s.o.Host.WriteExecSessionInput(ctx, vm, id, hostapi.ExecInputRequest{Offset: r.Offset, Data: r.Data, Close: r.Close})
	if err != nil {
		return machineapi.ExecInputResult{}, sessionError(name, err)
	}
	return machineapi.ExecInputResult{Accepted: out.Accepted, Closed: out.Closed}, nil
}

func (s *Server) execSignal(ctx context.Context, caller, name, id string, r machineapi.ExecSignalRequest) error {
	if err := r.Check(); err != nil {
		return refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "%v", err)
	}
	vm, _, err := s.session(caller, name, id)
	if err != nil {
		return err
	}
	return sessionError(name, s.o.Host.SignalExecSession(ctx, vm, id, r.Signal))
}

// session returns the microVM of the caller's Machine name for a call on one of its sessions.
func (s *Server) session(caller, name, id string) (string, machineapi.Spec, error) {
	if err := machineapi.CheckName(id); err != nil {
		return "", machineapi.Spec{}, refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "id: %v", err)
	}
	return s.running(caller, name)
}

func sessionOf(s hostapi.ExecSession) machineapi.ExecSession {
	return machineapi.ExecSession{ID: s.ID, State: machineapi.ExecState(s.State), ExitCode: s.ExitCode, Signal: s.Signal, TimedOut: s.TimedOut, Reason: s.Reason, EndOffset: s.EndOffset}
}

// sessionError is guestError with the codes of a session: a session or an output offset that is not
// there, a session whose command has ended, and the limit.
func sessionError(name string, err error) error {
	var he *hostapi.Error
	if err == nil || !errors.As(err, &he) {
		return guestError(name, err)
	}
	switch {
	case he.Status == http.StatusTooManyRequests && he.Code == hostapi.CodeExecLimit:
		return refuse(http.StatusTooManyRequests, machineapi.CodeExecLimit, "%s", he.Message)
	case he.Code == hostapi.CodeExecAbsent:
		return refuse(http.StatusNotFound, machineapi.CodeNotFound, "%s", he.Message)
	case he.Code == hostapi.CodeExecEnded:
		return refuse(http.StatusConflict, machineapi.CodeExecEnded, "%s", he.Message)
	case he.Code == hostapi.CodeOutputGone:
		return &refusal{status: http.StatusGone, code: machineapi.CodeOutputGone, msg: he.Message, earliest: he.Earliest}
	case he.Status == http.StatusConflict && he.Code != hostapi.CodeNotRunning:
		return refuse(http.StatusConflict, machineapi.CodeConflict, "%s", he.Message)
	}
	return guestError(name, err)
}

func (s *Server) readFile(ctx context.Context, caller, name, p string) ([]byte, error) {
	if err := machineapi.CheckPath(p); err != nil {
		return nil, refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "path: %v", err)
	}
	vm, _, err := s.running(caller, name)
	if err != nil {
		return nil, err
	}
	b, err := s.o.Host.ReadFile(ctx, vm, p)
	return b, guestError(name, err)
}

func (s *Server) writeFile(ctx context.Context, caller, name, p string, b []byte) error {
	if err := machineapi.CheckPath(p); err != nil {
		return refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "path: %v", err)
	}
	vm, _, err := s.running(caller, name)
	if err != nil {
		return err
	}
	return guestError(name, s.o.Host.WriteFile(ctx, vm, p, b))
}

// guestError is the host's answer to a guest call as the Machine API answers it, as orch's host
// client reads a host's: a microVM the host has not is one that does not run.
func guestError(name string, err error) error {
	if err == nil {
		return nil
	}
	var he *hostapi.Error
	if !errors.As(err, &he) {
		return refuse(http.StatusServiceUnavailable, machineapi.CodeUnavailable, "the host does not answer: %v", err)
	}
	switch {
	case he.Status == http.StatusNotFound && he.Code == hostapi.CodeFileNotFound:
		return refuse(http.StatusNotFound, machineapi.CodeFileNotFound, "%s", he.Message)
	case he.Status == http.StatusConflict && he.Code == hostapi.CodeNotRunning, he.Status == http.StatusNotFound:
		return refuse(http.StatusConflict, machineapi.CodeNotRunning, "the Machine %s is not running", name)
	case he.Status == http.StatusRequestEntityTooLarge:
		return refuse(http.StatusRequestEntityTooLarge, machineapi.CodeInvalid, "%s", he.Message)
	case he.Status == http.StatusUnprocessableEntity:
		return refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "%s", he.Message)
	}
	return refuse(http.StatusServiceUnavailable, machineapi.CodeUnavailable, "the host does not answer: %v", err)
}

func (s *Server) events(caller, since string) (machineapi.EventPage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.rec.Logs[caller]
	if l == nil {
		l = &eventLog{}
	}
	after := uint64(0)
	if since != "" {
		n, err := strconv.ParseUint(since, 10, 64)
		if err != nil || n > l.Seq {
			return machineapi.EventPage{}, refuse(http.StatusBadRequest, machineapi.CodeInvalid, "since: %q is not a cursor of this log", since)
		}
		after = n
	}
	floor := l.Floor
	if len(l.Events) > 0 {
		floor = max(floor, l.Events[0].Seq-1)
	} else {
		floor = max(floor, l.Seq)
	}
	if since != "" && after < floor {
		return machineapi.EventPage{}, refuse(http.StatusGone, machineapi.CodeCursorExpired, "the cursor %d is older than the log keeps: list the Machines again", after)
	}
	p := machineapi.EventPage{Events: []machineapi.Event{}, Cursor: strconv.FormatUint(l.Seq, 10)}
	for _, e := range l.Events {
		if e.Seq > after {
			p.Events = append(p.Events, e.Event)
		}
	}
	return p, nil
}

func (s *Server) putSnapshot(caller, name string, r machineapi.SnapshotRequest) (machineapi.Snapshot, bool, error) {
	if err := machineapi.CheckName(name); err != nil {
		return machineapi.Snapshot{}, false, refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "name: %v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.owned(caller, r.Machine)
	if err != nil {
		return machineapi.Snapshot{}, false, refuse(http.StatusUnprocessableEntity, machineapi.CodeMachineNotFound, "no Machine %s", r.Machine)
	}
	if have := s.rec.Snapshots[key(caller, name)]; have != nil {
		if have.Snapshot.MachineID != m.ID {
			return machineapi.Snapshot{}, false, refuse(http.StatusConflict, machineapi.CodeConflict, "the snapshot %s is of another Machine", name)
		}
		return have.Snapshot, false, nil
	}
	if m.Status.Phase == machineapi.PhaseDeleting {
		return machineapi.Snapshot{}, false, refuse(http.StatusConflict, machineapi.CodeDeleting, "the Machine %s is being deleted", r.Machine)
	}
	snap := &snapshot{Caller: caller, ID: newID(), Snapshot: machineapi.Snapshot{Name: name, Machine: r.Machine, MachineID: m.ID,
		Spec: m.Spec.Redact(), Phase: machineapi.SnapshotPending, CreatedAt: s.o.Now().UTC()}}
	s.rec.Snapshots[key(caller, name)] = snap
	if err := s.save(); err != nil {
		return machineapi.Snapshot{}, false, err
	}
	return snap.Snapshot, true, nil
}

func (s *Server) snapshot(caller, name string) (machineapi.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap := s.rec.Snapshots[key(caller, name)]
	if snap == nil {
		return machineapi.Snapshot{}, refuse(http.StatusNotFound, machineapi.CodeNotFound, "no snapshot %s", name)
	}
	return snap.Snapshot, nil
}

func (s *Server) snapshots(caller string) machineapi.SnapshotList {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := machineapi.SnapshotList{Snapshots: []machineapi.Snapshot{}}
	for _, k := range slices.Sorted(maps.Keys(s.rec.Snapshots)) {
		if snap := s.rec.Snapshots[k]; snap.Caller == caller {
			out.Snapshots = append(out.Snapshots, snap.Snapshot)
		}
	}
	return out
}

// deleteSnapshot drops the record; the reconciler deletes its disk snapshots, which no record names.
func (s *Server) deleteSnapshot(caller, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rec.Snapshots[key(caller, name)] == nil {
		return refuse(http.StatusNotFound, machineapi.CodeNotFound, "no snapshot %s", name)
	}
	delete(s.rec.Snapshots, key(caller, name))
	return s.save()
}

func (s *Server) putAlias(caller, hostname string, r machineapi.AliasRequest) (machineapi.Alias, bool, error) {
	if err := machineapi.CheckAliasHostname(hostname, s.o.Zone); err != nil {
		return machineapi.Alias{}, false, refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "%v", err)
	}
	if !slices.ContainsFunc(s.o.AliasDomains[caller], func(d string) bool { return machineapi.InDomain(hostname, d) }) {
		return machineapi.Alias{}, false, refuse(http.StatusForbidden, machineapi.CodeAliasDomainNotGranted, "%s is in no domain granted to the caller", hostname)
	}
	cert, err := machineapi.CheckAliasCertificate(hostname, r.Certificate, r.Key, s.o.Now())
	if err != nil {
		return machineapi.Alias{}, false, refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "%v", err)
	}
	read := machineapi.Alias{Hostname: hostname, Machine: r.Machine, Service: r.Service, Certificate: &cert, Key: machineapi.Redacted}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.owned(caller, r.Machine)
	if err != nil || m.Status.Phase == machineapi.PhaseDeleting {
		return machineapi.Alias{}, false, refuse(http.StatusUnprocessableEntity, machineapi.CodeMachineNotFound, "no Machine %s", r.Machine)
	}
	svc := m.Spec.Services
	if read.Service == "" && len(svc) > 0 {
		read.Service = svc[0].Name
	}
	if !slices.ContainsFunc(svc, func(v machineapi.Service) bool { return v.Name == read.Service }) {
		return machineapi.Alias{}, false, refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "service: the Machine %s has no service %q", r.Machine, read.Service)
	}
	others := 0
	for h, a := range s.rec.Aliases {
		if h != hostname && a.Caller == caller && a.Request.Machine == r.Machine {
			others++
		}
	}
	if others >= maxAliasesPerMachine {
		return machineapi.Alias{}, false, refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "the Machine %s has %d aliases, the most it holds", r.Machine, others)
	}
	held := s.rec.Aliases[hostname]
	if held != nil && held.Caller != caller {
		return machineapi.Alias{}, false, refuse(http.StatusConflict, machineapi.CodeAliasTaken, "another caller holds %s", hostname)
	}
	if held != nil {
		if held.Request != r {
			return machineapi.Alias{}, false, refuse(http.StatusConflict, machineapi.CodeConflict, "the alias %s exists for another Machine, service or certificate", hostname)
		}
		return held.Alias, false, nil
	}
	s.rec.Aliases[hostname] = &alias{Caller: caller, MachineID: m.ID, Request: r, Alias: read}
	if err := s.save(); err != nil {
		return machineapi.Alias{}, false, err
	}
	return read, true, nil
}

func (s *Server) alias(caller, hostname string) (machineapi.Alias, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.rec.Aliases[hostname]
	if a == nil || a.Caller != caller {
		return machineapi.Alias{}, refuse(http.StatusNotFound, machineapi.CodeNotFound, "no alias %s", hostname)
	}
	return a.Alias, nil
}

func (s *Server) deleteAlias(caller, hostname string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.rec.Aliases[hostname]
	if a == nil || a.Caller != caller {
		return refuse(http.StatusNotFound, machineapi.CodeNotFound, "no alias %s", hostname)
	}
	delete(s.rec.Aliases, hostname)
	return s.save()
}
