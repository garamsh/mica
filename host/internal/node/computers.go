package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/garamsh/mica/host/internal/devices"
	"github.com/garamsh/mica/host/internal/devices/computer"
	"github.com/garamsh/mica/host/internal/devices/confine"
	"github.com/garamsh/mica/host/internal/node/session"
	driverv1beta1 "github.com/garamsh/mica/lib/computerapi/driver/v1beta1"
	"github.com/garamsh/mica/lib/runtimeapi/handover"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

const (
	// guestMemory is where the Guest Agent shows a container the shared memory (guest.md).
	guestMemory = "/dev/mica/memory"
	// listenTime is how long a driver's program may take until it listens, and listenAgain how long to
	// wait before asking again.
	listenTime  = 10 * time.Second
	listenAgain = 100 * time.Millisecond
	// reachTime bounds all that is asked of micad for one opening of a device.
	reachTime = 30 * time.Second
	// detachTime bounds the wait for a VM's shared memory to be taken out.
	// The call goes on by itself.
	detachTime = 2 * time.Second
)

// ComputerOptions is what the Computers turn devices on with.
type ComputerOptions struct {
	// Start starts the process that reads one VM's guest, with a name no other running one has and a
	// limit of its memory.
	Start func(name string, memoryBytes uint64) (net.Conn, computer.Process, error)
	// MemoryBytes is the most shared memory a VM's devices may have.
	MemoryBytes uint64
	// Sockets are the runtime API sockets of the handlers.
	Sockets map[string]string
}

// Confined starts each process with starter.
func Confined(starter *confine.Starter) func(name string, memoryBytes uint64) (net.Conn, computer.Process, error) {
	return func(name string, memoryBytes uint64) (net.Conn, computer.Process, error) {
		p, err := starter.Start(name, memoryBytes)
		if err != nil {
			return nil, nil, err
		}
		defer p.Conn.Close()
		conn, err := net.FileConn(p.Conn)
		if err != nil {
			p.Kill()
			return nil, nil, fmt.Errorf("the connection to the process: %w", err)
		}
		return conn, p, nil
	}
}

// ReaderConfig is how the processes that read the guests are run, and the most
// shared memory the devices of one VM may declare.
type ReaderConfig struct {
	confine.Config
	DeviceMemoryBytes uint64
}

// OneVM is the most memory that the process of one VM may take. The limit of
// all of them is no lower, so that each meets its own first.
func (c ReaderConfig) OneVM() uint64 {
	return computer.MemoryLimit(c.DeviceMemoryBytes / driverv1beta1.MinSlots)
}

// OpenComputers answers the Computers of shim's VMs, whose guests are read as
// cfg says, and what ends them. sockets are the runtime API's, by handler.
func OpenComputers(shim *Shim, cfg ReaderConfig, sockets map[string]string, log *slog.Logger) (*Computers, func(), error) {
	starter, err := confine.New(cfg.Config)
	if err != nil {
		return nil, nil, fmt.Errorf("the device reader: %w", err)
	}
	computers := NewComputers(shim, ComputerOptions{Start: Confined(starter), MemoryBytes: cfg.DeviceMemoryBytes, Sockets: sockets}, log)
	return computers, func() {
		computers.Close()
		starter.Close()
	}, nil
}

// Computers holds the devices of each VM that has any turned on. A VM with none has no process and no
// shared memory.
type Computers struct {
	shim *Shim
	opts ComputerOptions
	log  *slog.Logger

	mu sync.Mutex
	// held are by the VM's key, which a wake from the disk keeps.
	held map[string]*heldComputer
	// gave names the VMs that may have shared memory a device was given.
	gave map[string]bool
	// asking has the VMs whose shared memory micad is asked about, each until its channel is closed.
	asking map[string]chan struct{}
}

type heldComputer struct {
	*computer.Computer
	on []deviceOn
	// relay is its Listener, which tells the sessions of the VM once there are any. to are those, and
	// the Computers' mu's.
	relay *devices.Relay
	to    *session.Computer
	// asleep is the Computers' mu's. What the computer itself does waits for no other VM, so it is
	// asked without mu, and a sleep and a wake come one at a time by the VM's turning lock.
	asleep bool
}

