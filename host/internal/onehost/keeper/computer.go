package keeper

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/agent-sandbox/api/v1beta1"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/host/internal/onehost/store"
	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
)

const (
	sigKill = 9
	sigTerm = 15
	// defaultGrace is a Pod's terminationGracePeriodSeconds where it sets none.
	defaultGrace = 30 * time.Second
)

// computer is one Sandbox's VM and containers as the Keeper keeps them. The
// VM's id is the Sandbox's uid.
type computer struct {
	*Keeper
	ref nodeapi.Sandbox
	uid types.UID
	// making is the context of every step but those of a delete, which ends
	// them: a computer is deleted while its image is still pulled.
	making     context.Context
	stopMaking context.CancelFunc
	nudged     chan struct{}

	// paces are by what is tried: a container by its name, the VM by none.
	paces map[string]*pace
	// told holds the containers told to end, and said what was last logged.
	told map[string]bool
	said string

	// trusted says the trust policy allowed the images for the VM that runs,
	// and refused that it refused them when it was last asked.
	trusted, refused bool
}

func (c *computer) id() string { return string(c.uid) }

func (c *computer) nudge() {
	select {
	case c.nudged <- struct{}{}:
	default:
	}
}

// keep brings the computer to its Sandbox again and again until ctx ends or
// the Sandbox is gone.
func (c *computer) keep(ctx context.Context) {
	for ctx.Err() == nil {
		sandbox, err := c.store.Get(c.ref)
		if err != nil || sandbox.UID != c.uid {
			return
		}
		wait := lookEvery
		if !sandbox.DeletionTimestamp.IsZero() {
			if c.end(ctx, sandbox) {
				return
			}
			wait = deleteEvery
		} else {
			at := c.bring(c.making, sandbox)
			c.report(ctx, at)
			if at.again {
				continue
			}
		}
		select {
		case <-ctx.Done():
		case <-c.nudged:
		case <-time.After(wait):
		}
	}
}

// standing is how far the computer is from what its Sandbox says.
type standing struct {
	// again says something was done, so there may be more to do at once.
	again bool
	// ready says every container runs, and finished is the reason every one
	// has ended for good, empty while that is not so.
	ready    bool
	finished string
	message  string
	// suspended says that the computer holds no memory because its Sandbox
	// says so.
	suspended bool
	// stuck says message holds what came in the way.
	stuck bool
}

// try does one thing unless it was tried too shortly ago. message says what is
// done and why, and stands with what came in its way until it is done.
func (c *computer) try(what, message string, do func() error) standing {
	p := c.paces[what]
	if p == nil {
		p = &pace{}
		c.paces[what] = p
	}
	if p.due(c.now()) {
		p.problem = ""
		p.tried(c.now())
		err := do()
		if err == nil {
			return standing{again: true, message: message}
		}
		p.problem = ": " + status.Convert(err).Message()
	}
	return standing{message: message + p.problem, stuck: p.problem != ""}
}

// turn is try for what the Sandbox's operatingMode asks, which rests only after
// it failed: a computer may be suspended and woken as often as is asked.
func (c *computer) turn(what, message string, do func() error) standing {
	stands := c.try(what, message, do)
	if stands.again {
		delete(c.paces, what)
	}
	return stands
}

// vm names the computer's VM.
func (c *computer) vm(sandbox *v1beta1.Sandbox) node.PodVM {
	vm := node.PodVM{ID: c.id(), Namespace: c.ref.Namespace, Name: c.ref.Name, UID: c.id()}
	if class := sandbox.Spec.PodTemplate.Spec.RuntimeClassName; class != nil {
		vm.Handler = *class
	}
	return vm
}

// signaturesRead names the try of allow for a VM that runs already. It is no
// container's name.
const signaturesRead = "the signatures"

// allow asks the trust policy for the images of the computer, and answers an
// error that names each it refuses, or says that a registry did not answer or
// has the image no more.
func (c *computer) allow(ctx context.Context, sandbox *v1beta1.Sandbox) error {
	c.trusted, c.refused = false, false
	refusals, err := c.signatures.Check(ctx, sandbox)
	if err != nil {
		return err
	}
	c.trusted, c.refused = len(refusals) == 0, len(refusals) > 0
	if c.refused {
		return fmt.Errorf("the trust policy refuses it: %w", &store.RefusedError{Refusals: refusals})
	}
	return nil
}

