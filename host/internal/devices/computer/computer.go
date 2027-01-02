// Package computer is the devices of one computer on mica-node's side: it has the computer's process
// started, gives it connections to the drivers, and checks what it says before anyone is told
// (docs/architecture/device-driver.md §Who reads the guest's messages). It implements
// devices.Computer.
package computer

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/host/internal/devices"
	"github.com/garamsh/mica/host/internal/devices/driver"
	"github.com/garamsh/mica/host/internal/devices/outbox"
	"github.com/garamsh/mica/host/internal/devices/readerapi"
	"github.com/garamsh/mica/lib/computerapi"
	computerv1beta1 "github.com/garamsh/mica/lib/computerapi/computer/v1beta1"
	driverv1beta1 "github.com/garamsh/mica/lib/computerapi/driver/v1beta1"
	microphonev1beta1 "github.com/garamsh/mica/lib/computerapi/microphone/v1beta1"
	monitorv1beta1 "github.com/garamsh/mica/lib/computerapi/monitor/v1beta1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

const (
	// neutralTime is how long the process may take to have a device neutral; it takes a silent driver
	// as ended after a second.
	neutralTime = 1500 * time.Millisecond
	// upTime is how long the process may take to say that a device is up or cannot be.
	upTime = 15 * time.Second
	// maxTold bounds what waits to be told; the process waits above it.
	maxTold = 1024
	// maxTelling bounds the memory of what waits to be told, and nodeCost is what a node of a tree
	// counts there besides its bytes: an empty one takes four on the wire.
	maxTelling = 64 << 20
	nodeCost   = 256
	// maxSound bounds the bytes that wait to be sent to the process when a client adds sound.
	maxSound = 4 << 20
	// maxActions bounds what waits when a client adds an action. The rest up to maxQueued is for what
	// this side sends by itself.
	maxActions = 12 << 20
	// maxPiece is the most bytes of one piece of sound, which has to fit a message to the driver.
	maxPiece = wire.MaxDriver - 64
	// maxReaders is the most readers of one pool.
	maxReaders = 4
	// maxAfter bounds the actions one frame or tree names as done before it.
	maxAfter = 1024
)

// Guest reaches the drivers of a computer.
type Guest interface {
	// Open has the driver of a device run and answers new connections to it and, for a monitor, new
	// and empty shared memory. It is called again each time the driver is to be opened.
	Open(ctx context.Context, capability string) (*Connections, error)
}

// Connections is what opens a device. The files are the one's who is given them.
type Connections struct {
	Actions, Stop *os.File
	// Memory is a monitor's.
	Memory *Memory
}

// Memory is the shared memory a monitor's driver writes to.
type Memory struct {
	// File is open to read. The first slot begins at Offset, and in the guest at the start of Path.
	File      *os.File
	Path      string
	Slots     uint32
	SlotBytes uint64
	Offset    uint64
}

// Process is the computer's process.
type Process interface {
	// Kill ends it and returns when it is gone.
	Kill()
	Done() <-chan struct{}
	// Err says after Done how it ended.
	Err() error
}

// Device is a device that is turned on.
type Device struct {
	Capability string
	// Settings is a JSON object, and SettingsSchema the declaration's schema that the process checks it
	// against, empty for one that declares no settings.
	Settings       string
	SettingsSchema []byte
}

// Config is what a computer is made with.
type Config struct {
	Devices []Device
	Guest   Guest
	// Start starts the computer's process.
	Start    func() (net.Conn, Process, error)
	Listener devices.Listener
	Log      *slog.Logger
}

// Computer is the devices of one computer.
type Computer struct {
	cfg  Config
	ctx  context.Context
	stop context.CancelFunc
	all  sync.WaitGroup

	mu sync.Mutex
	// changed is told of tells, awake and closed.
	changed *sync.Cond
	// tells is what waits to be told, in order, by the one goroutine that calls the Listener and the
	// watches. mu is not held then.
	tells []told
	// telling is what tells takes, and taking what the message of the process that is being taken does.
	telling, taking int
	// changing counts the Down, Up and Resized that wait or are being told.
	changing      int
	awake, closed bool
	// woken is closed by the next Wake.
	woken chan struct{}

	proc *process
	devs map[string]*device
	// acts are the actions that have no end.
	acts map[uint64]begun
	last uint64

	screens  []*screenWatch
	sounds   []*soundWatch
	trees    []*treeWatch
	pools    map[uint64]*pool
	lastPool uint64
	accounts accounts
	record   record
	video    video
	// naming says that name is to be called.
	naming bool
}

