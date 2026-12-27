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
	// openTime is how long Open waits for a driver when its context sets no end.
	openTime = 10 * time.Second
	// sendTime is how long a message may wait until the driver has read it, from when the host has it
	// to send.
	sendTime = 5 * time.Second
	// maxQueuedActions and maxQueuedSound bound the bytes that wait to be sent, above which a client's
	// actions and watches, and its sound, are refused. What is never refused adds little to them: the
	// return of each slot, a Cancel for each action that runs, one SendWhole and one KeepAlive.
	// A watch has more room than the actions, so that a burst of them ends no driver that reads.
	maxQueuedActions = 6 << 20
	maxQueuedWatches = 7 << 20
	maxQueuedSound   = 4 << 20
	// messageCost is what a message that waits is counted as besides its bytes: more than the memory a
	// small one takes.
	messageCost = 256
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
	// Ended is the one end of an action Perform took. The outcome is OUTCOME_UNSPECIFIED when what was
	// done of the action is uncertain: the link ended before the driver said it, or it is one the host
	// does not know.
	Ended(*driverv1alpha1.ActionEnd)
	WentNeutral()
	// Observed is an event of a watch. The slot of a frame is the host's until Release. When before is
	// not 0 the event shows the effect of every action with a lower ID that has ended, besides those it
	// names: there were more than it can name.
	Observed(e *driverv1alpha1.DriverEvent, before uint64)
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

	stops sync.Mutex
	// telling is held while the Listener is told, and taken before mu.
	telling sync.Mutex
	over    chan struct{}
	done    chan struct{}

	mu       sync.Mutex
	check    checker
	err      error
	stopping bool
	held     bool
	queue    []waiting
	// queued is what the messages that wait cost, with the one that is being sent.
	queued int
	// alive says that a KeepAlive waits.
	alive bool
	// whole is the SendWhole that waits, if one does and no Watch waits behind it.
	whole *driverv1alpha1.SendWhole
	wake  chan struct{}
	pace  pace
	lost  lost
	// hurry tells the wait for the pace that a stop came.
	hurry chan struct{}
	// returns are the slots that wait to go back, the next one at nextReturn, and returning says that a
	// timer waits for it.
	returns    []uint32
	nextReturn time.Time
	returning  bool
	// answered is closed when the driver answered the stop that waits, and idle when no action is left
	// that it waits for. Each is nil from then on.
	answered, idle chan struct{}
}

// waiting is a message to be sent, and when it has to have been read.
type waiting struct {
	m    *driverv1alpha1.HostMessage
	cost int
	due  time.Time
}

// Open opens the device over two new connections to its driver, which are the Link's from now on, and
// answers once the driver is ready or cannot be. After an error neither connection is open.
func Open(ctx context.Context, actions, stop net.Conn, cfg Config) (_ *Link, err error) {
	l := &Link{
		cfg: cfg, actions: wire.NewConn(actions, wire.MaxDriver), stop: wire.NewConn(stop, wire.MaxDriver), raw: actions,
		over: make(chan struct{}), done: make(chan struct{}), wake: make(chan struct{}, 1), hurry: make(chan struct{}, 1), pace: newPace(), check: newChecker(cfg.Kind, cfg.Memory),
	}
	if _, set := ctx.Deadline(); !set {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, openTime)
		defer cancel()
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
	open := &driverv1alpha1.Open{Settings: cfg.Settings, Epoch: l.check.epoch, Memory: cfg.Memory.message()}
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
	if _, err := receive(l.actions, first); err != nil {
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

// receive reads a message without the fields the host does not know, which it ignores (DC-16) and
// mica-node is not to pay for, and answers how long it was. The drivers' connections carry no
// descriptor, so one that comes is closed.
func receive(c *wire.Conn, m proto.Message) (size int, err error) {
	size, files, err := c.ReceiveKnown(m)
	for _, f := range files {
		_ = f.Close()
	}
	if errors.Is(err, wire.ErrProtocol) {
		err = fmt.Errorf("%w: %w", ErrProtocol, err)
	}
	return size, err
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
	defer l.mu.Unlock()
	l.end(err)
}

// end ends the link for the first reason it is given. l.mu is held.
func (l *Link) end(err error) {
	if l.err == nil {
		l.err = err
		close(l.over)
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
	p.Epoch, p.ValidFor = l.check.epoch, durationpb.New(validFor)
	m := &driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Perform{Perform: p}}
	if err := l.room(m, maxQueuedActions); err != nil {
		return err
	}
	if err := l.check.perform(p); err != nil {
		return err
	}
	l.enqueue(m)
	return nil
}

// room says whether a message a client asks for can be sent, and may wait with what waits already. An
// error leaves the link as it was. l.mu is held.
func (l *Link) room(m *driverv1alpha1.HostMessage, most int) error {
	if n := proto.Size(m); n > wire.MaxDriver {
		return fmt.Errorf("%w: %d bytes", wire.ErrTooLong, n)
	}
	if l.queued+cost(m) > most {
		return ErrBusy
	}
	return nil
}

func cost(m *driverv1alpha1.HostMessage) int { return messageCost + proto.Size(m) }

// Cancel asks that an action stop. Asking again does nothing.
func (l *Link) Cancel(id uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if a := l.check.running[id]; a != nil && !a.cancelled && l.err == nil {
		a.cancelled = true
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
	m := &driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_MicrophoneSound{MicrophoneSound: &driverv1alpha1.MicrophoneSound{Id: id, Sound: sound}}}
	if err := l.room(m, maxQueuedSound); err != nil {
		return err
	}
	l.check.sound(id, sound)
	l.enqueue(m)
	return nil
}

// Watch turns what the device observes on, or with Off off.
func (l *Link) Watch(w *driverv1alpha1.Watch) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil {
		return ErrEnded
	}
	m := &driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Watch{Watch: w}}
	if err := l.room(m, maxQueuedWatches); err != nil {
		return err
	}
	if err := l.check.watch(w); err != nil {
		return err
	}
	l.enqueue(m)
	// A SendWhole that comes before the watch may be answered before it, by nothing.
	l.whole = nil
	return nil
}

