package node

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/garamsh/mica/host/internal/node/session"
	"github.com/garamsh/mica/lib/atomicfile"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// SessionOptions is what the Sessions are served with.
type SessionOptions struct {
	// Credentials may be nil where each caller's credential is the socket it came on.
	Credentials CredentialVerifier
	Authz       Authorizer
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

	// ctx ends with the Sessions, and what they do for no one call with it.
	ctx    context.Context
	cancel context.CancelFunc

	mu     sync.Mutex
	closed bool
	// open are the computers by their VM's key.
	open map[string]*servedSessions
	wg   sync.WaitGroup
}

// servedSessions are the sessions of one VM, and what their commands use of it.
type servedSessions struct {
	*session.Computer
	processes *usingProcesses
	// waking is true while a wakeLater runs, and wakeAgain once another was asked for meanwhile. Both
	// are guarded by the lock of Sessions.
	waking, wakeAgain bool
}

// NewSessions serves the sessions of shim's VMs, on the node API made after it. It takes up what an
// earlier node agent left of each apart from its caller, since the runtime may not answer: a computer
// that is asked for before is taken up by who asks, so a halt holds from the first call on. The caller
// closes it, before shim.
func NewSessions(shim *Shim, opts SessionOptions, log *slog.Logger) (*Sessions, error) {
	if err := os.MkdirAll(opts.Dir, 0o700); err != nil {
		return nil, fmt.Errorf("the directory of the computers' sessions: %w", err)
	}
	s := &Sessions{shim: shim, opts: opts, pods: newPodPolicy(opts.Pods), log: log, open: map[string]*servedSessions{}}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	entries, err := os.ReadDir(opts.Dir)
	if err != nil {
		s.cancel()
		return nil, fmt.Errorf("the directory of the computers' sessions: %w", err)
	}
	left := map[string]bool{}
	for _, e := range entries {
		left[filepath.Join(opts.Dir, e.Name())] = true
	}
	// From here a sleep or a wake of a VM is told to its sessions.
	shim.mu.Lock()
	shim.sessions = s
	shim.mu.Unlock()
	for key, r := range shim.running() {
		path := s.path(key)
		if !left[path] {
			continue
		}
		delete(left, path)
		s.wg.Go(func() {
			// One that does not open is tried again, and refused, when it is asked for.
			if _, err := s.computer(s.ctx, key, r); err != nil && s.ctx.Err() == nil {
				log.Error("the sessions of a computer are not taken up", "namespace", r.Namespace, "name", r.Name, "error", err)
			}
		})
	}
	for _, key := range shim.suspended() {
		// The node agent ended between the end of the VM and what follows it.
		if left[s.path(key)] {
			s.putAway(key, nil)
		}
		delete(left, s.path(key))
		delete(left, s.path(suspendSnapshotID(key)))
		if to := shim.restoredTo(suspendSnapshotID(key)); left[s.path(to)] {
			s.putAway(to, nil)
			delete(left, s.path(to))
		}
	}
	for path := range left {
		s.forget(path)
	}
	return s, nil
}

// authority asks the policy about the computer that r is.
func (s *Sessions) authority(r Resource) *sessionAuthority {
	return &sessionAuthority{
		credentials: s.opts.Credentials, authz: s.opts.Authz, pods: s.pods, resource: r, log: s.log.With("namespace", r.Namespace, "name", r.Name),
	}
}

func (s *Sessions) path(key string) string {
	return filepath.Join(s.opts.Dir, url.PathEscape(key)+".json")
}

func (s *Sessions) forget(path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.log.Warn("remove what was kept of a computer that is gone", "error", err)
	}
}

// computer answers the sessions of the VM of this key, which runs, making them at the first call. ctx
// bounds what is asked of the node's runtime then.
func (s *Sessions) computer(ctx context.Context, key string, r Resource) (*session.Computer, error) {
	c, err := s.held(key)
	if c == nil && err == nil {
		unlock := s.shim.sleep.turning(key)
		c, err = s.opened(ctx, key, r)
		unlock()
	}
	if err != nil {
		return nil, err
	}
	// The VM may have ended before its computer was there to be ended with it.
	if !s.shim.runs(key) {
		s.end(key)
		return nil, session.ErrClosed
	}
	return c.Computer, nil
}

// has answers whether the sessions of the VM of this key are open.
func (s *Sessions) has(key string) bool {
	c, _ := s.held(key)
	return c != nil
}