// begun is an action a device was given, and the number of the newest picture then.
type begun struct {
	device  *device
	picture uint64
}

// device is one device. Its fields are the Computer's mu's.
type device struct {
	Device
	desc *computerv1beta1.Capability
	// check and gone are of the attachment there is now; gone is closed once it is over.
	check *driver.Relayed
	gone  chan struct{}
	up    bool
	// listened says that the Listener's call for the Up of this attachment has returned.
	listened bool
	since    time.Time
	held     bool
	// largest is the monitor's largest picture.
	largest *monitorv1beta1.Size
	// trees is what the sequence of an event of this attachment is added to for the ID of its tree.
	trees, lastTree uint64
	neutrals        map[uint64]chan bool
	retry           retry
	// over is one that was given up, and detail why the last attempt ended, which may be the guest's
	// word.
	over   bool
	detail string
}

// New makes the devices of a computer that is awake. The caller closes it.
func New(cfg Config) *Computer {
	c := &Computer{cfg: cfg, awake: true, woken: make(chan struct{}), devs: map[string]*device{}, acts: map[uint64]begun{}, pools: map[uint64]*pool{}}
	c.ctx, c.stop = context.WithCancel(context.Background())
	c.changed = sync.NewCond(&c.mu)
	for _, d := range cfg.Devices {
		c.devs[d.Capability] = &device{Device: d, desc: &computerv1beta1.Capability{Name: d.Capability}, neutrals: map[uint64]chan bool{}}
	}
	c.all.Go(c.deliver)
	c.all.Go(c.run)
	return c
}

// Close implements devices.Computer.
func (c *Computer) Close() {
	c.mu.Lock()
	c.closed = true
	p := c.proc
	c.changed.Broadcast()
	c.mu.Unlock()
	c.stop()
	if p != nil {
		p.fail(net.ErrClosed)
	}
	c.all.Wait()
}

// Sleep ends the process, since a sleeping guest answers nothing and its shared memory is given up.
// Every device is down until Wake.
func (c *Computer) Sleep() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.awake = false
	if c.proc != nil {
		c.proc.fail(errAsleep)
	}
}

// Wake has the devices opened again, also those that were given up.
func (c *Computer) Wake() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.awake = true
	close(c.woken)
	c.woken = make(chan struct{})
	for _, d := range c.devs {
		d.retry, d.over, d.detail = retry{}, false, ""
	}
	c.changed.Broadcast()
}

// told is a call that waits, and the bytes of the message it tells of.
type told struct {
	f    func()
	cost int
}

// tell leaves f to be called after everything before it. c.mu is held.
func (c *Computer) tell(f func()) {
	c.tells = append(c.tells, told{f, c.taking})
	c.telling += c.taking
	c.taking = 0
	c.changed.Broadcast()
}

// notify leaves a call of the Listener or a watch, which none follows once the computer is closed.
func (c *Computer) notify(f func()) {
	c.tell(func() {
		c.mu.Lock()
		closed := c.closed
		c.mu.Unlock()
		if !closed {
			f()
		}
	})
}

// change notifies of a change that no action may be taken across.
func (c *Computer) change(f func()) {
	c.changing++
	c.notify(f)
	c.tell(func() {
		c.mu.Lock()
		c.changing--
		c.mu.Unlock()
	})
}

// deliver calls what tell was given until the computer is closed and its process is gone.
func (c *Computer) deliver() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		for len(c.tells) == 0 {
			if c.closed && c.devs == nil {
				return
			}
			c.changed.Wait()
		}
		t := c.tells[0]
		c.tells[0] = told{}
		c.tells = c.tells[1:]
		c.mu.Unlock()
		t.f()
		c.mu.Lock()
		c.telling -= t.cost
		c.changed.Broadcast()
	}
}

// Capabilities implements devices.Computer.
func (c *Computer) Capabilities() []*computerv1beta1.Capability {
	c.mu.Lock()
	defer c.mu.Unlock()
	var all []*computerv1beta1.Capability
	for _, name := range slices.Sorted(maps.Keys(c.devs)) {
		all = append(all, proto.CloneOf(c.devs[name].desc))
	}
	return all
}

// State is how a device is.
type State struct {
	// Up is a device that is up and that the Listener was told so of, so that who learns it here is
	// not refused by what the Listener keeps.
	Up bool
	// GivenUp is one that is not opened again until a wake.
	GivenUp bool
	// Detail is why the latest attempt to open it ended, and empty where none did. A guest may have
	// written it.
	Detail string
}

