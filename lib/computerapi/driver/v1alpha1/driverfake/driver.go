// Package driverfake is an in-memory driver of one device, any of the six of the Driver contract,
// version v1alpha1, for the tests of a host. It takes connections as a driver in a guest does, and
// writes a monitor's frames to a file both sides map.
package driverfake

import (
	"errors"
	"net"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/computerapi"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	elementsv1alpha1 "github.com/garamsh/mica/lib/computerapi/elements/v1alpha1"
	keyboardv1alpha1 "github.com/garamsh/mica/lib/computerapi/keyboard/v1alpha1"
	microphonev1alpha1 "github.com/garamsh/mica/lib/computerapi/microphone/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	pointerv1alpha1 "github.com/garamsh/mica/lib/computerapi/pointer/v1alpha1"
	speakerv1alpha1 "github.com/garamsh/mica/lib/computerapi/speaker/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

const (
	soundRate    = 48000
	maxAhead     = soundRate
	maxTextBytes = 4096
	maxNodes     = 64
	maxWidth     = 640
	maxHeight    = 400
	minSide      = 64
	// maxAfter is the most actions an event names.
	maxAfter  = 4096
	tickEvery = 5 * time.Millisecond
	// preambleWait bounds how long a connection may take to say what it is for.
	preambleWait = 5 * time.Second
	// partnerWait bounds how long the first connection of a pair waits for the second.
	partnerWait = 5 * time.Second
	// maxTreeBytes and treeMemory are the most a tree has and how long its nodes can be named.
	maxTreeBytes = 1_000_000
	treeMemory   = 2 * time.Minute
	// keptPairs is how many pairs that ended a driver keeps the numbers of.
	keptPairs = 8
)

// Kinds are the devices the fake can be the driver of.
var Kinds = []string{
	computerapi.CapabilityMonitor, computerapi.CapabilityPointer, computerapi.CapabilityKeyboard,
	computerapi.CapabilitySpeaker, computerapi.CapabilityMicrophone, computerapi.CapabilityElements,
}

// Options are what a driver is made with.
type Options struct {
	// Kind is the device and its version, one of Kinds.
	Kind string
	// MaxSilence is what the driver declares, from 500 milliseconds to 5 seconds; one second when it is 0.
	MaxSilence time.Duration
	// Acted is told of each action that was done, as a program in the guest sees one. It waits for
	// nothing and asks nothing of the driver.
	Acted func(*driverv1alpha1.Perform)
}

// Driver is a fake driver.
type Driver struct {
	kind    string
	silence time.Duration
	acted   func(*driverv1alpha1.Perform)
	made    time.Time

	mu       sync.Mutex
	changed  *sync.Cond
	closed   bool
	stopping chan struct{}
	conns    map[*wire.Conn]struct{}

	// pair is the connections of the host the driver has now, and ended the numbers of those before.
	pair  *pair
	ended []uint64
	open  bool
	epoch uint64
	// deaf says that the device went neutral by itself, and takes no action until a stop.
	deaf bool
	// stalled says that it takes nothing any more.
	stalled  bool
	heard    time.Time
	outbox   []*driverv1alpha1.DriverMessage
	queue    []*perform
	speaking *perform

	watching bool
	sequence uint64
	after    []uint64
	// asked is the latest SendWhole that no event answers yet.
	asked  uint64
	device device
	screen screen
	sounds uint64
	since  time.Time

	faults map[fault]bool
}

// perform is an action that has not ended.
type perform struct {
	msg     *driverv1alpha1.Perform
	expires time.Time

	received, played uint64
	last             bool
	fed, told        time.Time
}

// New makes a driver. The caller closes it.
func New(opts Options) *Driver {
	if opts.MaxSilence == 0 {
		opts.MaxSilence = time.Second
	}
	d := &Driver{
		kind: opts.Kind, silence: opts.MaxSilence, acted: opts.Acted, made: time.Now(), stopping: make(chan struct{}),
		conns: map[*wire.Conn]struct{}{}, faults: map[fault]bool{},
	}
	d.changed = sync.NewCond(&d.mu)
	d.screen.resize(320, 200)
	go d.run()
	return d
}

// Close ends every connection.
func (d *Driver) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return
	}
	d.closed = true
	d.drop(d.pair)
	close(d.stopping)
	for c := range d.conns {
		_ = c.Close()
	}
	d.screen.unmap()
	d.changed.Broadcast()
}