// held answers the sessions that are open of the VM of this key, or nil.
func (s *Sessions) held(key string) (*servedSessions, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, session.ErrClosed
	}
	return s.open[key], nil
}

// opened is computer with the VM's turning lock held, so that it neither falls asleep nor wakes
// before its sessions are there to be told.
func (s *Sessions) opened(ctx context.Context, key string, r Resource) (*servedSessions, error) {
	c, made, err := s.made(key, r)
	if err != nil {
		return nil, err
	}
	if made {
		s.shim.computers.give(key, c.Computer)
	}
	if err := s.wakeWithVM(ctx, key); err != nil && s.ctx.Err() == nil {
		s.log.Warn("whether the VM of a computer runs is not known, which is asked again", "namespace", r.Namespace, "name", r.Name, "error", err)
		s.wakeLater(key)
	}
	return c, nil
}

// made answers the sessions of the VM of this key, and whether it made them.
func (s *Sessions) made(key string, r Resource) (*servedSessions, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, false, session.ErrClosed
	}
	if c := s.open[key]; c != nil {
		return c, false, nil
	}
	log := s.log.With("namespace", r.Namespace, "name", r.Name)
	processes := &usingProcesses{
		Processes: session.NewRuntimeProcesses(func(ctx context.Context, container string) (session.Place, error) {
			return s.shim.placeOf(ctx, key, container)
		}),
		use: func() func() { return s.shim.sleep.use(key) }, asleep: true,
		uses: map[session.ProcessRef]func(){},
	}
	wake := func(ctx context.Context) error {
		target := s.shim.vmOfKey(key)
		if target == nil {
			return errNotAwake
		}
		_, err := wakeVM(ctx, target)
		return err
	}
	c, err := session.NewComputer(s.authority(r), processes, session.NewFileStore(s.path(key)), wake, log)
	if err != nil {
		return nil, false, err
	}
	s.open[key] = &servedSessions{Computer: c, processes: processes}
	return s.open[key], true, nil
}

// sleep tells the sessions of the VM of this key that it is about to sleep. The caller holds its
// turning lock.
func (s *Sessions) sleep(key string) {
	if s == nil {
		return
	}
	if c, _ := s.held(key); c != nil {
		c.Sleep()
		c.processes.sleep(true)
	}
}

// sleepBeforeSuspend is sleep for a VM whose suspend snapshot is about to be taken and is recorded.
// What such a VM does until it ended is not in the snapshot, so its sessions only end what is halted
// there.
func (s *Sessions) sleepBeforeSuspend(key string) {
	if s == nil {
		return
	}
	defer s.shim.sleep.turning(key)()
	if c, _ := s.held(key); c != nil {
		c.Depart()
		c.processes.sleep(true)
	}
}

// wake tells the sessions of the VM of this key that it runs. It returns once what was halted while it
// slept is being ended, and the caller, who holds the turning lock, asks the guest for nothing before
// (CC-27). A VM that is kept in its suspend snapshot is not woken by it, and what is halted is ended
// there too.
func (s *Sessions) wake(key string) {
	if s == nil {
		return
	}
	c, _ := s.held(key)
	switch {
	case c == nil:
	case s.shim.suspending(key):
		c.Depart()
	default:
		c.processes.sleep(false)
		c.Wake()
	}
}

// wakeWithVM is wake where the VM of this key runs. The caller holds its turning lock, for no longer
// than the runtime is given to answer.
func (s *Sessions) wakeWithVM(ctx context.Context, key string) error {
	ctx, cancel := context.WithTimeout(ctx, sessionAskTimeout)
	defer cancel()
	runs, err := s.shim.awake(ctx, key)
	if err == nil && runs {
		s.wake(key)
	}
	return err
}

// wakeLater is wakeWithVM apart from the caller, again until it is known whether the VM runs. One asks
// for each VM, however many are called.
func (s *Sessions) wakeLater(key string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.open[key]
	if s.closed || c == nil {
		return
	}
	if c.waking {
		c.wakeAgain = true
		return
	}
	c.waking = true
	over := func(known bool) bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.open[key] == c && (c.wakeAgain || !known) {
			c.wakeAgain = false
			return false
		}
		c.waking = false
		return true
	}
	s.wg.Go(func() {
		for {
			unlock := s.shim.sleep.turning(key)
			err := s.wakeWithVM(s.ctx, key)
			unlock()
			if over(err == nil) {
				return
			}
			select {
			case <-s.ctx.Done():
				return
			case <-time.After(time.Second):
			}
		}
	})
}