// States answers how each device is, by its capability.
func (c *Computer) States() map[string]State {
	c.mu.Lock()
	defer c.mu.Unlock()
	all := map[string]State{}
	for name, d := range c.devs {
		all[name] = State{Up: d.up && d.listened, GivenUp: d.over, Detail: d.detail}
	}
	return all
}

// upDevice answers a device that takes something now. c.mu is held.
func (c *Computer) upDevice(capability string) (*device, error) {
	d := c.devs[capability]
	if d == nil || !d.up || c.changing > 0 {
		return nil, devices.ErrDown
	}
	return d, nil
}

// Perform implements devices.Computer.
func (c *Computer) Perform(a devices.Action) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	d, err := c.upDevice(a.Capability)
	if err != nil {
		return err
	}
	if len(d.neutrals) > 0 {
		return devices.ErrDown
	}
	if a.ID <= c.last {
		return fmt.Errorf("action %d comes after %d", a.ID, c.last)
	}
	p := &driverv1beta1.Perform{Id: a.ID}
	switch r := a.Request.GetAction().(type) {
	case *computerv1beta1.Act_Monitor:
		p.Action = &driverv1beta1.Perform_Monitor{Monitor: r.Monitor}
	case *computerv1beta1.Act_Pointer:
		p.Action = &driverv1beta1.Perform_Pointer{Pointer: r.Pointer}
	case *computerv1beta1.Act_Keyboard:
		p.Action = &driverv1beta1.Perform_Keyboard{Keyboard: r.Keyboard}
	case *computerv1beta1.Act_Microphone:
		p.Action = &driverv1beta1.Perform_Microphone{Microphone: r.Microphone}
	case *computerv1beta1.Act_Elements:
		if a.Tree <= d.trees || a.Tree > d.lastTree {
			return devices.ErrDown // The driver that knew the tree has ended.
		}
		p.Action = &driverv1beta1.Perform_Elements{Elements: &driverv1beta1.ElementsAction{Tree: a.Tree - d.trees, Action: r.Elements}}
	}
	validFor := time.Until(a.Expires)
	if validFor <= 0 {
		c.last = a.ID
		c.notify(func() {
			c.cfg.Listener.Ended(devices.End{ID: a.ID, Outcome: computerv1beta1.Outcome_OUTCOME_EXPIRED})
		})
		return nil
	}
	p.ValidFor = durationpb.New(validFor)
	m := &readerapi.Perform{Device: d.Capability, Perform: encoded(p)}
	if proto.Size(m) > wire.MaxDriver {
		return devices.ErrTooLong
	}
	if c.proc.out.Queued()+outbox.Cost(m) > maxActions {
		return devices.ErrBusy
	}
	if err := d.check.Perform(p); err != nil {
		return err
	}
	c.last = a.ID
	c.acts[a.ID] = begun{d, c.record.last}
	c.proc.send(m)
	return nil
}

// Cancel implements devices.Computer.
func (c *Computer) Cancel(id uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if d := c.acts[id].device; d != nil {
		c.proc.send(&readerapi.Cancel{Device: d.Capability, Id: id})
	}
}

// Sound implements devices.Computer. Samples for a Speak that ended are left out.
func (c *Computer) Sound(id uint64, sound *microphonev1beta1.Sound) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := c.acts[id].device
	if d == nil {
		return nil
	}
	m := &readerapi.MicrophoneSound{Device: d.Capability, Id: id, Sound: encoded(sound)}
	if len(m.Sound) > maxPiece {
		return devices.ErrTooLong
	}
	if c.proc.out.Queued()+outbox.Cost(m) > maxSound {
		return devices.ErrBusy
	}
	d.check.Sound(id, sound)
	c.proc.send(m)
	return nil
}

