// Package keeper brings one host without Kubernetes to what its Sandboxes say:
// it makes, starts again and deletes the VM and the containers of each, in
// place of a cluster's kubelet, containerd and Sandbox controller (ADR 0265
// item 4).
package keeper

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/agent-sandbox/api/v1beta1"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/host/internal/onehost/admission"
	"github.com/garamsh/mica/host/internal/onehost/store"
	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
)

// VMs makes and ends the VMs and containers, as *node.Shim does.
type VMs interface {
	CreateVM(ctx context.Context, vm node.PodVM) error
	DeleteVM(ctx context.Context, vm node.PodVM) error
	CreateContainer(ctx context.Context, sandboxID, id string, run node.ContainerRun) error
	Standing(id string) (node.Standing, bool)
	StandingOf(sandboxID string) map[string]node.Standing
	StartAgain(ctx context.Context, id string) error
	StopVM(ctx context.Context, id string) error
	SuspendVM(ctx context.Context, id string) error
	ResumeVM(ctx context.Context, id string) error
	Start(ctx context.Context, req *v1alpha1.StartRequest) (*v1alpha1.StartResponse, error)
	Kill(ctx context.Context, req *v1alpha1.KillRequest) (*v1alpha1.KillResponse, error)
	Delete(ctx context.Context, req *v1alpha1.DeleteRequest) (*v1alpha1.DeleteResponse, error)
}

var _ VMs = (*node.Shim)(nil)

// Signatures answers the images of a Sandbox that the host's trust policy
// refuses, or an error when a registry did not say. It may take seconds.
type Signatures interface {
	Check(ctx context.Context, sandbox *v1beta1.Sandbox) ([]admission.Refusal, error)
}

// How long a computer is left alone when nothing of it changed, and while it
// is being deleted.
const (
	lookEvery   = time.Second
	deleteEvery = 100 * time.Millisecond
)

// Keeper keeps the computers of a Store, each apart from the others.
type Keeper struct {
	store      *store.Store
	vms        VMs
	signatures Signatures
	log        *slog.Logger
	now        func() time.Time
	nudged     chan struct{}

	mu   sync.Mutex
	kept map[types.UID]*computer
}

// New answers a Keeper, which does nothing until Run.
func New(held *store.Store, vms VMs, signatures Signatures, log *slog.Logger) *Keeper {
	return &Keeper{store: held, vms: vms, signatures: signatures, log: log, now: time.Now, nudged: make(chan struct{}, 1), kept: map[types.UID]*computer{}}
}

// Nudge has every computer looked at now, after a change of the Store.
func (k *Keeper) Nudge() {
	select {
	case k.nudged <- struct{}{}:
	default:
	}
}

// Run keeps the computers until ctx ends, and then returns once what it was
// doing has: the computers run on, and a Keeper started again takes them up.
func (k *Keeper) Run(ctx context.Context) {
	var loops sync.WaitGroup
	defer loops.Wait()
	for {
		for _, sandbox := range k.store.List("") {
			c, fresh := k.computer(ctx, sandbox)
			if !sandbox.DeletionTimestamp.IsZero() {
				c.stopMaking()
			}
			if fresh {
				loops.Go(func() {
					c.keep(ctx)
					k.forget(c)
				})
			}
			c.nudge()
		}
		select {
		case <-ctx.Done():
			return
		case <-k.nudged:
		}
	}
}

// computer answers the computer of the Sandbox, and whether it is one the
// Keeper did not have.
func (k *Keeper) computer(ctx context.Context, sandbox *v1beta1.Sandbox) (c *computer, fresh bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if c, ok := k.kept[sandbox.UID]; ok {
		return c, false
	}
	making, stop := context.WithCancel(ctx)
	c = &computer{
		Keeper: k, ref: nodeapi.Sandbox{Namespace: sandbox.Namespace, Name: sandbox.Name}, uid: sandbox.UID,
		making: making, stopMaking: stop, nudged: make(chan struct{}, 1), paces: map[string]*pace{}, told: map[string]bool{},
	}
	k.kept[sandbox.UID] = c
	return c, true
}

func (k *Keeper) forget(c *computer) {
	k.mu.Lock()
	defer k.mu.Unlock()
	c.stopMaking()
	delete(k.kept, c.uid)
}

// The waits between two tries of one thing: each twice the one before it, and
// from the start again after a try that lasted.
const (
	firstWait  = time.Second
	longestTry = 5 * time.Minute
	lasted     = 2 * longestTry
)

// pace holds a thing that fails, or ends soon after it starts, from being
// tried without a rest.
type pace struct {
	tries      int
	last, next time.Time
	// problem is what the last try met, in the form it is added to a message.
	problem string
}

func (p *pace) due(now time.Time) bool { return !now.Before(p.next) }

// tried counts a try at now.
func (p *pace) tried(now time.Time) {
	if now.Sub(p.last) >= lasted {
		p.tries = 0
	}
	wait := longestTry
	if p.tries < 9 {
		wait = min(firstWait<<p.tries, longestTry)
	}
	p.tries++
	p.last, p.next = now, now.Add(wait)
}