// NewComputers answers the Computers of shim's VMs, which shim tells of each sleep and wake. It is
// called before the shim serves anything.
func NewComputers(shim *Shim, opts ComputerOptions, log *slog.Logger) *Computers {
	c := &Computers{shim: shim, opts: opts, log: log, held: map[string]*heldComputer{}, gave: map[string]bool{}, asking: map[string]chan struct{}{}}
	shim.computers = c
	return c
}

// set turns on the devices of a VM that runs, and off those not in the list. While the list stays the
// same they go on, and any change of it opens all of them anew. shared says that the VM had shared memory
// when it was last looked at, which it keeps only for a device that is on.
func (c *Computers) set(ctx context.Context, h heldVM, on []deviceOn, shared bool) {
	if c == nil {
		return
	}
	// So that no pause comes between the look and what is started.
	defer c.shim.sleep.turning(h.key)()
	if _, asleep, _ := c.shim.sleep.asleep(h.key); asleep {
		return
	}
	if _, onDisk := c.shim.onDisk(h.vm(c.shim)); onDisk {
		return
	}
	c.mu.Lock()
	have := c.held[h.key]
	same := have != nil && slices.EqualFunc(have.on, on, deviceOn.equal)
	if !same {
		delete(c.held, h.key)
	}
	c.mu.Unlock()
	if !same && have != nil {
		c.turnOff(have)
	}
	if (shared || c.gaveMemory(h.key)) && !slices.ContainsFunc(on, func(d deviceOn) bool { return d.SharedMemory != nil }) {
		c.detach(ctx, h)
	}
	if same {
		c.wake(h.key)
		return
	}
	if len(on) == 0 {
		return
	}
	guest, slotBytes := &deviceGuest{of: c, key: h.key, on: on}, uint64(0)
	made := &heldComputer{on: on, relay: &devices.Relay{}}
	cfg := computer.Config{Guest: guest, Listener: made.relay, Log: c.log.With("vm", h.key)}
	for _, d := range on {
		cfg.Devices = append(cfg.Devices, computer.Device{Capability: d.Kind, Settings: d.settings, SettingsSchema: d.Settings})
		if d.SharedMemory != nil {
			slotBytes = d.SharedMemory.SlotBytes
		}
	}
	cfg.Start = func() (net.Conn, computer.Process, error) {
		return c.opts.Start(h.key, computer.MemoryLimit(slotBytes))
	}
	made.Computer = computer.New(cfg)
	c.mu.Lock()
	c.held[h.key] = made
	c.mu.Unlock()
	c.shim.mu.Lock()
	sessions := c.shim.sessions
	c.shim.mu.Unlock()
	if sessions == nil {
		return
	}
	if to, _ := sessions.held(h.key); to != nil {
		c.give(h.key, to.Computer)
	}
}

// give has the sessions of a VM have its devices, where any are on. The caller holds the VM's turning
// lock, as set does, so that neither the sessions nor the devices are made meanwhile.
func (c *Computers) give(key string, to *session.Computer) {
	if c == nil {
		return
	}
	c.mu.Lock()
	h := c.held[key]
	if h != nil {
		h.to = to
	}
	c.mu.Unlock()
	if h != nil {
		h.relay.Tell(to.TurnOn(usedDevices{Computer: h.Computer, use: func() func() { return c.shim.sleep.use(key) }}))
	}
}

// turnOff takes the devices from the sessions that have them, and ends them.
func (c *Computers) turnOff(h *heldComputer) {
	c.mu.Lock()
	to := h.to
	c.mu.Unlock()
	h.relay.Tell(nil)
	if to != nil {
		to.TurnOff()
	}
	h.Close()
}

// usedDevices are the devices of a VM that each action is a use of (CC-13).
type usedDevices struct {
	devices.Computer
	use func() func()
}

// Perform implements devices.Computer.
func (u usedDevices) Perform(a devices.Action) error {
	defer u.use()()
	return u.Computer.Perform(a)
}

