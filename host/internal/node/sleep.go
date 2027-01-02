package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// ConditionSleep is the Sandbox condition that reports a VM sleeping under
// its running Pod: its reason the depth, its transition time when it fell
// asleep and its message what put it to sleep (ADR 0118 item 2). An awake
// VM's Sandbox carries none.
const ConditionSleep = "sandbox.garam.sh/Sleep"

// ConditionSleep's reasons, the depth a VM sleeps at.
const (
	// ReasonPaused is a VM paused in memory.
	ReasonPaused = "Paused"
	// ReasonNodeSnapshot is a VM snapshotted to the node's disk, its VMM
	// ended (ADR 0167).
	ReasonNodeSnapshot = "NodeSnapshot"
)

// causeUnknown is what put a VM to sleep when the node agent finds it paused
// without having paused it, such as before a restart of its own.
const causeUnknown = "found paused; what paused it is not known"

// errNotAwake is a VM that can be neither resumed nor used: it is stopped,
// faulted or not yet started.
var errNotAwake = errors.New("the VM is not running")

// runtimeCallError is a runtime API call that failed, named by op.
type runtimeCallError struct {
	op  string
	err error
}

func (e *runtimeCallError) Error() string { return e.op + ": " + e.err.Error() }
func (e *runtimeCallError) Unwrap() error { return e.err }

// sleepBook keeps, per VM, when it was last used, how many uses are open on
// it now, and, while it sleeps in memory, since when and what put it to
// sleep. A VM is keyed by its container's id, which a restore from the
// node's disk keeps while the Machine's id changes. It is held in memory: a
// node agent started again treats each VM as just used, and a paused one as
// paused by an unknown cause.
type sleepBook struct {
	now func() time.Time

	mu  sync.Mutex
	vms map[string]*vmUse
}

// vmUse is one VM's entry in the sleepBook, by container id.
type vmUse struct {
	lastUsed time.Time
	open     int
	// asleep is set while the VM is paused.
	asleep *sleepCause
	// turning is held while the VM is woken, paused or moved to the disk,
	// so two connections arriving together resume it once.
	turning sync.Mutex
}

// sleepCause is what put a VM to sleep, and when; reason is the depth,
// ReasonPaused when empty.
type sleepCause struct {
	since  time.Time
	cause  string
	reason string
}

func newSleepBook(now func() time.Time) *sleepBook {
	return &sleepBook{now: now, vms: map[string]*vmUse{}}
}

// entry answers key's entry, made as just used when it is new. The
// caller holds b.mu.
func (b *sleepBook) entry(key string) *vmUse {
	u, ok := b.vms[key]
	if !ok {
		u = &vmUse{lastUsed: b.now()}
		b.vms[key] = u
	}
	return u
}

// turning locks key against another wake or pause until the answered
// func unlocks it.
func (b *sleepBook) turning(key string) (unlock func()) {
	b.mu.Lock()
	u := b.entry(key)
	b.mu.Unlock()
	u.turning.Lock()
	return u.turning.Unlock
}

// tryTurning is turning when nothing else holds it, or false.
func (b *sleepBook) tryTurning(key string) (unlock func(), ok bool) {
	b.mu.Lock()
	u := b.entry(key)
	b.mu.Unlock()
	return u.turning.Unlock, u.turning.TryLock()
}

// use opens a use of key, which keeps it from counting as idle until
// the answered func closes it.
func (b *sleepBook) use(key string) (done func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	u := b.entry(key)
	u.open++
	u.lastUsed = b.now()
	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			// A use outliving its entry, dropped with its container,
			// makes no new one.
			if u, ok := b.vms[key]; ok {
				u.open--
				u.lastUsed = b.now()
			}
		})
	}
}

// paused records key put to sleep by cause, unless it is recorded
// asleep already, and answers what is recorded.
func (b *sleepBook) paused(key, cause string) sleepCause {
	b.mu.Lock()
	defer b.mu.Unlock()
	u := b.entry(key)
	if u.asleep == nil {
		u.asleep = &sleepCause{since: b.now(), cause: cause}
	}
	return *u.asleep
}

