package session

import (
	"context"
	"errors"
	"time"

	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
)

const (
	asleep = computerv1alpha1.Power_POWER_ASLEEP
	awake  = computerv1alpha1.Power_POWER_RUNNING
	// wakeTimeout bounds what an Acquire waits for a computer that sleeps to run.
	wakeTimeout = 30 * time.Second
)

// Sleep says that the computer sleeps from now on: until Wake nothing is asked of its guest, and what
// the guest still says is not taken. It is called before the guest stops running, so that what is known
// of the processes is what the guest has when it wakes.
func (c *Computer) Sleep() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sleep()
}

// Depart is Sleep for a computer that goes on from a snapshot which is about to be taken, while the
// guest it is taken of runs until something else ends it. What a halt or a lease ends is ended in that
// guest too, which is not taken as its end: the guest that goes on is asked at its wake.
func (c *Computer) Depart() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sleep()
	c.departed = true
	for _, p := range c.procs {
		if p.stopping && p.started && !p.gone {
			c.endDeparted(p)
		}
	}
}

// endDeparted ends the group in the guest that the computer departs from, once for each process. The
// caller holds c.mu.
func (c *Computer) endDeparted(p *process) {
	if p.departed {
		return
	}
	p.departed = true
	go func() {
		if c.tellDeparted(p, sigTerm) {
			time.AfterFunc(killGrace, func() { c.tellDeparted(p, sigKill) })
		}
	}()
}

// tellDeparted sends the signal until it was delivered, and answers false when there is nothing left to
// send one to, or the computer woke.
func (c *Computer) tellDeparted(p *process, signal int32) bool {
	for {
		c.mu.Lock()
		over := !p.departed || c.ctx.Err() != nil
		c.mu.Unlock()
		if over {
			return false
		}
		err := c.signal(c.guest, p, signal)
		if err == nil || errors.Is(err, ErrNoProcess) {
			return err == nil
		}
		time.Sleep(retry)
	}
}

// sleep is Sleep. The caller holds c.mu.
func (c *Computer) sleep() {
	if c.power == asleep {
		return
	}
	c.power, c.roused, c.woken = asleep, make(chan struct{}), make(chan struct{})
	c.tellState()
}

// Wake says that the guest runs again. What was stopped while it slept is sent SIGTERM before anything
// else is asked of it (CC-27), which Wake waits for, though no longer than signalTimeout. The caller
// lets no other call at the guest meanwhile. Of two calls at once the later one waits for nothing.
func (c *Computer) Wake() {
	c.mu.Lock()
	if c.power != asleep || closed(c.roused) {
		c.mu.Unlock()
		return
	}
	close(c.roused)
	woken := c.woken
	var told []<-chan struct{}
	for _, p := range c.procs {
		if p.stopping && p.started {
			told = append(told, p.told)
		}
	}
	c.mu.Unlock()

	late := time.After(signalTimeout)
	for _, t := range told {
		select {
		case <-t:
			continue
		case <-c.ctx.Done():
		case <-late:
			c.log.Error("a computer that woke did not take the signal to a process that was stopped while it slept, which is sent again")
		}
		break
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.power, c.departed = awake, false
	for _, p := range c.procs {
		p.departed = false
	}
	c.generation++
	close(woken)
	c.tellState()
}

// wakeUp wakes the computer for ctx.
func (c *Computer) wakeUp(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, wakeTimeout)
	defer cancel()
	return c.wake(ctx)
}

func closed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// sleeps answers whether the guest does not run, as far as is known.
func (c *Computer) sleeps() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !closed(c.roused)
}

// whenRoused waits until the guest runs, and answers false once the computer is closed.
func (c *Computer) whenRoused() bool {
	c.mu.Lock()
	roused := c.roused
	c.mu.Unlock()
	select {
	case <-roused:
		return c.ctx.Err() == nil
	case <-c.ctx.Done():
		return false
	}
}

// again waits until what failed with err is to be tried again, or ctx ended: until the computer woke
// where it sleeps, and for the time of a retry otherwise.
func (c *Computer) again(ctx context.Context, err error) {
	c.mu.Lock()
	woken, sleeps := c.woken, c.power == asleep
	c.mu.Unlock()
	if errors.Is(err, ErrAsleep) && sleeps {
		select {
		case <-woken:
		case <-ctx.Done():
		}
		return
	}
	select {
	case <-time.After(retry):
	case <-ctx.Done():
	}
}

// whileAwake is the Processes of a computer while it is awake. While it sleeps they answer ErrAsleep,
// also to a read of output that was under way.
type whileAwake struct {
	Processes
	c *Computer
}

func (w whileAwake) asleep() error {
	w.c.mu.Lock()
	defer w.c.mu.Unlock()
	if w.c.power == asleep {
		return ErrAsleep
	}
	return nil
}

// Start implements Processes.
func (w whileAwake) Start(ctx context.Context, ref ProcessRef, spec *computerv1alpha1.StartProcess) error {
	if err := w.asleep(); err != nil {
		return err
	}
	return w.Processes.Start(ctx, ref, spec)
}

// Signal implements Processes.
func (w whileAwake) Signal(ctx context.Context, ref ProcessRef, signal int32) error {
	if err := w.asleep(); err != nil {
		return err
	}
	err := w.Processes.Signal(ctx, ref, signal)
	// It may have reached a guest that a snapshot was taken of before, which goes on without it.
	if asleep := w.asleep(); asleep != nil {
		return asleep
	}
	return err
}

// WriteInput implements Processes.
func (w whileAwake) WriteInput(ctx context.Context, ref ProcessRef, offset uint64, data []byte, end bool) (uint64, error) {
	if err := w.asleep(); err != nil {
		return offset, err
	}
	return w.Processes.WriteInput(ctx, ref, offset, data, end)
}

// InputTaken implements Processes.
func (w whileAwake) InputTaken(ctx context.Context, ref ProcessRef) (uint64, bool, error) {
	if err := w.asleep(); err != nil {
		return 0, false, err
	}
	return w.Processes.InputTaken(ctx, ref)
}

// Output implements Processes.
func (w whileAwake) Output(ctx context.Context, ref ProcessRef, from uint64, fn func(uint64, computerv1alpha1.Output, []byte) error) (*computerv1alpha1.ProcessEnd, error) {
	if err := w.asleep(); err != nil {
		return nil, err
	}
	end, err := w.Processes.Output(ctx, ref, from, func(offset uint64, output computerv1alpha1.Output, data []byte) error {
		if err := w.asleep(); err != nil {
			return err
		}
		return fn(offset, output, data)
	})
	if asleep := w.asleep(); asleep != nil {
		return nil, asleep
	}
	return end, err
}
