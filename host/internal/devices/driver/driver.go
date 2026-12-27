// Package driver is the host's end of one device's driver in a guest: the two connections, the
// device's epoch, and every action's one end (docs/architecture/device-driver.md §Connections, §Stop).
// It runs in the process that reads the guest. What the driver sends is taken for a hostile one's: it
// is checked against the contract and against what the host asked, and whatever breaks either ends
// the connection to the driver.
package driver

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	microphonev1alpha1 "github.com/garamsh/mica/lib/computerapi/microphone/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

const (
	// stopTime is how long a driver may take to become neutral before it counts as ended (DC-6).
	stopTime = time.Second
	// sendTime is how long a driver may leave what was sent to it unread.
	sendTime = 5 * time.Second
	// maxQueued bounds the bytes that wait to be sent, and maxQueuedSound those with sound among them,
	// which a client sends as fast as it likes.
	maxQueued      = 8 << 20
	maxQueuedSound = 4 << 20
	// maxRunning bounds the actions that have not ended.
	maxRunning = 1024
)

var (
	// ErrProtocol is a driver that broke the contract.
	ErrProtocol = errors.New("the driver broke the contract")
	// ErrFault is a driver that says it cannot serve the device.
	ErrFault = errors.New("the driver cannot serve the device")
	// ErrEnded is a call on a link that ended.
	ErrEnded = errors.New("the connection to the driver ended")
	// ErrNeutral is an action for a device that is being stopped, or that let everything go by itself
	// and was not stopped since.
	ErrNeutral = errors.New("the device is neutral until it was stopped")
	// ErrBusy is more actions or sound than the driver takes.
	ErrBusy = errors.New("the driver has too much to do")
)

// Listener is told what the driver sent, once it was checked, one call at a time and in order. It must
// not call Close or Stop of the Link.
type Listener interface {
	Progressed(id uint64, applied *driverv1alpha1.Applied)
	// Ended is the one end of an action Perform took. The outcome is OUTCOME_UNSPECIFIED when the
	// link ended before the driver said it: what was done of the action is uncertain.
	Ended(*driverv1alpha1.ActionEnd)
	WentNeutral()
	// Observed is an event of a watch. The slot of a frame is the host's until Release.
	Observed(*driverv1alpha1.DriverEvent)
}

// Config is what a device is opened with.
type Config struct {
	// Kind is the device and its version, such as "monitor/v1alpha1".
	Kind string
	// Settings is a JSON object.
	Settings string
	// Memory is a monitor's.
	Memory   *Memory
	Listener Listener
}

// Link is the open connections to a driver.
type Link struct {
	cfg           Config
	actions, stop *wire.Conn
	raw           net.Conn
	ready         *driverv1alpha1.Ready
	silence       time.Duration

	stops   sync.Mutex
	answers chan uint64
	over    chan struct{}
	done    chan struct{}

	mu       sync.Mutex
	check    checker
	err      error
	epoch    uint64
	stopping bool
	held     bool
	queue    []*driverv1alpha1.HostMessage
	queued   int
	wake     chan struct{}
	// idle is closed when no action is left that a stop waits for.
	idle chan struct{}
}

// Open opens the device over two new connections to its driver, which are the Link's from now on, and
// answers once the driver is ready or cannot be. After an error neither connection is open.
func Open(ctx context.Context, actions, stop net.Conn, cfg Config) (_ *Link, err error) {
	l := &Link{
		cfg: cfg, actions: wire.NewConn(actions, wire.MaxDriver), stop: wire.NewConn(stop, wire.MaxDriver), raw: actions,
		answers: make(chan uint64, 1), over: make(chan struct{}), done: make(chan struct{}), wake: make(chan struct{}, 1),
		epoch: 1, check: newChecker(cfg.Kind, cfg.Memory),
	}
	ended := context.AfterFunc(ctx, l.hangUp)
	defer func() {
		if !ended() && err == nil {
			err = ctx.Err()
		}
		if err != nil {
			l.hangUp()
			err = errors.Join(err, ctx.Err())
		}
	}()

	var number [8]byte
	rand.Read(number[:])
	pair := binary.BigEndian.Uint64(number[:]) | 1
	open := &driverv1alpha1.Open{Settings: cfg.Settings, Epoch: l.epoch, Memory: cfg.Memory.message()}
	for _, m := range []struct {
		to *wire.Conn
		m  proto.Message
	}{
		{l.actions, &driverv1alpha1.Preamble{Kind: cfg.Kind, Channel: driverv1alpha1.Channel_CHANNEL_ACTIONS, Pair: pair}},
		{l.stop, &driverv1alpha1.Preamble{Kind: cfg.Kind, Channel: driverv1alpha1.Channel_CHANNEL_STOP, Pair: pair}},
		{l.actions, &driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Open{Open: open}}},
	} {
		if err := m.to.Send(m.m); err != nil {
			return nil, fmt.Errorf("open the device: %w", err)
		}
	}
	first := &driverv1alpha1.DriverMessage{}
	if err := receive(l.actions, first); err != nil {
		return nil, fmt.Errorf("open the device: %w", err)
	}
	if f := first.GetFault(); f != nil {
		return nil, fmt.Errorf("%w: %q", ErrFault, short(f.GetDetail()))
	}
	if l.ready = first.GetReady(); l.ready == nil {
		return nil, fmt.Errorf("%w: its first message is neither Ready nor Fault", ErrProtocol)
	}
	if l.silence, err = l.check.ready(l.ready); err != nil {
		return nil, err
	}
	go l.receive()
	go l.receiveStops()
	go l.send()
	if l.silence > 0 {
		go l.keepAlive()
	}
	return l, nil
}