// bring takes the computer one step towards its Sandbox: its VM first, which
// the trust policy allows before each of its starts, then its containers. A VM
// that an earlier mica-host left running is stopped on its disk where the
// policy refuses it, and runs on while a registry does not say what signed it.
func (c *computer) bring(ctx context.Context, sandbox *v1beta1.Sandbox) standing {
	run := func(message string, do func() error) standing {
		return c.try("", message, func() error {
			if err := c.allow(ctx, sandbox); err != nil {
				return err
			}
			return do()
		})
	}
	at, held := c.vms.Standing(c.id())
	if sandbox.Spec.OperatingMode == v1beta1.SandboxOperatingModeSuspended {
		return c.suspend(ctx, at, held)
	}
	switch {
	case (at.Held || at.Asleep != "") && at.Phase == node.PhaseRunning:
		// One asleep and not held is one whose wake mica-host's end cut short:
		// nothing else of one host puts a VM to sleep.
		return c.turn("resume", "the VM is woken", func() error {
			if err := c.allow(ctx, sandbox); err != nil {
				return err
			}
			return c.vms.ResumeVM(ctx, c.id())
		})
	case !held:
		return run("the VM is made", func() error {
			if err := c.vms.CreateVM(ctx, c.vm(sandbox)); err != nil {
				return err
			}
			return c.startVM(ctx)
		})
	case at.Phase == node.PhaseCreated:
		return run("the VM is started", func() error { return c.startVM(ctx) })
	case at.Phase == node.PhaseEnded:
		return run("the VM ended and is started again on its disk", func() error { return c.vms.StartAgain(ctx, c.id()) })
	case c.trusted:
		return c.bringParts(ctx, sandbox)
	}
	asked := c.try(signaturesRead, "the signatures of the images are read", func() error {
		err := c.allow(ctx, sandbox)
		if c.refused {
			return errors.Join(err, c.vms.StopVM(ctx, c.id()))
		}
		return err
	})
	if c.refused {
		return asked
	}
	stands := c.bringParts(ctx, sandbox)
	if asked.stuck && stands.message == "" {
		stands.message, stands.stuck = asked.message, true
	}
	return stands
}

// suspend puts the VM to sleep on the disk, where no call wakes it, and starts
// nothing. One that does not go to the disk stays asleep in memory, and is
// tried again.
func (c *computer) suspend(ctx context.Context, at node.Standing, held bool) standing {
	if !held || at.Phase != node.PhaseRunning {
		return standing{suspended: true, message: "the computer is suspended, and its VM does not run"}
	}
	if at.Held && at.Asleep == node.ReasonNodeSnapshot {
		return standing{suspended: true, message: "the computer is suspended, and its VM sleeps on the disk"}
	}
	stands := c.turn("suspend", "the VM is put to sleep on the disk", func() error { return c.vms.SuspendVM(ctx, c.id()) })
	now, _ := c.vms.Standing(c.id())
	stands.suspended = now.Held && now.Asleep == node.ReasonNodeSnapshot
	return stands
}

// bringParts takes the containers one step: each init container in turn, then
// the others.
func (c *computer) bringParts(ctx context.Context, sandbox *v1beta1.Sandbox) standing {
	parts := c.parts(sandbox)
	for i, p := range parts {
		if p.regular {
			return c.bringRegular(ctx, parts[i:])
		}
		if p.record.Done {
			continue
		}
		reached, at := c.bringPart(ctx, p)
		switch {
		case reached == partComing:
			return at
		case reached == partRuns && p.policy == corev1.RestartPolicyAlways:
		case reached == partRuns:
			return standing{message: "the init container " + p.ctr.Name + " runs"}
		case p.held.Status != 0:
			return standing{finished: v1beta1.SandboxReasonPodFailed, message: p.ended()}
		default:
			p.record.Done = true
			return c.try(p.ctr.Name+" done", p.ended(), func() error { return c.store.SetContainer(c.ref, c.uid, p.ctr.Name, p.record) })
		}
	}
	return standing{}
}

