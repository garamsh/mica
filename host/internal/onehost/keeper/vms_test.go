package keeper

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
)

// thing is a VM or a container of fakeVMs.
type thing struct {
	node.Standing
	vm  string
	run node.ContainerRun
}

// fakeVMs holds VMs and containers by the rules *node.Shim holds them, and
// outlives the Keeper as micad does.
type fakeVMs struct {
	mu   sync.Mutex
	held map[string]*thing
	// calls are what was asked and done, in order.
	calls []string
	// before is called ahead of each call, which fails with its error and then
	// does nothing. after is called once it is done.
	before func(ctx context.Context, call string) error
	after  func(call string)
	// deaf holds the containers that do not end when they are told to.
	deaf map[string]bool
}

func newFakeVMs() *fakeVMs { return &fakeVMs{held: map[string]*thing{}, deaf: map[string]bool{}} }

// hook sets before and after while a Keeper runs.
func (f *fakeVMs) hook(before func(context.Context, string) error, after func(string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.before, f.after = before, after
}

func (f *fakeVMs) call(ctx context.Context, call string, do func() error) error {
	f.mu.Lock()
	before, after := f.before, f.after
	f.mu.Unlock()
	if before != nil {
		if err := before(ctx, call); err != nil {
			return err
		}
	}
	if ctx.Err() != nil {
		return status.FromContextError(ctx.Err()).Err()
	}
	f.mu.Lock()
	err := do()
	if err == nil {
		f.calls = append(f.calls, call)
	}
	f.mu.Unlock()
	if err == nil && after != nil {
		after(call)
	}
	return err
}

func refused(format string, args ...any) error {
	return status.Errorf(codes.FailedPrecondition, format, args...)
}

func (f *fakeVMs) CreateVM(ctx context.Context, vm node.PodVM) error {
	return f.call(ctx, "make vm", func() error {
		if f.held[vm.ID] != nil {
			return status.Error(codes.AlreadyExists, vm.ID)
		}
		f.held[vm.ID] = &thing{Standing: node.Standing{Phase: node.PhaseCreated}}
		return nil
	})
}

func (f *fakeVMs) CreateContainer(ctx context.Context, vm, id string, run node.ContainerRun) error {
	return f.call(ctx, "make "+short(id), func() error {
		if v := f.held[vm]; v == nil || v.Phase != node.PhaseRunning || v.Held {
			return refused("the VM does not run")
		}
		for other, t := range f.held {
			if t.vm == vm && (t.Name == run.Name || other == id) {
				return status.Error(codes.AlreadyExists, other)
			}
		}
		f.held[id] = &thing{Standing: node.Standing{Phase: node.PhaseCreated, Name: run.Name}, vm: vm, run: run}
		return nil
	})
}

func (f *fakeVMs) Start(ctx context.Context, req *v1alpha1.StartRequest) (*v1alpha1.StartResponse, error) {
	return nil, f.call(ctx, "start "+short(req.GetContainerId()), func() error {
		t := f.held[req.GetContainerId()]
		switch {
		case t == nil:
			return status.Error(codes.NotFound, req.GetContainerId())
		case t.Phase != node.PhaseCreated, t.vm != "" && f.held[t.vm].Phase != node.PhaseRunning:
			return refused("it is %s", t.Phase)
		}
		t.Phase = node.PhaseRunning
		return nil
	})
}

func (f *fakeVMs) StartAgain(ctx context.Context, id string) error {
	return f.call(ctx, "start again "+short(id), func() error {
		t := f.held[id]
		if t == nil || t.Phase != node.PhaseEnded || t.vm != "" && (!t.WithVM || f.held[t.vm].Phase != node.PhaseRunning) {
			return refused("it is not one to start again")
		}
		t.Standing = node.Standing{Phase: node.PhaseRunning, Name: t.Name}
		return nil
	})
}

func (f *fakeVMs) StopVM(ctx context.Context, id string) error {
	return f.call(ctx, "stop "+short(id), func() error {
		f.endLocked(id, 255)
		return nil
	})
}

// SuspendVM holds the VM asleep in memory before the call that moves it to the
// disk, which a hook may fail.
func (f *fakeVMs) SuspendVM(ctx context.Context, id string) error {
	f.mu.Lock()
	t := f.held[id]
	if t == nil || t.Phase != node.PhaseRunning {
		f.mu.Unlock()
		return refused("the VM does not run")
	}
	t.Held, t.Asleep = true, node.ReasonPaused
	f.mu.Unlock()
	return f.call(ctx, "suspend "+short(id), func() error {
		t.Asleep = node.ReasonNodeSnapshot
		return nil
	})
}

func (f *fakeVMs) ResumeVM(ctx context.Context, id string) error {
	return f.call(ctx, "resume "+short(id), func() error {
		t := f.held[id]
		if t == nil || t.Phase != node.PhaseRunning {
			return refused("the VM does not run")
		}
		t.Held, t.Asleep = false, ""
		return nil
	})
}

func (f *fakeVMs) Kill(ctx context.Context, req *v1alpha1.KillRequest) (*v1alpha1.KillResponse, error) {
	id := req.GetContainerId()
	return nil, f.call(ctx, fmt.Sprintf("signal %s %d", short(id), req.GetSignal()), func() error {
		t := f.held[id]
		if t == nil || t.Phase == node.PhaseEnded {
			return status.Error(codes.NotFound, id)
		}
		if req.GetSignal() == sigKill || t.Phase == node.PhaseCreated || !f.deaf[t.Name] {
			f.endLocked(id, 128+req.GetSignal())
		}
		return nil
	})
}

func (f *fakeVMs) Delete(ctx context.Context, req *v1alpha1.DeleteRequest) (*v1alpha1.DeleteResponse, error) {
	id := req.GetContainerId()
	return nil, f.call(ctx, "delete "+short(id), func() error {
		t := f.held[id]
		if t == nil {
			return status.Error(codes.NotFound, id)
		}
		if t.Phase != node.PhaseEnded {
			return refused("it is %s", t.Phase)
		}
		for other, o := range f.held {
			if o.vm == id {
				return refused("%s is in it", other)
			}
		}
		delete(f.held, id)
		return nil
	})
}

func (f *fakeVMs) DeleteVM(ctx context.Context, vm node.PodVM) error {
	f.mu.Lock()
	held := f.held[vm.ID] != nil
	f.mu.Unlock()
	if !held {
		return f.call(ctx, "delete vm", func() error { return nil })
	}
	_, err := f.Delete(ctx, &v1alpha1.DeleteRequest{ContainerId: vm.ID})
	return err
}

func (f *fakeVMs) Standing(id string) (node.Standing, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t := f.held[id]; t != nil {
		return t.Standing, true
	}
	return node.Standing{}, false
}

func (f *fakeVMs) StandingOf(vm string) map[string]node.Standing {
	f.mu.Lock()
	defer f.mu.Unlock()
	held := map[string]node.Standing{}
	for id, t := range f.held {
		if t.vm == vm {
			held[id] = t.Standing
		}
	}
	return held
}

// endLocked ends a container, or a VM with what runs in it.
func (f *fakeVMs) endLocked(id string, code uint32) {
	t := f.held[id]
	t.Phase, t.Status, t.Held, t.Asleep = node.PhaseEnded, code, false, ""
	for _, o := range f.held {
		if o.vm == id && o.Phase == node.PhaseRunning {
			o.Phase, o.Status, o.WithVM = node.PhaseEnded, 255, true
		}
	}
}

// end ends the container or VM that call names as short does.
func (f *fakeVMs) end(name string, code uint32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, t := range f.held {
		if short(id) == name && t.Phase == node.PhaseRunning {
			f.endLocked(id, code)
			return
		}
	}
	panic("nothing runs as " + name)
}

// unhold leaves the VM asleep with its hold taken off, as an end of mica-host
// within ResumeVM does.
func (f *fakeVMs) unhold() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, t := range f.held {
		if short(id) == "vm" {
			t.Held = false
		}
	}
}

// taken answers the calls made since the last time.
func (f *fakeVMs) taken() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := f.calls
	f.calls = nil
	return calls
}

// running answers what runs, by its short name.
func (f *fakeVMs) running() map[string]bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	names := map[string]bool{}
	for id, t := range f.held {
		if t.Phase == node.PhaseRunning {
			names[short(id)] = true
		}
	}
	return names
}

// short is an id without the Sandbox's uid: "vm", or "c0-1" for the first
// container's second attempt.
func short(id string) string {
	const uid = 36
	if len(id) == uid {
		return "vm"
	}
	return strings.TrimPrefix(id[uid:], "-")
}
