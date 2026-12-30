// Package reader is the program that reads what one computer's guest sends: it keeps the connections
// to the drivers of the computer's devices, checks what they say, copies their pictures out of the
// shared memory into sealed pools, and passes it on to mica-node
// (docs/architecture/device-driver.md §Who reads the guest's messages). It runs confined and holds
// nothing but what mica-node gave it, so whoever breaks in here has this computer and no other.
package reader

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/host/internal/devices/driver"
	"github.com/garamsh/mica/host/internal/devices/readerapi"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	microphonev1alpha1 "github.com/garamsh/mica/lib/computerapi/microphone/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

// openTime is how long a driver may take to be ready.
const openTime = 10 * time.Second

// reader passes messages between mica-node and the drivers. It sends to mica-node without a queue of
// its own: a driver that says more than mica-node reads waits, and with it only its own device.
type reader struct {
	node *wire.Conn
	ctx  context.Context
	all  sync.WaitGroup

	mu sync.Mutex
	// devices are those that were attached; the Link is nil until it is up.
	devices map[string]*driver.Link

	// screen guards what is below, and is held while a picture is copied and told of, so that a
	// PoolFrame comes after its picture's Event. It is taken after mu, never before.
	screen sync.Mutex
	pools  map[uint64]*pool
	// newest is the latest picture, kept for a pool that has no free slot now or is opened later. It is
	// of shown, and there is none when that is nil.
	newest screen
	shown  *driver.Link
	// watched is the monitor's while its pictures are asked for.
	watched *driver.Link
	video   video
}

// Serve serves one computer, once the process gave up its rights, until its connection to mica-node ends, and closes it.
func Serve(conn net.Conn) error {
	ctx, cancel := context.WithCancel(context.Background())
	r := &reader{node: wire.NewConn(conn, driver.MaxRelayed), ctx: ctx, devices: map[string]*driver.Link{}, pools: map[uint64]*pool{}, video: video{wake: make(chan struct{}, 1)}}
	r.node.TakeFiles()
	r.all.Go(r.film)
	err := r.serve()
	cancel()
	_ = r.node.Close()
	r.mu.Lock()
	for _, link := range r.devices {
		if link != nil {
			link.Close()
		}
	}
	r.mu.Unlock()
	r.all.Wait()
	for _, p := range r.pools {
		err = errors.Join(err, p.close())
	}
	return err
}

func (r *reader) serve() error {
	r.send(&readerapi.FromReader{Message: &readerapi.FromReader_Hello{Hello: &readerapi.Hello{}}})
	for {
		m := &readerapi.ToReader{}
		files, err := r.node.Receive(m)
		// The kernel says reset for a mica-node that ended with messages of this process unread.
		if errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read from mica-node: %w", err)
		}
		if err := r.take(m, files); err != nil {
			return err
		}
	}
}

// send tells mica-node. An error is that of a connection that ended, which serve meets too.
func (r *reader) send(m *readerapi.FromReader, files ...*os.File) { _ = r.node.Send(m, files...) }

// encoded is a message of the contract as a field. Marshal has no error for one that was decoded or
// made here.
func encoded(m proto.Message) []byte {
	b, _ := proto.Marshal(m)
	return b
}