// sessionAskTimeout bounds what is asked of the node's runtime for no one call.
const sessionAskTimeout = 10 * time.Second

// end ends the sessions of a VM that ended. What was kept of them is forgotten, or goes with the VM's
// suspend snapshot where there is one. It waits for nothing, and may be called with the Shim locked:
// nothing asks the Shim with s locked. After Close the next node agent does it.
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
	s.wg.Go(func() { s.ended(key, c) })
}

func (s *Sessions) ended(key string, c *servedSessions) {
	if c != nil {
		c.Close()
	}
	s.putAway(key, c)
}

// putAway moves what was kept of the ended VM of this key to its suspend snapshot, or forgets it. Where
// the VM was restored from a suspend snapshot that another may be restored from again, its halt goes on
// with that one. c is its sessions, which are closed, or nil when there were none.
func (s *Sessions) putAway(key string, c *servedSessions) {
	suspended, from := s.shim.suspending(key), s.shim.restoredFrom(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	// Another call may have done it meanwhile. A file is moved once nothing writes it.
	if s.open[key] != c {
		return
	}
	delete(s.open, key)
	if !suspended {
		if from != "" {
			if err := session.KeepHalt(session.NewFileStore(s.path(key)), session.NewFileStore(s.path(from))); err != nil {
				s.log.Error("a computer's halt is not kept with the suspend snapshot it was restored from", "error", err)
			}
		}
		s.forget(s.path(key))
		return
	}
	if err := os.Rename(s.path(key), s.path(suspendSnapshotID(key))); err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.log.Error("a computer's halt and processes are not kept with its suspend snapshot", "error", err)
	}
}

// settleSuspended has what was kept of the VM that the suspend snapshot from is of beside it, and the
// halt of one that was restored from it already, before another VM is restored from it.
func (s *Sessions) settleSuspended(from string) {
	if s == nil {
		return
	}
	key, ok := strings.CutPrefix(from, suspendSnapshotID(""))
	if !ok {
		return
	}
	keys := []string{key}
	if to := s.shim.restoredTo(from); to != "" && !s.shim.runs(to) {
		keys = append(keys, to)
	}
	for _, key := range keys {
		if c, err := s.held(key); err == nil {
			s.ended(key, c)
		}
	}
}

// handOver gives the VM of this key, restored from the suspend snapshot from, what was kept of the one
// before it. The snapshot keeps its own until it is forgotten, so that this can be done again. It may be
// called with the Shim locked.
func (s *Sessions) handOver(from, key string) error {
	if s == nil {
		return nil
	}
	data, err := os.ReadFile(s.path(from))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err == nil {
		err = atomicfile.Write(s.path(key), data, 0o600)
	}
	if err != nil {
		return fmt.Errorf("take up a computer's halt and processes: %w", err)
	}
	return nil
}

// takeUp opens the sessions of a VM that was just restored from its suspend snapshot, so that what was
// halted is ended before anything else is asked of the guest. The caller holds its turning lock.
func (s *Sessions) takeUp(ctx context.Context, key string) {
	r, ok := s.shim.running()[key]
	if _, err := os.Stat(s.path(key)); err != nil || !ok {
		return
	}
	if _, err := s.opened(ctx, key, r); err != nil {
		s.log.Error("the sessions of a restored computer are not taken up", "namespace", r.Namespace, "name", r.Name, "error", err)
	}
}

// suspendForgotten forgets what was kept with the suspend snapshot id, which is no longer to be
// restored. The VM it was taken of may run on. It waits for nothing, and may be called with the Shim
// locked.
func (s *Sessions) suspendForgotten(id string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.forget(s.path(id))
	s.mu.Unlock()
	s.wakeLater(strings.TrimPrefix(id, suspendSnapshotID("")))
}

// Close ends every session. What was kept of the computers stays for the next node agent.
func (s *Sessions) Close() {
	s.mu.Lock()
	s.closed = true
	s.cancel()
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

// suspending answers whether a suspend snapshot of the VM of this key is recorded, whether or not it is
// taken yet, and is not outdated by the VM.
func (s *Shim) suspending(key string) bool { return slices.Contains(s.suspended(), key) }

// suspended answers the keys of the VMs whose suspend snapshots are recorded and not outdated.
func (s *Shim) suspended() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var keys []string
	for _, rec := range s.recs.Suspended {
		if !rec.Outdated {
			keys = append(keys, strings.TrimPrefix(rec.Snapshot.ID, suspendSnapshotID("")))
		}
	}
	return keys
}

