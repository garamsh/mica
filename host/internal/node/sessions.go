package node

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"

	"github.com/garamsh/mica/host/internal/node/session"
	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// SessionPolicy answers who the callers of the computers' sessions are and what they may do.
type SessionPolicy interface {
	// Principal answers who r speaks for, whose credential verified as caller's. An error refuses r as
	// unauthenticated.
	Principal(r *http.Request, caller Caller) (session.Principal, error)
	// Authority decides on the computer that resource is.
	Authority(resource Resource) session.Authority
}

// SessionOptions is what the Sessions are served with.
type SessionOptions struct {
	Policy SessionPolicy
	// Pods reads a Sandbox's Pod for the check a call that runs in the guest gets too, which a session
	// that runs commands is refused by. nil refuses every one.
	Pods PodReader
	// Dir holds a file for each computer, of what of its sessions outlives the node agent.
	Dir string
	// Origins are those whose pages in a browser may open a session (CC-43).
	Origins []string
}

// Sessions serves describe and the sessions of the Computer contract for each VM of a Shim. With none
// the node API serves neither.
type Sessions struct {
	shim *Shim
	opts SessionOptions
	pods *podPolicy
	log  *slog.Logger

	mu     sync.Mutex
	closed bool
	// open are the computers by their VM's key.
	open map[string]*session.Computer
	wg   sync.WaitGroup
}

// NewSessions serves the sessions of shim's VMs, on the node API made after it. It takes up what an
// earlier node agent left of each, so that a halt holds and what ended with a lease is ended before
// anyone asks. The caller closes it, before shim.
func NewSessions(shim *Shim, opts SessionOptions, log *slog.Logger) (*Sessions, error) {
	if err := os.MkdirAll(opts.Dir, 0o700); err != nil {
		return nil, fmt.Errorf("the directory of the computers' sessions: %w", err)
	}
	s := &Sessions{shim: shim, opts: opts, pods: newPodPolicy(opts.Pods), log: log, open: map[string]*session.Computer{}}
	entries, err := os.ReadDir(opts.Dir)
	if err != nil {
		return nil, fmt.Errorf("the directory of the computers' sessions: %w", err)
	}
	left := map[string]bool{}
	for _, e := range entries {
		left[filepath.Join(opts.Dir, e.Name())] = true
	}
	for key, r := range shim.running() {
		path := s.path(key)
		if !left[path] {
			continue
		}
		delete(left, path)
		// One that does not open is tried again, and refused, when it is asked for.
		if _, err := s.computer(key, r); err != nil {
			log.Error("the sessions of a computer are not taken up", "namespace", r.Namespace, "name", r.Name, "error", err)
		}
	}
	for path := range left {
		s.forget(path)
	}
	shim.mu.Lock()
	defer shim.mu.Unlock()
	shim.sessions = s
	return s, nil
}

func (s *Sessions) path(key string) string {
	return filepath.Join(s.opts.Dir, url.PathEscape(key)+".json")
}

func (s *Sessions) forget(path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.log.Warn("remove what was kept of a computer that is gone", "error", err)
	}
}

// computer answers the sessions of the VM of this key, which runs, making them at the first call.
func (s *Sessions) computer(key string, r Resource) (*session.Computer, error) {
	c, err := s.opened(key, r)
	if err != nil {
		return nil, err
	}
	// The VM may have ended before its computer was there to be ended with it.
	if !s.shim.runs(key) {
		s.end(key)
		return nil, session.ErrClosed
	}
	return c, nil
}

func (s *Sessions) opened(key string, r Resource) (*session.Computer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, session.ErrClosed
	}
	if c := s.open[key]; c != nil {
		return c, nil
	}
	log := s.log.With("namespace", r.Namespace, "name", r.Name)
	authority := &guestAuthority{Authority: s.opts.Policy.Authority(r), pods: s.pods, resource: r, log: log}
	processes := &usingProcesses{
		Processes: session.NewRuntimeProcesses(func(container string) (session.Place, error) { return s.shim.placeOf(key, container) }),
		use:       func() func() { return s.shim.sleep.use(key) },
		uses:      map[session.ProcessRef]func(){},
	}
	c, err := session.NewComputer(authority, processes, session.NewFileStore(s.path(key)), log)
	if err != nil {
		return nil, err
	}
	s.open[key] = c
	return c, nil
}