// SendWhole asks for a whole frame or tree. One that waits asks for this one too, since an answer
// stands for every SendWhole up to the one it names (DC-15).
func (l *Link) SendWhole() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil {
		return ErrEnded
	}
	l.ask((l.check.asked>>ownBits + 1) << ownBits)
	return nil
}

// ownBits are the low bits of a SendWhole's number, which count those the link asks for by itself after
// the client's latest. The bits above count the client's.
const ownBits = 32

// ask sends a SendWhole of that number, or gives it to the one that waits. l.mu is held.
func (l *Link) ask(number uint64) {
	l.check.asked = number
	if l.whole != nil {
		l.whole.Id = number
		return
	}
	l.whole = &driverv1alpha1.SendWhole{Id: number}
	l.enqueue(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_SendWhole{SendWhole: l.whole}})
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
	l.check.slots[slot] = false
	l.returns = append(l.returns, slot)
	l.giveBack()
}

// Hold says whether a client controls the device. While one does the driver is told that the host is
// alive (DC-8).
func (l *Link) Hold(held bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.held = held
}

func (l *Link) keepAlive() {
	for tick := time.NewTicker(aliveEvery(l.silence)); ; {
		select {
		case <-tick.C:
		case <-l.over:
			tick.Stop()
			return
		}
		l.mu.Lock()
		if l.held && !l.alive && l.err == nil {
			l.alive = true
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
	l.check.epoch++
	// From here on it can only be the new epoch in which the device went neutral by itself.
	l.stopping, l.check.neutral = true, false
	epoch, answered, idle := l.check.epoch, make(chan struct{}), make(chan struct{})
	l.answered, l.idle = answered, idle
	l.settle()
	l.mu.Unlock()
	select {
	case l.hurry <- struct{}{}:
	default:
	}

	sent := make(chan error, 1)
	go func() { sent <- l.stop.Send(&driverv1alpha1.StopRequest{Epoch: epoch}) }()
	// The ends come on the other connection, with no order between the two.
	for sent != nil || answered != nil || idle != nil {
		select {
		case err := <-sent:
			if err != nil {
				l.fail(fmt.Errorf("stop the device: %w", err))
			}
			sent = nil
		case <-answered:
			answered = nil
		case <-idle:
			idle = nil
		case <-late.C:
			l.fail(fmt.Errorf("the driver did not become neutral within %v", stopTime))
		case <-l.over:
			return ErrEnded
		}
	}
	l.telling.Lock()
	defer l.telling.Unlock()
	l.mu.Lock()
	if l.err != nil {
		l.mu.Unlock()
		return ErrEnded
	}
	l.stopping = false
	if l.lost.whole && l.check.watching {
		l.ask(l.check.asked + 1)
	}
	l.lost.whole = false
	state, before := l.lost.state, uint64(0)
	if state != nil {
		state.After = nil // They are among those of the events left out.
		before = l.lost.into(state, 0)
	}
	l.mu.Unlock()
	if state != nil {
		l.cfg.Listener.Observed(state, before)
	}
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
		if _, err := receive(l.stop, a); err != nil {
			l.fail(fmt.Errorf("the stop connection: %w", err))
			return
		}
		if err := l.stopped(a.GetEpoch()); err != nil {
			l.fail(err)
			return
		}
	}
}

// stopped tells the stop that waits that the driver answered it.
func (l *Link) stopped(epoch uint64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case l.answered == nil:
		return broken("it answered a stop nobody asked for")
	case epoch != l.check.epoch:
		return broken("it answered the stop of epoch %d with %d", l.check.epoch, epoch)
	}
	close(l.answered)
	l.answered = nil
	return nil
}