// Serve takes connections from lis until it is closed.
func (d *Driver) Serve(lis net.Listener) error {
	for {
		raw, err := lis.Accept()
		if errors.Is(err, net.ErrClosed) {
			return nil
		}
		if err != nil {
			return err
		}
		go d.Handle(raw)
	}
}

// Change changes what the device shows, in two parts: the picture of a monitor, or the tree of the
// elements.
func (d *Driver) Change() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for range 2 {
		d.screen.change()
		if d.faults[faultSplitsARedraw] {
			d.observe()
		}
	}
	d.observe()
}

// Paint is Change of the pixel at a place, and around it.
func (d *Driver) Paint(x, y uint32) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.screen.paint(x, y)
	d.observe()
}

// Stall has the driver answer nothing any more, as a program that is stopped.
func (d *Driver) Stall() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stalled = true
}

// Held answers the codes of the buttons or keys that are down.
func (d *Driver) Held() []uint32 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Concat(d.device.buttons, d.device.keys)
}

// Fill has the elements show more than one tree holds.
func (d *Driver) Fill() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.device.full = true
	d.screen.change()
	d.observe()
}

func (d *Driver) run() {
	t := time.NewTicker(tickEvery)
	defer t.Stop()
	for {
		select {
		case <-d.stopping:
			return
		case <-t.C:
			d.mu.Lock()
			d.tick(time.Now())
			d.mu.Unlock()
		}
	}
}

func (d *Driver) tick(now time.Time) {
	if p := d.pair; p != nil && !p.complete() && now.Sub(p.born) > partnerWait {
		d.drop(p)
	}
	if !d.open || d.stalled {
		return
	}
	if d.takesActions() && !d.deaf && d.busy() && now.Sub(d.heard) > d.silence && !d.faults[faultIgnoresSilence] {
		went := &driverv1alpha1.DriverMessage{Message: &driverv1alpha1.DriverMessage_WentNeutral{WentNeutral: &driverv1alpha1.WentNeutral{Epoch: d.epoch}}}
		if d.faults[faultNamesNoEpoch] {
			went.GetWentNeutral().Epoch = 0
		}
		if d.faults[faultSaysNeutralFirst] {
			d.send(went)
		}
		held := d.device
		d.neutral()
		if d.faults[faultSaysNeutralAndHolds] {
			d.device = held
		}
		d.deaf = true
		if !d.faults[faultSaysNeutralFirst] {
			d.send(went)
		}
	}
	d.pump(now)
	if d.watching && d.kind == computerapi.CapabilitySpeaker {
		for ; d.sounds < uint64(now.Sub(d.since)/(10*time.Millisecond)); d.sounds++ {
			position := d.sounds * soundRate / 100
			if d.faults[faultCountsEveryChannel] {
				position *= 2
			}
			d.event(&driverv1alpha1.DriverEvent{Event: &driverv1alpha1.DriverEvent_Sound{Sound: &speakerv1alpha1.Sound{
				Position: position, Samples: make([]byte, soundRate/100*4),
			}}})
		}
	}
}

func (d *Driver) takesActions() bool { return d.kind != computerapi.CapabilitySpeaker }

// busy answers whether the device holds or does anything.
func (d *Driver) busy() bool {
	return len(d.device.buttons) > 0 || len(d.device.keys) > 0 || d.speaking != nil || len(d.queue) > 0
}

// neutral has the device let everything go and ends its actions.
func (d *Driver) neutral() {
	pending := d.queue
	if d.speaking != nil {
		pending = slices.Insert(slices.Clone(pending), 0, d.speaking)
	}
	d.queue, d.speaking = nil, nil
	for _, p := range pending {
		d.end(p, driverv1alpha1.Outcome_OUTCOME_CANCELLED, played(p), "")
	}
	d.device.buttons, d.device.keys = nil, nil
}

func (d *Driver) send(m *driverv1alpha1.DriverMessage) {
	d.outbox = append(d.outbox, m)
	d.changed.Broadcast()
}

// event sends an event with the actions done since the one before it.
func (d *Driver) event(e *driverv1alpha1.DriverEvent) {
	d.sequence++
	e.Sequence, e.HappenedNs = d.sequence, uint64(time.Since(d.made))
	if !d.faults[faultNamesNoAction] {
		e.After = d.after
		if !d.faults[faultNamesTooMany] {
			e.After = d.after[max(0, len(d.after)-maxAfter):]
		}
	}
	d.after = nil
	d.send(&driverv1alpha1.DriverMessage{Message: &driverv1alpha1.DriverMessage_Event{Event: e}})
}