// end ends the sessions of a VM that ended, and forgets what was kept of them. It waits for nothing,
// and may be called with the Shim locked: nothing asks the Shim with s locked. After Close the next
// node agent forgets it.
func (s *Sessions) end(key string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	c := s.open[key]
	s.wg.Go(func() {
		if c != nil {
			c.Close()
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		// Another call may have ended it meanwhile. A file is removed once nothing writes it.
		if s.open[key] == c {
			delete(s.open, key)
			s.forget(s.path(key))
		}
	})
}

// Close ends every session. What was kept of the computers stays for the next node agent.
func (s *Sessions) Close() {
	s.mu.Lock()
	s.closed = true
	var closing sync.WaitGroup
	for _, c := range s.open {
		closing.Go(c.Close)
	}
	s.mu.Unlock()
	closing.Wait()
	s.wg.Wait()
}

// running answers the VMs that have not ended, by their keys. A Sandbox may have an ended one besides.
func (s *Shim) running() map[string]Resource {
	s.mu.Lock()
	defer s.mu.Unlock()
	vms := map[string]Resource{}
	for key, c := range s.recs.Containers {
		if c.Kind == kindSandbox && c.Proc.Status == statusRunning {
			vms[key] = Resource{Sandbox: nodeapi.Sandbox{Namespace: c.Pod.Namespace, Name: c.Pod.Name}, PodUID: c.Pod.UID}
		}
	}
	return vms
}

// runs answers whether the VM of this key has not ended.
func (s *Shim) runs(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.recs.Containers[key]
	return c != nil && c.Proc.Status == statusRunning
}

// placeOf answers where the container a Pod names, or its main container when none is named, runs now
// in the VM of this key.
func (s *Shim) placeOf(key, container string) (session.Place, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sb := s.recs.Containers[key]
	switch {
	case sb == nil || sb.Proc.Status != statusRunning:
		return session.Place{}, session.ErrNoProcess
	case sb.Disk != nil || sb.Suspended:
		return session.Place{}, session.ErrAsleep
	case s.restarts[sb.MachineID]%2 != 0:
		return session.Place{}, errors.New("the VM is being started again")
	}
	if container == "" {
		container = s.mainLocked(sb)
	}
	c := s.recs.containerNamed(sb.ID, container)
	if c == nil || c.Proc.Status != statusRunning {
		return session.Place{}, fmt.Errorf("%w: the container %q does not run", session.ErrNoProcess, container)
	}
	return session.Place{Runtime: s.runtimes[sb.Handler], Machine: sb.MachineID, Container: c.Name}, nil
}

// powerOf answers whether target's VM sleeps, in memory or on the node's disk, and wakes it not.
func powerOf(ctx context.Context, target *vm) (computerv1alpha1.Power, error) {
	if _, onDisk := target.shim.onDisk(target); onDisk {
		return computerv1alpha1.Power_POWER_ASLEEP, nil
	}
	resp, err := target.runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: target.machineID})
	if err != nil {
		return computerv1alpha1.Power_POWER_UNSPECIFIED, err
	}
	if resp.GetMachine().GetState() == v1alpha2.MachineState_MACHINE_STATE_PAUSED {
		return computerv1alpha1.Power_POWER_ASLEEP, nil
	}
	return computerv1alpha1.Power_POWER_RUNNING, nil
}

// guestAuthority is the policy's Authority, which the right to run commands needs the check of the
// Pod's spec beside, as the node API's calls into the guest do.
type guestAuthority struct {
	session.Authority
	pods     *podPolicy
	resource Resource
	log      *slog.Logger
}

func (a *guestAuthority) Decide(ctx context.Context, p session.Principal, ask session.Ask) session.Decision {
	d := a.Authority.Decide(ctx, p, ask)
	if d != session.Allow || ask.Action != computerapi.ActionProcess {
		return d
	}
	switch name, detail := a.pods.check(ctx, a.resource.Sandbox, a.resource.PodUID); name {
	case "":
		return session.Allow
	case nodeapi.ProblemPodPolicyUnavailable:
		a.log.Warn("the Pod of a computer cannot be checked", "detail", detail)
		return session.Unavailable
	default:
		a.log.Info("a session may run no command", "detail", detail)
		return session.Refuse
	}
}

// usingProcesses has each command count as a use of its VM until it ended, so that no idle pause
// comes while one runs (CC-13).
type usingProcesses struct {
	session.Processes
	use func() func()

	mu   sync.Mutex
	uses map[session.ProcessRef]func()
}

func (u *usingProcesses) begin(ref session.ProcessRef) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.uses[ref] = u.use()
}

func (u *usingProcesses) done(ref session.ProcessRef) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if end := u.uses[ref]; end != nil {
		end()
		delete(u.uses, ref)
	}
}

// Start implements session.Processes.
func (u *usingProcesses) Start(ctx context.Context, ref session.ProcessRef, spec *computerv1alpha1.StartProcess) error {
	u.begin(ref)
	err := u.Processes.Start(ctx, ref, spec)
	for _, none := range []error{session.ErrAsleep, session.ErrTooMany, session.ErrUnsupported, session.ErrNotStarted} {
		if errors.Is(err, none) {
			u.done(ref)
		}
	}
	return err
}

// Adopt implements session.Processes.
func (u *usingProcesses) Adopt(ref session.ProcessRef) {
	u.begin(ref)
	u.Processes.Adopt(ref)
}

// Output implements session.Processes. The computer reads each command's to its end.
func (u *usingProcesses) Output(ctx context.Context, ref session.ProcessRef, from uint64, fn func(uint64, computerv1alpha1.Output, []byte) error) (*computerv1alpha1.ProcessEnd, error) {
	end, err := u.Processes.Output(ctx, ref, from, fn)
	if err == nil || errors.Is(err, session.ErrNoProcess) {
		u.done(ref)
	}
	return end, err
}