func (l *Link) receive() {
	defer close(l.done)
	for {
		m := &driverv1alpha1.DriverMessage{}
		size, err := receive(l.actions, m)
		if err != nil {
			l.fail(fmt.Errorf("the actions connection: %w", err))
			break
		}
		if paced(m) {
			l.rest()
		}
		if err := l.take(m, size); err != nil {
			l.fail(err)
			break
		}
	}
	l.telling.Lock()
	defer l.telling.Unlock()
	l.mu.Lock()
	left := l.check.left()
	l.mu.Unlock()
	for _, id := range left {
		l.cfg.Listener.Ended(&driverv1alpha1.ActionEnd{Id: id, Detail: "the driver ended"})
	}
}

// take checks a message of size bytes and tells the Listener.
func (l *Link) take(m *driverv1alpha1.DriverMessage, size int) error {
	l.telling.Lock()
	defer l.telling.Unlock()
	l.mu.Lock()
	if l.err != nil {
		l.mu.Unlock()
		return l.err
	}
	tell, err := l.check.message(m)
	before, e, out := l.check.before, m.GetEvent(), false
	switch {
	case m.GetActionEnd() != nil:
		l.pace.ended()
	case !paced(m):
	case l.hurries() && l.pace.wait(time.Now()) > 0:
		// A stop waits for what comes behind, and mica-node is not to pay for that.
		out = true
	default:
		l.pace.spend(m, size)
	}
	if err == nil && tell && e != nil {
		e.Answers >>= ownBits
		if out {
			l.lost.add(e, before)
		} else {
			before = l.lost.into(e, before)
		}
	}
	tell = tell && !out
	if f := e.GetFrame(); err == nil && !tell && f != nil {
		l.release(f.GetSlot().GetSlot())
	}
	l.mu.Unlock()
	if err != nil || !tell {
		return err
	}
	switch m := m.GetMessage().(type) {
	case *driverv1alpha1.DriverMessage_Event:
		l.cfg.Listener.Observed(m.Event, before)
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
	w := waiting{m: m, cost: cost(m), due: time.Now().Add(sendTime)}
	l.queue = append(l.queue, w)
	l.queued += w.cost
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// next takes the message to send now, if there is one.
func (l *Link) next() (waiting, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.queue) == 0 {
		return waiting{}, false
	}
	w := l.queue[0]
	l.queue[0] = waiting{}
	l.queue = l.queue[1:]
	if r := w.m.GetReleaseSlot(); r != nil {
		// Before it is sent, since the driver may write the slot as soon as it was.
		delete(l.check.slots, r.GetSlot())
	}
	if s := w.m.GetSendWhole(); s != nil && s == l.whole {
		l.whole = nil
	}
	return w, true
}

func (l *Link) send() {
	for {
		w, some := l.next()
		if !some {
			select {
			case <-l.wake:
				continue
			case <-l.over:
				return
			}
		}
		// An error is that of a connection that ended, which the send says too.
		_ = l.raw.SetWriteDeadline(w.due)
		if err := l.actions.Send(w.m); err != nil {
			l.fail(fmt.Errorf("send to the driver: %w", err))
			return
		}
		l.mu.Lock()
		l.queued -= w.cost
		if w.m.GetKeepAlive() != nil {
			l.alive = false
		}
		l.mu.Unlock()
	}
}