// bringRegular takes each of the containers that run beside each other a step.
func (c *computer) bringRegular(ctx context.Context, parts []part) standing {
	sum := standing{ready: true, finished: v1beta1.SandboxReasonPodSucceeded}
	var said []string
	for _, p := range parts {
		reached, at := c.bringPart(ctx, p)
		if at.message != "" {
			said = append(said, at.message)
		}
		sum.again, sum.stuck = sum.again || at.again, sum.stuck || at.stuck
		sum.ready = sum.ready && reached == partRuns
		switch {
		case reached != partEnded:
			sum.finished = ""
		case p.held.Status != 0 && sum.finished != "":
			sum.finished = v1beta1.SandboxReasonPodFailed
		}
	}
	sum.message = strings.Join(said, "; ")
	return sum
}

// startVM starts the VM that was made. One that does not start is taken away
// whole, since nothing has run in it, and made anew by the next try.
func (c *computer) startVM(ctx context.Context) error {
	_, err := c.vms.Start(ctx, &v1alpha1.StartRequest{ContainerId: c.id()})
	if err == nil || ctx.Err() != nil {
		return err
	}
	return errors.Join(err, c.unmake(ctx, c.id()))
}

// unmake takes away what was made and never ran.
func (c *computer) unmake(ctx context.Context, id string) error {
	if err := c.kill(ctx, id, sigKill); err != nil {
		return err
	}
	_, err := c.vms.Delete(ctx, &v1alpha1.DeleteRequest{ContainerId: id})
	return err
}

// part is one container of the Pod template with what is known of it.
type part struct {
	sandbox *v1beta1.Sandbox
	ctr     corev1.Container
	// slot is its place in the Pod, which its id holds.
	slot string
	// regular says it is no init container, and policy when it is started
	// again. An init container with the policy Always is a sidecar.
	regular bool
	policy  corev1.RestartPolicy
	record  store.Container
	// held is the container of this part the VM has, by heldID, which is
	// empty for none.
	held   node.Standing
	heldID string
}

func (p part) ended() string {
	return fmt.Sprintf("the container %s ended with status %d", p.ctr.Name, p.held.Status)
}

// parts answers the containers of the Pod template in the order they start.
func (c *computer) parts(sandbox *v1beta1.Sandbox) []part {
	pod, records, held := sandbox.Spec.PodTemplate.Spec, c.store.Containers(c.ref, c.uid), c.vms.StandingOf(c.id())
	var parts []part
	add := func(ctr corev1.Container, slot string, regular bool, policy corev1.RestartPolicy) {
		p := part{sandbox: sandbox, ctr: ctr, slot: slot, regular: regular, policy: policy, record: records[ctr.Name]}
		for id, at := range held {
			if at.Name == ctr.Name {
				p.held, p.heldID = at, id
			}
		}
		parts = append(parts, p)
	}
	for i, ctr := range pod.InitContainers {
		policy := corev1.RestartPolicyOnFailure
		switch {
		case ctr.RestartPolicy != nil:
			policy = corev1.RestartPolicyAlways
		case pod.RestartPolicy == corev1.RestartPolicyNever:
			policy = corev1.RestartPolicyNever
		}
		add(ctr, fmt.Sprintf("i%d", i), false, policy)
	}
	for i, ctr := range pod.Containers {
		policy := pod.RestartPolicy
		if policy == "" {
			policy = corev1.RestartPolicyAlways
		}
		add(ctr, fmt.Sprintf("c%d", i), true, policy)
	}
	return parts
}

// reached is how far a container has come.
type reached int

const (
	partComing reached = iota
	partRuns
	// partEnded is one that is not started again.
	partEnded
)