// asleep answers since when and why key sleeps in memory, and whether
// it does, with whether a use is open on it.
func (b *sleepBook) asleep(key string) (sleepCause, bool, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	u := b.entry(key)
	if u.asleep == nil {
		return sleepCause{}, false, u.open > 0
	}
	return *u.asleep, true, u.open > 0
}

// woke records key awake and just used.
func (b *sleepBook) woke(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	u := b.entry(key)
	u.asleep = nil
	u.lastUsed = b.now()
}

// notAsleep records key awake without counting it as used, for a VM
// found running.
func (b *sleepBook) notAsleep(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.entry(key).asleep = nil
}

// idleFor answers how long key has had no open use and no use begun or
// ended; zero while a use is open.
func (b *sleepBook) idleFor(key string) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	u := b.entry(key)
	if u.open > 0 {
		return 0
	}
	return b.now().Sub(u.lastUsed)
}

// drop forgets key's entry, for a container deleted.
func (b *sleepBook) drop(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.vms, key)
}

// forget drops the entries of VMs not in held.
func (b *sleepBook) forget(held func(key string) bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	maps.DeleteFunc(b.vms, func(id string, _ *vmUse) bool { return !held(id) })
}

// wakeVM resumes target's VM when it is paused, restores it when it sleeps
// on the node's disk, and answers the Machine as it runs; a VM in any other
// state than running or paused, or that SuspendVM holds, is errNotAwake.
func wakeVM(ctx context.Context, target *vm) (*v1alpha2.Machine, error) {
	defer target.sleep.turning(target.key)()
	if target.shim.holds(target.key) {
		return nil, fmt.Errorf("%w: its Sandbox is suspended", errNotAwake)
	}
	start := time.Now()
	if target.shim != nil {
		m, err := target.shim.wakeFromDisk(ctx, target)
		if err != nil || m != nil {
			if !errors.Is(err, errNotAwake) {
				target.shim.recordWake(ctx, ReasonNodeSnapshot, start, err)
			}
			if err == nil {
				target.sessions().wake(target.key)
				target.devices().wake(target.key)
			}
			return m, err
		}
	}
	resp, err := target.runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: target.machineID})
	if err != nil {
		return nil, &runtimeCallError{"inspect", err}
	}
	m := resp.GetMachine()
	switch m.GetState() {
	case v1alpha2.MachineState_MACHINE_STATE_RUNNING:
		target.sessions().wake(target.key)
		return m, nil
	case v1alpha2.MachineState_MACHINE_STATE_PAUSED:
		_, err := target.runtime.ResumeMachine(ctx, &v1alpha2.ResumeMachineRequest{MachineId: target.machineID})
		target.shim.recordWake(ctx, ReasonPaused, start, err)
		if err != nil {
			return nil, &runtimeCallError{"resume", err}
		}
		target.sleep.woke(target.key)
		target.sessions().wake(target.key)
		target.devices().wake(target.key)
		m.State = v1alpha2.MachineState_MACHINE_STATE_RUNNING
		return m, nil
	}
	return nil, fmt.Errorf("%w: it is %s", errNotAwake, stateWord(m.GetState()))
}

// pauseVM pauses target's VM when it runs, recording cause, and answers
// what put it to sleep; a VM asleep already, in memory or on the node's
// disk, keeps its cause.
func pauseVM(ctx context.Context, target *vm, cause string) (sleepCause, error) {
	return pauseVMIf(ctx, target, cause, nil)
}

// errInUse is a VM an idle pause found used since it was judged idle.
var errInUse = errors.New("the VM was used since it was judged idle")