// Neutral implements devices.Computer.
func (c *Computer) Neutral(ctx context.Context, capability string) (confirmed bool, err error) {
	c.mu.Lock()
	d := c.devs[capability]
	if d == nil {
		c.mu.Unlock()
		return false, fmt.Errorf("the computer has no device %s", capability)
	}
	answer := make(chan bool, 1)
	p := c.proc
	if d.up {
		p.neutrals++
		d.neutrals[p.neutrals] = answer
		p.send(&readerapi.Neutral{Device: capability, Number: p.neutrals})
	} else {
		// After what is still to be told of how it went down.
		c.tell(func() { answer <- false })
	}
	c.mu.Unlock()

	late := time.NewTimer(neutralTime)
	defer late.Stop()
	for {
		select {
		case confirmed := <-answer:
			return confirmed, nil
		case <-late.C:
			// Its end answers.
			if p != nil {
				p.fail(fmt.Errorf("the process did not have %s neutral within %v", capability, neutralTime))
			}
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
}

// Hold implements devices.Computer.
func (c *Computer) Hold(capability string, held bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if d := c.devs[capability]; d != nil {
		d.held = held
		if d.up {
			c.proc.send(&readerapi.Hold{Device: capability, Held: held})
		}
	}
}

// Unchanged implements devices.Computer.
func (c *Computer) Unchanged(number uint64, area *monitorv1beta1.Rect) (same, known bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.record.unchanged(number, area)
}

// SessionEnded implements devices.Computer.
func (c *Computer) SessionEnded(session string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.accounts.sessionEnded(session)
}

// wentUp notes that a device is ready. c.mu is held.
func (c *Computer) wentUp(d *device, ready *driverv1beta1.Ready) {
	d.up, d.since = true, time.Now()
	d.trees = d.lastTree
	d.desc = &computerv1beta1.Capability{Name: d.Capability}
	switch r := ready.GetDescription().(type) {
	case *driverv1beta1.Ready_Monitor:
		// The formats and the readers are this side's to offer.
		m := &monitorv1beta1.Description{Size: r.Monitor.GetSize(), MaxSize: r.Monitor.GetMaxSize(), Formats: formats, MaxReaders: maxReaders}
		if d.largest = m.GetMaxSize(); d.largest == nil {
			d.largest = m.GetSize()
		}
		d.desc.Detail = &computerv1beta1.Capability_Monitor{Monitor: m}
	case *driverv1beta1.Ready_Pointer:
		d.desc.Detail = &computerv1beta1.Capability_Pointer{Pointer: r.Pointer}
	case *driverv1beta1.Ready_Keyboard:
		d.desc.Detail = &computerv1beta1.Capability_Keyboard{Keyboard: r.Keyboard}
	case *driverv1beta1.Ready_Speaker:
		d.desc.Detail = &computerv1beta1.Capability_Speaker{Speaker: r.Speaker}
	case *driverv1beta1.Ready_Microphone:
		d.desc.Detail = &computerv1beta1.Capability_Microphone{Microphone: r.Microphone}
	case *driverv1beta1.Ready_Elements:
		d.desc.Detail = &computerv1beta1.Capability_Elements{Elements: r.Elements}
	}
	gone := d.gone
	c.change(func() {
		c.cfg.Listener.Up(d.Capability)
		c.mu.Lock()
		defer c.mu.Unlock()
		if d.gone == gone { // It did not end meanwhile.
			d.listened = true
		}
	})
	if d.held {
		c.proc.send(&readerapi.Hold{Device: d.Capability, Held: true})
	}
	c.observe(d)
	switch d.Capability {
	case computerapi.CapabilityMonitor:
		for _, w := range c.screens {
			c.openPool(w)
		}
		c.encode()
	case computerapi.CapabilityElements:
		for _, w := range c.trees {
			w.whole = 0 // The driver that was asked has ended.
		}
	}
}

// wentDown notes that the attachment of a device is over, and does nothing when it has none. c.mu is
// held.
func (c *Computer) wentDown(d *device) {
	if d.gone == nil {
		return
	}
	close(d.gone)
	d.gone = nil
	if !d.up {
		return
	}
	d.up, d.listened = false, false
	for _, id := range d.check.Left() {
		delete(c.acts, id)
		c.notify(func() {
			c.cfg.Listener.Ended(devices.End{ID: id, Outcome: computerv1beta1.Outcome_OUTCOME_UNCERTAIN, Detail: "the device's driver ended"})
		})
	}
	c.change(func() { c.cfg.Listener.Down(d.Capability) })
	for _, answer := range d.neutrals {
		c.tell(func() { answer <- false })
	}
	clear(d.neutrals)
	if d.Capability == computerapi.CapabilityMonitor {
		c.record.forget()
		c.otherScreen()
		for _, w := range c.screens {
			c.closePool(w)
		}
	}
}

func encoded(m proto.Message) []byte {
	b, _ := proto.Marshal(m) // No error for a message that was decoded or made here.
	return b
}