// receive reads a message. The drivers' connections carry no descriptor, so one that comes is closed.
func receive(c *wire.Conn, m proto.Message) error {
	files, err := c.Receive(m)
	for _, f := range files {
		_ = f.Close()
	}
	if errors.Is(err, wire.ErrProtocol) {
		return fmt.Errorf("%w: %w", ErrProtocol, err)
	}
	return err
}

// Ready is what the device offers.
func (l *Link) Ready() *driverv1alpha1.Ready { return l.ready }

// Done is closed once the link ended and the Listener was told everything.
func (l *Link) Done() <-chan struct{} { return l.done }

// Err says after Done why the link ended.
func (l *Link) Err() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.err
}

// Close ends the link, and returns once the Listener was told everything.
func (l *Link) Close() {
	l.fail(net.ErrClosed)
	<-l.done
}

func (l *Link) fail(err error) {
	l.mu.Lock()
	first := l.err == nil
	if first {
		l.err = err
		close(l.over)
	}
	l.mu.Unlock()
	if first {
		l.hangUp()
	}
}

func (l *Link) hangUp() {
	_ = l.actions.Close()
	_ = l.stop.Close()
}

// Perform gives the driver an action and does not wait for it. The id is higher than every one before
// it. The link gives the action its epoch.
func (l *Link) Perform(p *driverv1alpha1.Perform, validFor time.Duration) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case l.err != nil:
		return ErrEnded
	case l.stopping || l.check.neutral:
		return ErrNeutral
	case len(l.check.running) >= maxRunning:
		return ErrBusy
	}
	if err := l.check.perform(p); err != nil {
		return err
	}
	p.Epoch, p.ValidFor = l.epoch, durationpb.New(validFor)
	l.enqueue(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Perform{Perform: p}})
	return nil
}

// Cancel asks that an action stop.
func (l *Link) Cancel(id uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, running := l.check.running[id]; running && l.err == nil {
		l.enqueue(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Cancel{Cancel: &driverv1alpha1.Cancel{Id: id}}})
	}
}

// Sound gives samples to a Speak. Those of one that ended are left out.
func (l *Link) Sound(id uint64, sound *microphonev1alpha1.Sound) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil {
		return ErrEnded
	}
	if _, running := l.check.running[id]; !running {
		return nil
	}
	if l.queued+len(sound.GetSamples()) > maxQueuedSound {
		return ErrBusy
	}
	l.enqueue(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_MicrophoneSound{MicrophoneSound: &driverv1alpha1.MicrophoneSound{Id: id, Sound: sound}}})
	return nil
}

// Watch turns what the device observes on, or with Off off.
func (l *Link) Watch(w *driverv1alpha1.Watch) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil {
		return ErrEnded
	}
	if err := l.check.watch(w); err != nil {
		return err
	}
	l.enqueue(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Watch{Watch: w}})
	return nil
}

// SendWhole asks for a whole frame or tree.
func (l *Link) SendWhole() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil {
		return ErrEnded
	}
	l.check.asked++
	l.enqueue(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_SendWhole{SendWhole: &driverv1alpha1.SendWhole{Id: l.check.asked}}})
	return nil
}

// Release gives a slot of a frame back to the driver. One the driver has already does nothing.
func (l *Link) Release(slot uint32) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.check.slots[slot] && l.err == nil {
		l.release(slot)
	}
}

func (l *Link) release(slot uint32) {
	delete(l.check.slots, slot)
	l.enqueue(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_ReleaseSlot{ReleaseSlot: &driverv1alpha1.ReleaseSlot{Slot: slot}}})
}

// Hold says whether a client controls the device. While one does the driver is told that the host is
// alive (DC-8).
func (l *Link) Hold(held bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.held = held
}

func (l *Link) keepAlive() {
	// More than the three times in the span the contract asks for.
	for tick := time.NewTicker(l.silence / 5); ; {
		select {
		case <-tick.C:
		case <-l.over:
			tick.Stop()
			return
		}
		l.mu.Lock()
		if l.held && l.err == nil {
			l.enqueue(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_KeepAlive{KeepAlive: &driverv1alpha1.KeepAlive{}}})
		}
		l.mu.Unlock()
	}
}