// take does what mica-node asks. It trusts mica-node, so what does not fit ends the process. A device
// that is not up any more is asked nothing: its Down is on its way.
func (r *reader) take(m *readerapi.ToReader, files []*os.File) error {
	if a := m.GetAttach(); a != nil {
		return r.attach(a, files)
	}
	for _, f := range files {
		_ = f.Close()
	}
	switch m := m.GetMessage().(type) {
	case *readerapi.ToReader_Observe:
		w := &driverv1alpha1.Watch{}
		if err := proto.Unmarshal(m.Observe.GetWatch(), w); err != nil {
			return fmt.Errorf("decode a watch: %w", err)
		}
		return r.observe(m.Observe.GetDevice(), w)
	case *readerapi.ToReader_SendWhole:
		if link := r.link(m.SendWhole.GetDevice()); link != nil {
			_ = link.SendWhole() // ErrEnded, whose Down comes.
		}
	case *readerapi.ToReader_Perform:
		p := &driverv1alpha1.Perform{}
		if err := proto.Unmarshal(m.Perform.GetPerform(), p); err != nil {
			return fmt.Errorf("decode an action: %w", err)
		}
		r.perform(m.Perform.GetDevice(), p)
	case *readerapi.ToReader_Cancel:
		if link := r.link(m.Cancel.GetDevice()); link != nil {
			link.Cancel(m.Cancel.GetId())
		}
	case *readerapi.ToReader_MicrophoneSound:
		s := &microphonev1alpha1.Sound{}
		if err := proto.Unmarshal(m.MicrophoneSound.GetSound(), s); err != nil {
			return fmt.Errorf("decode a sound: %w", err)
		}
		if link := r.link(m.MicrophoneSound.GetDevice()); link != nil {
			if err := link.Sound(m.MicrophoneSound.GetId(), s); err != nil && !errors.Is(err, driver.ErrEnded) {
				// Samples that are missing in the middle are worse than a Speak that ends.
				link.Cancel(m.MicrophoneSound.GetId())
			}
		}
	case *readerapi.ToReader_Neutral:
		device, number := m.Neutral.GetDevice(), m.Neutral.GetNumber()
		link := r.link(device)
		r.all.Go(func() {
			confirmed := link != nil && link.Stop() == nil
			r.send(&readerapi.FromReader{Message: &readerapi.FromReader_IsNeutral{IsNeutral: &readerapi.IsNeutral{Device: device, Number: number, Confirmed: confirmed}}})
		})
	case *readerapi.ToReader_Hold:
		if link := r.link(m.Hold.GetDevice()); link != nil {
			link.Hold(m.Hold.GetHeld())
		}
	case *readerapi.ToReader_OpenPool:
		return r.openPool(m.OpenPool)
	case *readerapi.ToReader_ClosePool:
		return r.closePool(m.ClosePool.GetPool())
	case *readerapi.ToReader_ReleaseSlots:
		return r.releaseSlots(m.ReleaseSlots)
	case *readerapi.ToReader_Encode:
		r.encode(m.Encode.GetOn(), m.Encode.GetAgain())
	case *readerapi.ToReader_SendPicture:
		return r.sendPicture(m.SendPicture.GetPool())
	default:
		return errors.New("mica-node sent a message this program does not know")
	}
	return nil
}

func (r *reader) link(device string) *driver.Link {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.devices[device]
}

// guest is a descriptor of a connection to the guest as a net.Conn. The net package would ask the
// kernel what kind of socket it is, which this process may not.
type guest struct{ *os.File }

type address struct{}

func (address) Network() string    { return "guest" }
func (address) String() string     { return "guest" }
func (guest) LocalAddr() net.Addr  { return address{} }
func (guest) RemoteAddr() net.Addr { return address{} }

// waitable takes a file over as one whose reads a deadline and Close end, which needs a descriptor that
// does not block when the os.File is made.
func waitable(f *os.File) (*os.File, error) {
	defer f.Close()
	fd, err := unix.FcntlInt(f.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		return nil, errors.Join(err, unix.Close(fd))
	}
	return os.NewFile(uintptr(fd), f.Name()), nil
}

func (r *reader) attach(a *readerapi.Attach, files []*os.File) error {
	device, want := a.GetDevice(), 2
	if a.GetMemory() != nil {
		want = 3
	}
	r.mu.Lock()
	_, there := r.devices[device]
	if !there && len(files) == want {
		r.devices[device] = nil
	}
	r.mu.Unlock()
	if there || len(files) != want {
		return fmt.Errorf("mica-node attached %q, which is there: %v, with %d descriptors", device, there, len(files))
	}
	var conns [2]net.Conn
	for i := range conns {
		conn, err := waitable(files[i])
		if err != nil {
			return fmt.Errorf("take a connection to the guest: %w", err)
		}
		conns[i] = guest{conn}
	}
	l := &listener{r: r, device: device}
	cfg := driver.Config{Kind: device, Settings: a.GetSettings(), Listener: l}
	schema := a.GetSettingsSchema()
	if m := a.GetMemory(); m != nil {
		l.memory = &driver.Memory{
			Pool: m.GetPool(), Path: m.GetPath(), Slots: m.GetSlots(), SlotBytes: m.GetSlotBytes(),
			At: io.NewSectionReader(files[2], int64(m.GetOffset()), int64(m.GetSlots())*int64(m.GetSlotBytes())),
		}
		cfg.Memory = l.memory
	}
	r.all.Go(func() {
		err := checkSettings(schema, cfg.Settings)
		if err == nil {
			err = r.run(l, conns, cfg)
		} else {
			_ = errors.Join(conns[0].Close(), conns[1].Close())
		}
		if want == 3 {
			_ = files[2].Close()
		}
		r.mu.Lock()
		delete(r.devices, device)
		r.mu.Unlock()
		r.send(&readerapi.FromReader{Message: &readerapi.FromReader_Down{Down: &readerapi.Down{Device: device, Detail: driver.Short(err.Error())}}})
	})
	return nil
}