// restoredTo answers the key of the VM last restored from the suspend snapshot id, while it is recorded,
// or "".
func (s *Shim) restoredTo(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range s.recs.Suspended {
		if rec.Snapshot.ID == id {
			return rec.RestoredTo
		}
	}
	return ""
}

// restoredFrom answers the recorded suspend snapshot that the VM of this key was the last to be restored
// from, or "".
func (s *Shim) restoredFrom(key string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range s.recs.Suspended {
		if rec.RestoredTo == key {
			return rec.Snapshot.ID
		}
	}
	return ""
}

// vmOfKey answers the VM of this key, or nil when it does not run.
func (s *Shim) vmOfKey(key string) *vm {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.recs.Containers[key]
	if c == nil || c.Kind != kindSandbox || c.Proc.Status != statusRunning {
		return nil
	}
	return s.vmLocked(c)
}

// awake answers whether the VM of this key runs and does not sleep. The caller holds its turning lock.
func (s *Shim) awake(ctx context.Context, key string) (bool, error) {
	target := s.vmOfKey(key)
	if target == nil {
		return false, nil
	}
	if _, onDisk := s.onDisk(target); onDisk {
		return false, nil
	}
	resp, err := target.runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: target.machineID})
	return resp.GetMachine().GetState() == v1alpha2.MachineState_MACHINE_STATE_RUNNING, err
}

// placeOf answers where the container a Pod names, or its main container when none is named, runs now
// in the VM of this key.
func (s *Shim) placeOf(ctx context.Context, key, container string) (session.Place, error) {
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
	at := session.Place{Runtime: s.runtimes[sb.Handler], Machine: sb.MachineID, Name: container}
	switch {
	case c != nil && c.Proc.Status == statusRunning:
		at.Container = c.Name
		return at, nil
	case sb.FromSuspend && (c == nil || c.Proc.Status == statusCreated):
		// The guest runs it already, and the new Pod does not have it yet.
		s.mu.Unlock()
		defer s.mu.Lock()
		return placeInGuest(ctx, at, container)
	}
	return session.Place{}, fmt.Errorf("%w: the container %q does not run", session.ErrNoProcess, container)
}

// placeInGuest answers at with the container of this Kubernetes name that its Machine runs.
func placeInGuest(ctx context.Context, at session.Place, container string) (session.Place, error) {
	resp, err := at.Runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: at.Machine})
	if err != nil {
		return session.Place{}, fmt.Errorf("inspect the VM: %w", err)
	}
	for _, c := range resp.GetMachine().GetContainers() {
		if c.GetKubernetesName() == container && c.GetState() == v1alpha2.ContainerState_CONTAINER_STATE_RUNNING {
			at.Container = c.GetName()
			return at, nil
		}
	}
	if resp.GetMachine().GetState() != v1alpha2.MachineState_MACHINE_STATE_RUNNING {
		return session.Place{}, errors.New("the VM does not run")
	}
	return session.Place{}, fmt.Errorf("%w: the restored VM runs no container %q", session.ErrNoProcess, container)
}

// usingProcesses has each command count as a use of its VM until it ended, so that no idle pause
// comes while one runs (CC-13). In a VM that sleeps no command runs, so none is a use of it and it can go
// on to the node's disk.
type usingProcesses struct {
	session.Processes
	use func() func()

	mu     sync.Mutex
	asleep bool
	// uses are the commands that have not ended, each with what ends its use, or nil in a VM that sleeps.
	uses map[session.ProcessRef]func()
}

func (u *usingProcesses) begin(ref session.ProcessRef) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.uses[ref] = nil
	if !u.asleep {
		u.uses[ref] = u.use()
	}
}

// sleep has the uses end with the VM's sleep, or begin again with its wake.
func (u *usingProcesses) sleep(asleep bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.asleep == asleep {
		return
	}
	u.asleep = asleep
	for ref, end := range u.uses {
		if asleep {
			end()
			u.uses[ref] = nil
		} else {
			u.uses[ref] = u.use()
		}
	}
}

func (u *usingProcesses) done(ref session.ProcessRef) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if end := u.uses[ref]; end != nil {
		end()
	}
	delete(u.uses, ref)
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