// bringPart takes one container a step: it is made and started, started again
// on what it wrote where its VM's end cut it short, and made anew where it
// ended of itself and its policy says so.
func (c *computer) bringPart(ctx context.Context, p part) (reached, standing) {
	name, id := p.ctr.Name, c.containerID(p, p.record.Attempt)
	try := func(message string, do func() error) standing {
		if !c.trusted {
			return standing{message: message + " once the signatures of the images are read" + c.paces[signaturesRead].problem, stuck: true}
		}
		return c.try(name, message, do)
	}
	switch {
	case p.heldID != "" && p.heldID != id:
		// The one before it, whose place was recorded and not yet taken.
		return partComing, try("the container "+name+" is made anew", func() error { return c.replace(ctx, p, id) })
	case p.heldID == "":
		return partComing, try("the container "+name+" is made", func() error { return c.makePart(ctx, p, id) })
	case p.held.Phase == node.PhaseCreated:
		return partComing, try("the container "+name+" is started", func() error { return c.startPart(ctx, id) })
	case p.held.Phase == node.PhaseRunning:
		return partRuns, standing{}
	case p.held.WithVM:
		return partComing, try("the container "+name+" ended with its VM and is started again", func() error { return c.vms.StartAgain(ctx, id) })
	case p.policy == corev1.RestartPolicyNever, p.policy == corev1.RestartPolicyOnFailure && p.held.Status == 0:
		return partEnded, standing{message: p.ended()}
	}
	return partComing, try(p.ended()+" and is made anew", func() error {
		next := store.Container{Attempt: p.record.Attempt + 1}
		if err := c.store.SetContainer(c.ref, c.uid, name, next); err != nil {
			return err
		}
		return c.replace(ctx, p, c.containerID(p, next.Attempt))
	})
}

// containerID answers the id of the attempt of the container, which is its
// name in the VM too.
func (c *computer) containerID(p part, attempt int) string {
	return fmt.Sprintf("%s-%s-%d", c.uid, p.slot, attempt)
}

// replace deletes the container that ended and makes id in its place.
func (c *computer) replace(ctx context.Context, p part, id string) error {
	if _, err := c.vms.Delete(ctx, &v1alpha1.DeleteRequest{ContainerId: p.heldID}); err != nil {
		return err
	}
	return c.makePart(ctx, p, id)
}

func (c *computer) makePart(ctx context.Context, p part, id string) error {
	run, err := runOf(p.sandbox, p.ctr)
	if err != nil {
		return err
	}
	if err := c.vms.CreateContainer(ctx, c.id(), id, run); err != nil {
		return err
	}
	return c.startPart(ctx, id)
}

// startPart starts a container that was made. One its VM does not hold is
// forgotten, and made by the next try.
func (c *computer) startPart(ctx context.Context, id string) error {
	_, err := c.vms.Start(ctx, &v1alpha1.StartRequest{ContainerId: id})
	if status.Code(err) == codes.NotFound {
		return errors.Join(err, c.unmake(ctx, id))
	}
	return err
}

// end takes the computer one step towards its end, and answers true once
// nothing of it is left. Its containers are told to end and have the Pod's
// grace, the sidecars after the others; then the VM is stopped with what still
// runs in it, and its disk goes.
func (c *computer) end(ctx context.Context, sandbox *v1beta1.Sandbox) bool {
	if at, held := c.vms.Standing(c.id()); held && at.Phase == node.PhaseRunning {
		if at.Held {
			// Its containers sleep, and hear of no end.
			c.say(c.try("stop", "the VM is stopped", func() error { return c.kill(ctx, c.id(), sigKill) }))
			return false
		}
		grace := defaultGrace
		if s := sandbox.Spec.PodTemplate.Spec.TerminationGracePeriodSeconds; s != nil {
			grace = time.Duration(*s) * time.Second
		}
		left := c.running(sandbox)
		if len(left) == 0 || !c.now().Before(sandbox.DeletionTimestamp.Add(grace)) {
			c.say(c.try("stop", "the VM is stopped", func() error { return c.kill(ctx, c.id(), sigKill) }))
			return false
		}
		for _, id := range left {
			if !c.told[id] {
				at := c.try("tell "+id, "the container "+id+" is told to end", func() error { return c.kill(ctx, id, sigTerm) })
				c.told[id] = at.again
				c.say(at)
			}
		}
		return false
	}
	at := c.try("delete", "the computer is deleted", func() error { return c.drop(ctx, sandbox) })
	c.say(at)
	return at.again
}

// running answers the containers that run and are to end now: the sidecars
// only once no other does.
func (c *computer) running(sandbox *v1beta1.Sandbox) []string {
	var sidecars, others []string
	for _, p := range c.parts(sandbox) {
		switch {
		case p.held.Phase != node.PhaseRunning:
		case !p.regular && p.policy == corev1.RestartPolicyAlways:
			sidecars = append(sidecars, p.heldID)
		default:
			others = append(others, p.heldID)
		}
	}
	if len(others) > 0 {
		return others
	}
	return sidecars
}