// run opens a device and returns when its driver ended and everything was told.
func (r *reader) run(l *listener, conns [2]net.Conn, cfg driver.Config) error {
	l.up = make(chan struct{})
	ctx, cancel := context.WithTimeout(r.ctx, openTime)
	link, err := driver.Open(ctx, conns[0], conns[1], cfg)
	cancel()
	if err != nil {
		return err
	}
	l.link = link
	// Before it is told of, since mica-node may ask something of it at once.
	r.mu.Lock()
	r.devices[l.device] = link
	over := r.ctx.Err() != nil
	r.mu.Unlock()
	r.send(&readerapi.FromReader{Message: &readerapi.FromReader_Up{Up: &readerapi.Up{Device: l.device, Ready: encoded(link.Ready())}}})
	close(l.up)
	if over {
		link.Close()
	}
	<-link.Done()
	r.screen.Lock()
	r.forget(link)
	if r.watched == link {
		r.watched = nil
	}
	r.screen.Unlock()
	return link.Err()
}

func (r *reader) perform(device string, p *driverv1alpha1.Perform) {
	link := r.link(device)
	if link == nil {
		return
	}
	err := link.Perform(p, p.GetValidFor().AsDuration())
	if err == nil || errors.Is(err, driver.ErrEnded) {
		return
	}
	end := &driverv1alpha1.ActionEnd{Id: p.GetId(), Outcome: driverv1alpha1.Outcome_OUTCOME_FAILED, Detail: err.Error()}
	if errors.Is(err, driver.ErrNeutral) {
		end.Outcome = driverv1alpha1.Outcome_OUTCOME_OLD_EPOCH
	}
	r.send(&readerapi.FromReader{Message: &readerapi.FromReader_End{End: &readerapi.End{Device: device, End: encoded(end)}}})
}

func (r *reader) observe(device string, w *driverv1alpha1.Watch) error {
	link := r.link(device)
	if link == nil {
		return nil
	}
	r.screen.Lock()
	defer r.screen.Unlock()
	if w.GetMonitor() != nil {
		r.watched = link
	} else if r.watched == link {
		r.watched = nil
	}
	err := link.Watch(w)
	// The picture from before is not what a new watch is to begin with.
	r.forget(link)
	switch {
	case errors.Is(err, driver.ErrEnded):
		return nil
	case errors.Is(err, driver.ErrBusy):
		// The driver does not read, and would go on with what it observed before.
		r.all.Go(link.Close)
		return nil
	}
	return err
}

// forget lets the newest picture go when it is the link's. r.screen is held.
func (r *reader) forget(link *driver.Link) {
	if r.shown == link {
		r.newest, r.shown = screen{}, nil
		r.video.all, r.video.whole = true, true
	}
}

func (r *reader) openPool(o *readerapi.OpenPool) error {
	p, file, err := newPool(o.GetPool(), o.GetSlots(), o.GetSlotBytes())
	if err != nil {
		return err
	}
	defer file.Close()
	r.screen.Lock()
	defer r.screen.Unlock()
	if r.pools[p.id] != nil {
		return errors.Join(fmt.Errorf("mica-node opened pool %d twice", p.id), p.close())
	}
	r.pools[p.id] = p
	r.send(&readerapi.FromReader{Message: &readerapi.FromReader_PoolOpened{PoolOpened: &readerapi.PoolOpened{Pool: p.id}}}, file)
	r.give(p)
	return nil
}

func (r *reader) closePool(id uint64) error {
	r.screen.Lock()
	defer r.screen.Unlock()
	p := r.pools[id]
	if p == nil {
		return fmt.Errorf("mica-node closed pool %d, which is not there", id)
	}
	delete(r.pools, id)
	return p.close()
}