// pauseVMIf is pauseVM that first asks still, holding the VM against any
// wake, whether the pause still stands, and is errInUse when it does not.
func pauseVMIf(ctx context.Context, target *vm, cause string, still func() bool) (sleepCause, error) {
	defer target.sleep.turning(target.key)()
	if still != nil && !still() {
		return sleepCause{}, errInUse
	}
	start := time.Now()
	if target.shim != nil {
		if asleep, onDisk := target.shim.onDisk(target); onDisk {
			return asleep, nil
		}
	}
	resp, err := target.runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: target.machineID})
	if err != nil {
		return sleepCause{}, &runtimeCallError{"inspect", err}
	}
	switch s := resp.GetMachine().GetState(); s {
	case v1alpha2.MachineState_MACHINE_STATE_PAUSED:
		target.sessions().sleep(target.key)
		return target.sleep.paused(target.key, causeUnknown), nil
	case v1alpha2.MachineState_MACHINE_STATE_RUNNING:
		target.sessions().sleep(target.key)
		target.devices().sleep(target.key)
		_, err := target.runtime.PauseMachine(ctx, &v1alpha2.PauseMachineRequest{MachineId: target.machineID})
		target.shim.recordPause(ctx, start, err)
		if err != nil {
			target.sessions().wake(target.key)
			target.devices().wake(target.key)
			return sleepCause{}, &runtimeCallError{"pause", err}
		}
		return target.sleep.paused(target.key, cause), nil
	default:
		return sleepCause{}, fmt.Errorf("%w: it is %s", errNotAwake, stateWord(s))
	}
}

// stateWord answers a Machine state as a word, such as "stopped".
func stateWord(s v1alpha2.MachineState) string {
	return strings.ToLower(strings.TrimPrefix(s.String(), "MACHINE_STATE_"))
}

// DefaultIdleInterval is how often the IdlePauser looks for idle VMs.
const DefaultIdleInterval = 10 * time.Second

// IdlePauser pauses in memory each running VM the node holds that has gone
// unused for its idle time: no node API call, no connection through the
// wake proxy and no exec through the shim open on it, and none begun or
// ended within that time.
type IdlePauser struct {
	shim     *Shim
	after    time.Duration
	interval time.Duration
	log      *slog.Logger
	pauses   apart[nodeapi.Sandbox]
}

// NewIdlePauser answers an IdlePauser over shim's VMs that pauses a VM
// unused for after. interval zero is DefaultIdleInterval.
func NewIdlePauser(shim *Shim, after, interval time.Duration, log *slog.Logger) *IdlePauser {
	if interval == 0 {
		interval = DefaultIdleInterval
	}
	return &IdlePauser{shim: shim, after: after, interval: interval, log: log}
}

// Run looks for idle VMs every interval until ctx ends, then waits for the
// pauses it started.
func (p *IdlePauser) Run(ctx context.Context) {
	defer p.pauses.wait()
	tick := time.NewTicker(p.interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			p.look(ctx)
		}
	}
}

// look starts the pause of each held VM idle for the idle time.
func (p *IdlePauser) look(ctx context.Context) {
	held := p.shim.heldVMs()
	keys := map[string]bool{}
	for _, h := range held {
		keys[h.key] = true
	}
	p.shim.sleep.forget(func(key string) bool { return keys[key] })
	cause := "no use for " + p.after.String()
	for _, sandbox := range slices.SortedFunc(maps.Keys(held), compareSandbox) {
		h := held[sandbox]
		if h.stopped || h.disk != nil || p.shim.sleep.idleFor(h.key) < p.after {
			continue
		}
		// The VM is judged again once no wake can run beside the pause: a
		// use begun since the first look keeps it running.
		idle := func() bool { return p.shim.sleep.idleFor(h.key) >= p.after }
		p.pauses.start(sandbox, func() {
			if _, err := pauseVMIf(ctx, h.vm(p.shim), cause, idle); err != nil && !errors.Is(err, errNotAwake) && !errors.Is(err, errInUse) {
				p.log.Warn("pause an idle VM", "namespace", sandbox.Namespace, "name", sandbox.Name, "error", err)
			}
		})
	}
}
