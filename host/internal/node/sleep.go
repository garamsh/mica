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

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// ConditionSleep is the Sandbox condition that reports a VM sleeping under
// its running Pod: its reason the depth, its transition time when it fell
// asleep and its message what put it to sleep (ADR 0118 item 2). An awake
// VM's Sandbox carries none.
const ConditionSleep = "mvmd.garam.sh/Sleep"

// ReasonPaused is ConditionSleep's reason for a VM paused in memory.
const ReasonPaused = "Paused"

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
// it now, and, while it sleeps, since when and what put it to sleep. It is
// held in memory: a node agent started again treats each VM as just used,
// and a paused one as paused by an unknown cause.
type sleepBook struct {
	now func() time.Time

	mu  sync.Mutex
	vms map[string]*vmUse
}

// vmUse is one VM's entry in the sleepBook, by machine id.
type vmUse struct {
	lastUsed time.Time
	open     int
	// asleep is set while the VM is paused.
	asleep *sleepCause
	// turning is held while the VM is woken or paused, so two connections
	// arriving together resume it once.
	turning sync.Mutex
}

// sleepCause is what put a VM to sleep, and when.
type sleepCause struct {
	since time.Time
	cause string
}

func newSleepBook(now func() time.Time) *sleepBook {
	return &sleepBook{now: now, vms: map[string]*vmUse{}}
}

// entry answers machineID's entry, made as just used when it is new. The
// caller holds b.mu.
func (b *sleepBook) entry(machineID string) *vmUse {
	u, ok := b.vms[machineID]
	if !ok {
		u = &vmUse{lastUsed: b.now()}
		b.vms[machineID] = u
	}
	return u
}

// turning locks machineID against another wake or pause until the answered
// func unlocks it.
func (b *sleepBook) turning(machineID string) (unlock func()) {
	b.mu.Lock()
	u := b.entry(machineID)
	b.mu.Unlock()
	u.turning.Lock()
	return u.turning.Unlock
}

// use opens a use of machineID, which keeps it from counting as idle until
// the answered func closes it.
func (b *sleepBook) use(machineID string) (done func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	u := b.entry(machineID)
	u.open++
	u.lastUsed = b.now()
	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			u := b.entry(machineID)
			u.open--
			u.lastUsed = b.now()
		})
	}
}

// paused records machineID put to sleep by cause, unless it is recorded
// asleep already, and answers what is recorded.
func (b *sleepBook) paused(machineID, cause string) sleepCause {
	b.mu.Lock()
	defer b.mu.Unlock()
	u := b.entry(machineID)
	if u.asleep == nil {
		u.asleep = &sleepCause{since: b.now(), cause: cause}
	}
	return *u.asleep
}

// woke records machineID awake and just used.
func (b *sleepBook) woke(machineID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	u := b.entry(machineID)
	u.asleep = nil
	u.lastUsed = b.now()
}

// notAsleep records machineID awake without counting it as used, for a VM
// found running.
func (b *sleepBook) notAsleep(machineID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.entry(machineID).asleep = nil
}

// idleFor answers how long machineID has had no open use and no use begun or
// ended; zero while a use is open.
func (b *sleepBook) idleFor(machineID string) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	u := b.entry(machineID)
	if u.open > 0 {
		return 0
	}
	return b.now().Sub(u.lastUsed)
}

// forget drops the entries of VMs not in held.
func (b *sleepBook) forget(held func(machineID string) bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	maps.DeleteFunc(b.vms, func(id string, _ *vmUse) bool { return !held(id) })
}

// wakeVM resumes target's VM when it is paused and answers the Machine as it
// runs; a VM in any other state than running or paused is errNotAwake.
func wakeVM(ctx context.Context, target *vm) (*v1alpha2.Machine, error) {
	defer target.sleep.turning(target.machineID)()
	resp, err := target.runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: target.machineID})
	if err != nil {
		return nil, &runtimeCallError{"inspect", err}
	}
	m := resp.GetMachine()
	switch m.GetState() {
	case v1alpha2.MachineState_MACHINE_STATE_RUNNING:
		return m, nil
	case v1alpha2.MachineState_MACHINE_STATE_PAUSED:
		if _, err := target.runtime.ResumeMachine(ctx, &v1alpha2.ResumeMachineRequest{MachineId: target.machineID}); err != nil {
			return nil, &runtimeCallError{"resume", err}
		}
		target.sleep.woke(target.machineID)
		m.State = v1alpha2.MachineState_MACHINE_STATE_RUNNING
		return m, nil
	}
	return nil, fmt.Errorf("%w: it is %s", errNotAwake, stateWord(m.GetState()))
}

// pauseVM pauses target's VM when it runs, recording cause, and answers
// what put it to sleep; a VM paused already keeps its cause.
func pauseVM(ctx context.Context, target *vm, cause string) (sleepCause, error) {
	defer target.sleep.turning(target.machineID)()
	resp, err := target.runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: target.machineID})
	if err != nil {
		return sleepCause{}, &runtimeCallError{"inspect", err}
	}
	switch s := resp.GetMachine().GetState(); s {
	case v1alpha2.MachineState_MACHINE_STATE_PAUSED:
		return target.sleep.paused(target.machineID, causeUnknown), nil
	case v1alpha2.MachineState_MACHINE_STATE_RUNNING:
		if _, err := target.runtime.PauseMachine(ctx, &v1alpha2.PauseMachineRequest{MachineId: target.machineID}); err != nil {
			return sleepCause{}, &runtimeCallError{"pause", err}
		}
		return target.sleep.paused(target.machineID, cause), nil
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
}

// NewIdlePauser answers an IdlePauser over shim's VMs that pauses a VM
// unused for after. interval zero is DefaultIdleInterval.
func NewIdlePauser(shim *Shim, after, interval time.Duration, log *slog.Logger) *IdlePauser {
	if interval == 0 {
		interval = DefaultIdleInterval
	}
	return &IdlePauser{shim: shim, after: after, interval: interval, log: log}
}

// Run looks for idle VMs every interval until ctx ends.
func (p *IdlePauser) Run(ctx context.Context) {
	tick := time.NewTicker(p.interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			p.pass(ctx)
		}
	}
}

// pass pauses each held VM idle for the idle time.
func (p *IdlePauser) pass(ctx context.Context) {
	held := p.shim.heldVMs()
	machines := map[string]bool{}
	for _, h := range held {
		machines[h.machineID] = true
	}
	p.shim.sleep.forget(func(id string) bool { return machines[id] })
	cause := "no use for " + p.after.String()
	for _, sandbox := range slices.SortedFunc(maps.Keys(held), compareSandbox) {
		h := held[sandbox]
		if h.stopped || p.shim.sleep.idleFor(h.machineID) < p.after {
			continue
		}
		if _, err := pauseVM(ctx, h.vm(p.shim.sleep), cause); err != nil && !errors.Is(err, errNotAwake) {
			p.log.Warn("pause an idle VM", "namespace", sandbox.Namespace, "name", sandbox.Name, "error", err)
		}
	}
}