func (r *reader) releaseSlots(m *readerapi.ReleaseSlots) error {
	r.screen.Lock()
	defer r.screen.Unlock()
	p := r.pools[m.GetPool()]
	if p == nil {
		return fmt.Errorf("mica-node gave back slots of pool %d, which is not there", m.GetPool())
	}
	for _, slot := range m.GetSlots() {
		if int(slot) >= len(p.busy) {
			return fmt.Errorf("mica-node gave back slot %d of %d", slot, len(p.busy))
		}
		p.busy[slot] = false
	}
	if p.waits {
		r.give(p)
	}
	return nil
}

func (r *reader) sendPicture(id uint64) error {
	r.screen.Lock()
	defer r.screen.Unlock()
	p := r.pools[id]
	if p == nil {
		return fmt.Errorf("mica-node asked for a picture in pool %d, which is not there", id)
	}
	r.give(p)
	return nil
}

// give copies the newest picture to a free slot of the pool, or has it wait for one. r.screen is held.
func (r *reader) give(p *pool) {
	if r.shown == nil {
		return // The next picture goes to every pool.
	}
	slot := p.free()
	if p.waits = slot < 0; p.waits {
		return
	}
	if uint64(len(r.newest.pixels)) > p.slotBytes {
		// The pool was made for the monitor's largest. Not waited for: this may be a call of the link.
		r.all.Go(r.shown.Close)
		return
	}
	copy(p.slot(slot), r.newest.pixels)
	p.busy[slot] = true
	r.send(&readerapi.FromReader{Message: &readerapi.FromReader_PoolFrame{PoolFrame: &readerapi.PoolFrame{Pool: p.id, Slot: uint32(slot)}}})
}

// listener tells mica-node what one driver sent.
type listener struct {
	r      *reader
	device string
	memory *driver.Memory
	// up is closed once link is set and Up was sent, which every other message comes after.
	up   chan struct{}
	link *driver.Link
	// cut says that the shared memory could not be read, after which nothing observed is told.
	cut bool
}

func (l *listener) Progressed(id uint64, applied *driverv1alpha1.Applied) {
	<-l.up
	p := &driverv1alpha1.ActionProgress{Id: id, Applied: applied}
	l.r.send(&readerapi.FromReader{Message: &readerapi.FromReader_Progress{Progress: &readerapi.Progress{Device: l.device, Progress: encoded(p)}}})
}

func (l *listener) Ended(e *driverv1alpha1.ActionEnd) {
	<-l.up
	l.r.send(&readerapi.FromReader{Message: &readerapi.FromReader_End{End: &readerapi.End{Device: l.device, End: encoded(e)}}})
}

func (l *listener) WentNeutral() {
	<-l.up
	l.r.send(&readerapi.FromReader{Message: &readerapi.FromReader_WentNeutral{WentNeutral: &readerapi.WentNeutral{Device: l.device}}})
}

// Observed leaves before out: mica-node hears of every end, and names the actions of all devices itself.
func (l *listener) Observed(e *driverv1alpha1.DriverEvent, _ uint64) {
	<-l.up
	event := func(same bool) *readerapi.FromReader {
		return &readerapi.FromReader{Message: &readerapi.FromReader_Event{Event: &readerapi.Event{Device: l.device, Event: encoded(e), Same: same}}}
	}
	frame := e.GetFrame()
	if frame == nil {
		l.r.send(event(false))
		return
	}
	if l.cut {
		return
	}
	r := l.r
	r.screen.Lock()
	defer r.screen.Unlock()
	if r.watched != l.link {
		l.link.Release(frame.GetSlot().GetSlot())
		return // The watch was turned off after the link looked.
	}
	// What the driver says of it is left out.
	changed, same, err := r.newest.take(l.memory, frame)
	l.link.Release(frame.GetSlot().GetSlot())
	if err != nil {
		l.cut, r.shown = true, nil
		r.all.Go(l.link.Close)
		return
	}
	r.shown, frame.Damage = l.link, changed
	r.video.show(e.GetSequence(), changed, same)
	r.send(event(same))
	for _, p := range r.pools {
		r.give(p)
	}
}