// detach takes the shared memory out of a VM, or has the next pass try again.
func (c *Computers) detach(ctx context.Context, h heldVM) {
	ctx, cancel := context.WithTimeout(ctx, detachTime)
	defer cancel()
	err := c.askAlone(ctx, h.key, func(ctx context.Context) error {
		_, err := h.runtime.DetachSharedMemory(ctx, &v1alpha2.DetachSharedMemoryRequest{MachineId: h.machineID})
		return err
	})
	if err != nil && !errors.Is(err, errAsking) {
		c.log.Warn("take the shared memory of a device that was turned off", "vm", h.key, "error", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		c.gave[h.key] = true
	} else {
		delete(c.gave, h.key)
	}
}

// errAsking is a VM whose shared memory micad is still asked about.
var errAsking = errors.New("micad has not answered yet about the VM's shared memory")

// askAlone has ask call micad about the shared memory of a VM, and waits until ctx ends. micad goes on
// with a call its client gave up, holding the VM, and each more would wait behind it, a stop of the VM
// last. So ask goes on too, and no other is made before it has its answer.
func (c *Computers) askAlone(ctx context.Context, key string, ask func(context.Context) error) error {
	c.mu.Lock()
	if c.asking[key] != nil {
		c.mu.Unlock()
		return errAsking
	}
	answered := make(chan struct{})
	c.asking[key] = answered
	c.mu.Unlock()
	answer := make(chan error, 1)
	go func() {
		err := ask(context.WithoutCancel(ctx))
		c.mu.Lock()
		delete(c.asking, key)
		c.mu.Unlock()
		close(answered)
		answer <- err
	}()
	select {
	case err := <-answer:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// askInTurn is askAlone for a caller that waits, until ctx ends, for what micad was asked before it.
func (c *Computers) askInTurn(ctx context.Context, key string, ask func(context.Context) error) error {
	for {
		err := c.askAlone(ctx, key, ask)
		if !errors.Is(err, errAsking) {
			return err
		}
		c.mu.Lock()
		answered := c.asking[key]
		c.mu.Unlock()
		if answered == nil {
			continue
		}
		select {
		case <-answered:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			return err
		}
	}
}

// gaveMemory says whether a VM may have shared memory that was not taken out.
func (c *Computers) gaveMemory(key string) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gave[key]
}

// states answers how the devices of a VM are, by their kind.
func (c *Computers) states(key string) map[string]computer.State {
	c.mu.Lock()
	h := c.held[key]
	c.mu.Unlock()
	if h == nil {
		return nil
	}
	return h.States()
}

// sleep has the devices of a VM put down, before it is paused or stopped.
func (c *Computers) sleep(key string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	h := c.held[key]
	if h != nil {
		h.asleep = true
	}
	c.mu.Unlock()
	if h != nil {
		h.Sleep()
	}
}

// wake has the devices of a VM that runs opened again when sleep put them down.
func (c *Computers) wake(key string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	h := c.held[key]
	slept := h != nil && h.asleep
	if slept {
		h.asleep = false
	}
	c.mu.Unlock()
	if slept {
		h.Wake()
	}
}

// end turns off the devices of a VM that ended, whose sessions ended with it. Those of its next run are
// turned on once its plugins are merged.
func (c *Computers) end(key string) {
	if c == nil {
		return
	}
	defer c.shim.sleep.turning(key)()
	c.mu.Lock()
	h := c.held[key]
	delete(c.held, key)
	c.mu.Unlock()
	if h != nil {
		c.turnOff(h)
	}
}

// keep turns off the devices of every VM that running does not name.
func (c *Computers) keep(running map[string]bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	var gone []*heldComputer
	maps.DeleteFunc(c.held, func(key string, h *heldComputer) bool {
		if running[key] {
			return false
		}
		gone = append(gone, h)
		return true
	})
	maps.DeleteFunc(c.gave, func(key string, _ bool) bool { _, there := running[key]; return !there })
	c.mu.Unlock()
	for _, h := range gone {
		c.turnOff(h)
	}
}

// Close turns every device off.
func (c *Computers) Close() { c.keep(nil) }

// deviceGuest reaches the drivers of one VM through the micad that runs it.
type deviceGuest struct {
	of  *Computers
	key string
	on  []deviceOn
}

// Open implements computer.Guest. A monitor's memory is made anew each time, so that nothing an
// earlier driver wrote is taken for a picture.
func (g *deviceGuest) Open(ctx context.Context, kind string) (*computer.Connections, error) {
	ctx, cancel := context.WithTimeout(ctx, reachTime)
	defer cancel()
	m, err := g.of.reach(g.key)
	if err != nil {
		return nil, err
	}
	d := g.on[slices.IndexFunc(g.on, func(d deviceOn) bool { return d.Kind == kind })]
	conns := &computer.Connections{}
	open := func() error {
		if d.SharedMemory != nil {
			if conns.Memory, err = g.memory(ctx, m, d); err != nil {
				return fmt.Errorf("give the guest shared memory: %w", err)
			}
		}
		if conns.Actions, err = m.connect(ctx, d.Port); err != nil {
			return fmt.Errorf("connect to the driver on port %d: %w", d.Port, err)
		}
		if conns.Stop, err = m.connect(ctx, d.Port); err != nil {
			return fmt.Errorf("connect to the driver on port %d for a stop: %w", d.Port, err)
		}
		return nil
	}
	if err := open(); err != nil {
		for _, f := range []*os.File{conns.Actions, conns.Stop} {
			if f != nil {
				_ = f.Close()
			}
		}
		if conns.Memory != nil {
			_ = conns.Memory.File.Close()
		}
		return nil, err
	}
	return conns, nil
}

// reached is a VM as micad has it now.
type reached struct {
	runtime v1alpha2.RuntimeServiceClient
	id      string
	socket  string
	// run is that of the first answer, which every other has to be of.
	run string
}

func (c *Computers) reach(key string) (*reached, error) {
	c.shim.mu.Lock()
	defer c.shim.mu.Unlock()
	rec, ok := c.shim.recs.Containers[key]
	if !ok || rec.MachineID == "" || rec.Disk != nil {
		return nil, errNotAwake
	}
	return &reached{runtime: c.shim.runtimes[rec.Handler], id: rec.MachineID, socket: handover.Socket(c.opts.Sockets[rec.Handler])}, nil
}

// take takes the descriptor of a ticket.
func (m *reached) take(ctx context.Context, run string, ticket []byte) (*os.File, error) {
	if m.run != "" && m.run != run {
		return nil, errors.New("the VM was started again meanwhile")
	}
	m.run = run
	return handover.Receive(ctx, m.socket, ticket)
}

// memory gives the VM new and empty memory of the device's slots.
func (g *deviceGuest) memory(ctx context.Context, m *reached, d deviceOn) (*computer.Memory, error) {
	g.of.mu.Lock()
	g.of.gave[g.key] = true
	g.of.mu.Unlock()
	if err := g.of.askInTurn(ctx, g.key, func(ctx context.Context) error {
		if _, err := m.runtime.DetachSharedMemory(ctx, &v1alpha2.DetachSharedMemoryRequest{MachineId: m.id}); err != nil {
			return err
		}
		_, err := m.runtime.AttachSharedMemory(ctx, &v1alpha2.AttachSharedMemoryRequest{MachineId: m.id, SizeBytes: d.memoryBytes()})
		return err
	}); err != nil {
		return nil, err
	}
	is, err := m.runtime.OpenSharedMemory(ctx, &v1alpha2.OpenSharedMemoryRequest{MachineId: m.id})
	if err != nil {
		return nil, err
	}
	f, err := m.take(ctx, is.GetRun(), is.GetTicket())
	if err != nil {
		return nil, err
	}
	return &computer.Memory{File: f, Path: guestMemory, Slots: d.SharedMemory.Slots, SlotBytes: d.SharedMemory.SlotBytes, Offset: is.GetOffsetBytes()}, nil
}

// connect answers a connection to a port of the guest, once a program listens on it.
func (m *reached) connect(ctx context.Context, port uint32) (*os.File, error) {
	for end := time.Now().Add(listenTime); ; {
		is, err := m.runtime.ConnectGuestPort(ctx, &v1alpha2.ConnectGuestPortRequest{MachineId: m.id, Port: port})
		if err == nil {
			return m.take(ctx, is.GetRun(), is.GetTicket())
		}
		if v1alpha2.KindOf(err) != v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED || time.Now().After(end) {
			return nil, err
		}
		select {
		case <-time.After(listenAgain):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}