// Stop makes the device neutral. It returns once every action before it has ended; those that come
// meanwhile are refused. A driver that takes longer than a second is taken as ended, and Stop answers
// ErrEnded.
func (l *Link) Stop() error {
	l.stops.Lock()
	defer l.stops.Unlock()
	late := time.NewTimer(stopTime)
	defer late.Stop()

	l.mu.Lock()
	if l.err != nil {
		l.mu.Unlock()
		return ErrEnded
	}
	l.epoch++
	l.stopping = true
	epoch, idle := l.epoch, make(chan struct{})
	l.idle = idle
	l.settle()
	l.mu.Unlock()

	sent := make(chan error, 1)
	go func() { sent <- l.stop.Send(&driverv1alpha1.StopRequest{Epoch: epoch}) }()
	// The ends come on the other connection, with no order between the two.
	for answers, idles := (<-chan uint64)(l.answers), (<-chan struct{})(idle); answers != nil || idles != nil; {
		select {
		case err := <-sent:
			if err != nil {
				l.fail(fmt.Errorf("stop the device: %w", err))
			}
			sent = nil
		case got := <-answers:
			if got != epoch {
				l.fail(fmt.Errorf("%w: it answered the stop of epoch %d with %d", ErrProtocol, epoch, got))
			}
			answers = nil
		case <-idles:
			idles = nil
		case <-late.C:
			l.fail(fmt.Errorf("the driver did not become neutral within %v", stopTime))
		case <-l.over:
			return ErrEnded
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil {
		return ErrEnded
	}
	l.stopping, l.check.neutral = false, false
	return nil
}

// settle tells a stop that no action is left. l.mu is held.
func (l *Link) settle() {
	if l.idle != nil && len(l.check.running) == 0 {
		close(l.idle)
		l.idle = nil
	}
}

func (l *Link) receiveStops() {
	for {
		a := &driverv1alpha1.StopAnswer{}
		if err := receive(l.stop, a); err != nil {
			l.fail(fmt.Errorf("the stop connection: %w", err))
			return
		}
		select {
		case l.answers <- a.GetEpoch():
		default:
			l.fail(fmt.Errorf("%w: it answered a stop nobody asked for", ErrProtocol))
			return
		}
	}
}

func (l *Link) receive() {
	defer close(l.done)
	for {
		m := &driverv1alpha1.DriverMessage{}
		err := receive(l.actions, m)
		if err != nil {
			l.fail(fmt.Errorf("the actions connection: %w", err))
			break
		}
		if err := l.take(m); err != nil {
			l.fail(err)
			break
		}
	}
	l.mu.Lock()
	left := l.check.left()
	l.mu.Unlock()
	for _, id := range left {
		l.cfg.Listener.Ended(&driverv1alpha1.ActionEnd{Id: id, Detail: "the driver ended"})
	}
}

// take checks a message and tells the Listener.
func (l *Link) take(m *driverv1alpha1.DriverMessage) error {
	l.mu.Lock()
	if l.err != nil {
		l.mu.Unlock()
		return l.err
	}
	tell, err := l.check.message(m)
	if frame := m.GetEvent().GetFrame(); err == nil && !tell && frame != nil {
		l.release(frame.GetSlot().GetSlot())
	}
	l.mu.Unlock()
	if err != nil || !tell {
		return err
	}
	switch m := m.GetMessage().(type) {
	case *driverv1alpha1.DriverMessage_Event:
		l.cfg.Listener.Observed(m.Event)
	case *driverv1alpha1.DriverMessage_ActionProgress:
		l.cfg.Listener.Progressed(m.ActionProgress.GetId(), m.ActionProgress.GetApplied())
	case *driverv1alpha1.DriverMessage_ActionEnd:
		l.cfg.Listener.Ended(m.ActionEnd)
		// Only now, so a stop returns after the Listener knows of every end.
		l.mu.Lock()
		delete(l.check.running, m.ActionEnd.GetId())
		l.settle()
		l.mu.Unlock()
	case *driverv1alpha1.DriverMessage_WentNeutral:
		l.cfg.Listener.WentNeutral()
	}
	return nil
}

// enqueue leaves a message to be sent. l.mu is held.
func (l *Link) enqueue(m *driverv1alpha1.HostMessage) {
	l.queue = append(l.queue, m)
	l.queued += proto.Size(m)
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

func (l *Link) send() {
	for {
		l.mu.Lock()
		queue, queued := l.queue, l.queued
		l.queue = nil
		l.mu.Unlock()
		if queued > maxQueued {
			l.fail(errors.New("the driver does not read what it is sent"))
			return
		}
		for _, m := range queue {
			// An error is that of a connection that ended, which the send says too.
			_ = l.raw.SetWriteDeadline(time.Now().Add(sendTime))
			if err := l.actions.Send(m); err != nil {
				l.fail(fmt.Errorf("send to the driver: %w", err))
				return
			}
			l.mu.Lock()
			l.queued -= proto.Size(m)
			l.mu.Unlock()
		}
		if len(queue) > 0 {
			continue
		}
		select {
		case <-l.wake:
		case <-l.over:
			return
		}
	}
}