// observe sends what is to be seen now, when the host watches and there is a slot for it.
func (d *Driver) observe() {
	if !d.watching && !d.faults[faultObservesUnasked] {
		return
	}
	switch d.kind {
	case computerapi.CapabilityMonitor:
		if f := d.screen.frame(d.faults[faultWritesHeldSlots]); f != nil {
			d.event(&driverv1alpha1.DriverEvent{Answers: d.answers(), Event: &driverv1alpha1.DriverEvent_Frame{Frame: f}})
		}
	case computerapi.CapabilityElements:
		if d.screen.dirty {
			d.screen.sent()
			now := time.Now()
			d.device.trees = slices.DeleteFunc(d.device.trees, func(t sentTree) bool {
				return now.Sub(t.at) > treeMemory || d.faults[faultForgetsTrees]
			})
			d.device.trees = append(d.device.trees, sentTree{sequence: d.sequence + 1, at: now})
			tree := d.device.tree(!d.faults[faultCutsNoTree])
			if d.faults[faultNamesNoParent] {
				tree.Nodes = tree.Nodes[1:]
			}
			d.event(&driverv1alpha1.DriverEvent{Answers: d.answers(), Event: &driverv1alpha1.DriverEvent_Tree{Tree: tree}})
		}
	}
}

// answers takes the SendWhole that an event sent now answers.
func (d *Driver) answers() uint64 {
	id := d.asked
	d.asked = 0
	return id
}

func (d *Driver) description() *driverv1alpha1.Ready {
	r := &driverv1alpha1.Ready{}
	if d.takesActions() {
		r.MaxSilence = durationpb.New(d.silence)
		if d.faults[faultDeclaresAShortSilence] {
			r.MaxSilence = durationpb.New(time.Millisecond)
		}
	}
	switch d.kind {
	case computerapi.CapabilityMonitor:
		r.Description = &driverv1alpha1.Ready_Monitor{Monitor: &monitorv1alpha1.Description{
			Size: d.screen.size(), MaxSize: &monitorv1alpha1.Size{Width: maxWidth, Height: maxHeight}, Formats: []monitorv1alpha1.Format{monitorv1alpha1.Format_FORMAT_XRGB8888},
		}}
		if d.faults[faultDeclaresALongSide] {
			r.GetMonitor().MaxSize.Width = 1 << 15
		}
	case computerapi.CapabilityPointer:
		r.Description = &driverv1alpha1.Ready_Pointer{Pointer: &pointerv1alpha1.Description{Buttons: slices.Clone(buttons)}}
	case computerapi.CapabilityKeyboard:
		r.Description = &driverv1alpha1.Ready_Keyboard{Keyboard: &keyboardv1alpha1.Description{MaxTextBytes: maxTextBytes}}
	case computerapi.CapabilitySpeaker:
		r.Description = &driverv1alpha1.Ready_Speaker{Speaker: &speakerv1alpha1.Description{Formats: []*speakerv1alpha1.Format{{Rate: soundRate, Channels: 2}}}}
	case computerapi.CapabilityMicrophone:
		r.Description = &driverv1alpha1.Ready_Microphone{Microphone: &microphonev1alpha1.Description{Formats: []*microphonev1alpha1.Format{{Rate: soundRate, Channels: 1}}, MaxAhead: maxAhead}}
	case computerapi.CapabilityElements:
		r.Description = &driverv1alpha1.Ready_Elements{Elements: &elementsv1alpha1.Description{MaxNodes: maxNodes}}
	}
	return r
}

// mapMemory opens the file a monitor's frames are written to.
func (d *Driver) mapMemory(m *driverv1alpha1.SharedMemory) error {
	if d.kind != computerapi.CapabilityMonitor {
		return nil
	}
	if m.GetSlots() == 0 || m.GetSlotBytes() < maxWidth*maxHeight*4 {
		if d.faults[faultStartsWithoutMemory] {
			return nil
		}
		return errors.New("the monitor needs shared memory with slots of its largest picture")
	}
	mem, err := openSlots(m.GetPath(), int(m.GetSlots())*int(m.GetSlotBytes()))
	if err != nil {
		return err
	}
	d.screen.give(mem, m)
	return nil
}