// kill signals a container or the VM.
func (c *computer) kill(ctx context.Context, id string, signal uint32) error {
	_, err := c.vms.Kill(ctx, &v1alpha1.KillRequest{ContainerId: id, Signal: signal})
	return err
}

// drop deletes the containers, the VM and, last, the Sandbox, none of which
// runs.
func (c *computer) drop(ctx context.Context, sandbox *v1beta1.Sandbox) error {
	for id, at := range c.vms.StandingOf(c.id()) {
		if at.Phase == node.PhaseCreated {
			if err := c.kill(ctx, id, sigKill); err != nil {
				return err
			}
		}
		if _, err := c.vms.Delete(ctx, &v1alpha1.DeleteRequest{ContainerId: id}); err != nil {
			return err
		}
	}
	if at, held := c.vms.Standing(c.id()); held && at.Phase == node.PhaseCreated {
		if err := c.kill(ctx, c.id(), sigKill); err != nil {
			return err
		}
	}
	if err := c.vms.DeleteVM(ctx, c.vm(sandbox)); err != nil {
		return err
	}
	return c.store.Remove(c.ref, c.uid)
}

// say logs what stands in the computer's way, once for as long as it does.
func (c *computer) say(at standing) {
	if at.stuck && at.message != c.said {
		c.log.Warn("a computer waits", "namespace", c.ref.Namespace, "name", c.ref.Name, "waits", at.message)
	}
	c.said = at.message
}

// report writes how the computer stands in the Sandbox's conditions Ready,
// Finished and, while it is suspended, Suspended, as a cluster's controller
// does.
func (c *computer) report(ctx context.Context, at standing) {
	c.say(at)
	for {
		sandbox, err := c.store.Get(c.ref)
		if err != nil || sandbox.UID != c.uid {
			return
		}
		conditions := sandbox.DeepCopy().Status.Conditions
		ready := metav1.Condition{Type: string(v1beta1.SandboxConditionReady), Status: metav1.ConditionFalse, Reason: v1beta1.SandboxReasonDependenciesNotReady, Message: at.message}
		if at.ready {
			ready.Status, ready.Reason = metav1.ConditionTrue, v1beta1.SandboxReasonDependenciesReady
		}
		meta.RemoveStatusCondition(&conditions, string(v1beta1.SandboxConditionFinished))
		if at.finished != "" {
			ready.Reason = at.finished
			if was := meta.FindStatusCondition(sandbox.Status.Conditions, string(v1beta1.SandboxConditionFinished)); was != nil {
				conditions = append(conditions, *was)
			}
			meta.SetStatusCondition(&conditions, metav1.Condition{Type: string(v1beta1.SandboxConditionFinished), Status: metav1.ConditionTrue, Reason: at.finished, Message: at.message})
		}
		meta.RemoveStatusCondition(&conditions, string(v1beta1.SandboxConditionSuspended))
		if sandbox.Spec.OperatingMode == v1beta1.SandboxOperatingModeSuspended {
			ready.Reason = v1beta1.SandboxReasonSuspended
			suspended := metav1.Condition{Type: string(v1beta1.SandboxConditionSuspended), Status: metav1.ConditionFalse, Reason: v1beta1.SandboxReasonSuspendedPodTerminating, Message: at.message}
			if at.suspended {
				suspended.Status, suspended.Reason = metav1.ConditionTrue, v1beta1.SandboxReasonSuspendedPodTerminated
			}
			if was := meta.FindStatusCondition(sandbox.Status.Conditions, string(v1beta1.SandboxConditionSuspended)); was != nil {
				conditions = append(conditions, *was)
			}
			meta.SetStatusCondition(&conditions, suspended)
		}
		meta.SetStatusCondition(&conditions, ready)
		if equality.Semantic.DeepEqual(conditions, sandbox.Status.Conditions) {
			return
		}
		_, err = c.store.SetConditions(ctx, c.ref, sandbox.ResourceVersion, conditions)
		if !errors.Is(err, node.ErrSandboxConflict) {
			if err != nil {
				c.log.Warn("write how a computer stands", "namespace", c.ref.Namespace, "name", c.ref.Name, "error", err)
			}
			return
		}
	}
}
