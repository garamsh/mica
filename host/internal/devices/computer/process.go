package computer

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/host/internal/devices"
	"github.com/garamsh/mica/host/internal/devices/driver"
	"github.com/garamsh/mica/host/internal/devices/outbox"
	"github.com/garamsh/mica/host/internal/devices/readerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

const (
	// sendTime and maxQueued bound what waits to be sent to the process.
	sendTime  = 5 * time.Second
	helloTime = 10 * time.Second
	maxQueued = 16 << 20
	// What is read of a process in a second at most, so that one a guest broke into cannot keep
	// mica-node busy; it waits above either.
	maxMessages = 20_000
	// A Link lets a driver say driver.maxBytes, 4 MiB, in a second, and a computer has six.
	maxBytes = 32 << 20
)

var (
	errAsleep = errors.New("the computer sleeps")
	// errBroken is a process that said what the program does not say, so somebody else speaks for it.
	errBroken = errors.New("the process that reads the guest is not to be trusted any more")
)

func broken(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errBroken, fmt.Sprintf(format, args...))
}

// process is the computer's process while it runs.
type process struct {
	conn net.Conn
	wire *wire.Conn
	out  *outbox.Outbox
	is   Process

	neutrals uint64 // The Computer's mu's.

	once sync.Once
	over chan struct{}
	err  error
}

// fail ends the process for a reason; the first counts. It does not wait.
func (p *process) fail(err error) {
	p.once.Do(func() {
		p.err = err
		close(p.over)
		_ = p.conn.Close()
	})
}

// run has the process run while the computer is awake.
func (c *Computer) run() {
	var again retry
	var last chan struct{}
	for {
		c.mu.Lock()
		for !c.awake && !c.closed {
			c.changed.Wait()
		}
		if c.closed {
			c.endWatches()
			c.devs = nil
			c.changed.Broadcast()
			c.mu.Unlock()
			return
		}
		woken := c.woken
		c.mu.Unlock()
		if woken != last {
			again, last = retry{}, woken
		}
		started := time.Now()
		err := c.serve()
		if errors.Is(err, errAsleep) || errors.Is(err, net.ErrClosed) {
			continue
		}
		wait, ok := again.after(time.Since(started))
		c.cfg.Log.Warn("the process that reads the computer's devices ended", "error", err, "again", ok, "wait", wait)
		if !ok {
			c.mu.Lock()
			if c.woken != woken {
				c.mu.Unlock()
				continue
			}
			c.awake = false // Until Wake.
			for _, d := range c.devs {
				d.over, d.detail = true, "the process that reads the computer's devices ended again and again"
			}
			c.mu.Unlock()
			continue
		}
		sleep(c.ctx, woken, wait)
	}
}

// sleep waits, or less when ctx ends or the computer wakes.
func sleep(ctx context.Context, woken <-chan struct{}, wait time.Duration) {
	select {
	case <-time.After(wait):
	case <-woken:
	case <-ctx.Done():
	}
}

// serve runs one process from its start to its end, and answers why it ended.
func (c *Computer) serve() error {
	conn, is, err := c.cfg.Start()
	if err != nil {
		return fmt.Errorf("start the process: %w", err)
	}
	p := &process{conn: conn, wire: wire.NewConn(conn, driver.MaxRelayed), is: is, over: make(chan struct{})}
	p.wire.TakeFiles()
	p.wire.Check(func(raw []byte) error { return driver.FewInside(raw, &readerapi.FromReader{}) })
	p.out = outbox.New(p.wire, conn, sendTime, maxQueued, nil)
	if err := p.hello(); err != nil {
		p.fail(err)
		is.Kill()
		return errors.Join(err, is.Err())
	}
	c.mu.Lock()
	c.proc = p
	if c.closed || !c.awake {
		p.fail(errAsleep)
	}
	c.mu.Unlock()

	var all sync.WaitGroup
	ctx, cancel := context.WithCancel(c.ctx)
	all.Go(func() {
		if err := p.out.Run(p.over); err != nil {
			p.fail(err)
		}
	})
	all.Go(func() { p.fail(c.read(p)) })
	for _, d := range c.devs {
		all.Go(func() { c.keep(ctx, p, d) })
	}
	<-p.over
	cancel()
	is.Kill()
	all.Wait()
	c.mu.Lock()
	for _, d := range c.devs {
		c.wentDown(d)
	}
	c.proc, c.video.data = nil, nil
	c.mu.Unlock()
	return errors.Join(p.err, is.Err())
}

// hello waits until the process says that it gave up its rights. It is given nothing before.
func (p *process) hello() error {
	if err := p.conn.SetReadDeadline(time.Now().Add(helloTime)); err != nil {
		return err
	}
	m := &readerapi.FromReader{}
	files, err := p.wire.Receive(m)
	for _, f := range files {
		_ = f.Close()
	}
	if err != nil {
		return fmt.Errorf("wait for the process: %w", err)
	}
	if m.GetHello() == nil || len(files) > 0 {
		return broken("it said a %T first", m.GetMessage())
	}
	return p.conn.SetReadDeadline(time.Time{})
}

// keep opens a device again each time its driver ends, until ctx ends or it is given up.
func (c *Computer) keep(ctx context.Context, p *process, d *device) {
	for {
		up, err := c.attach(ctx, p, d)
		if ctx.Err() != nil {
			return
		}
		c.mu.Lock()
		wait, ok := d.retry.after(up)
		d.over = !ok
		if d.detail == "" {
			d.detail = err.Error()
		}
		c.mu.Unlock()
		c.cfg.Log.Warn("the driver of a device ended", "device", d.Capability, "error", err, "again", ok, "wait", wait)
		if !ok {
			return
		}
		sleep(ctx, nil, wait) // ctx ends before a wake.
	}
}

// attach opens a device and returns once its driver ended, with how long it was up.
func (c *Computer) attach(ctx context.Context, p *process, d *device) (up time.Duration, err error) {
	c.mu.Lock()
	d.detail = ""
	c.mu.Unlock()
	conns, err := c.cfg.Guest.Open(ctx, d.Capability)
	if err != nil {
		return 0, fmt.Errorf("reach the driver: %w", err)
	}
	a, files := &readerapi.Attach{Device: d.Capability, Settings: d.Settings, SettingsSchema: d.SettingsSchema}, []*os.File{conns.Actions, conns.Stop}
	var memory *driver.Memory
	if m := conns.Memory; m != nil {
		c.mu.Lock()
		c.lastPool++ // Any number that was not used before names the guest's memory too.
		memory = &driver.Memory{Pool: c.lastPool, Path: m.Path, Slots: m.Slots, SlotBytes: m.SlotBytes}
		c.mu.Unlock()
		a.Memory = &readerapi.Memory{Pool: memory.Pool, Path: m.Path, Slots: m.Slots, SlotBytes: m.SlotBytes, Offset: m.Offset}
		files = append(files, m.File)
	}
	gone, opened := make(chan struct{}), time.Now()
	c.mu.Lock()
	d.check, d.gone, d.since = driver.NewRelayed(d.Capability, memory), gone, time.Time{}
	p.send(a, files...)
	c.mu.Unlock()

	late := time.AfterFunc(upTime, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if d.gone == gone && !d.up {
			p.fail(fmt.Errorf("the process did not say within %v whether %s is up", upTime, d.Capability))
		}
	})
	defer late.Stop()
	select {
	case <-gone:
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if d.since.IsZero() {
		return 0, fmt.Errorf("it could not be opened, %v after it was reached", time.Since(opened).Round(time.Millisecond))
	}
	return time.Since(d.since), errors.New("it ended")
}

// read takes what the process says until it ends or breaks a rule.
func (c *Computer) read(p *process) error {
	var messages, bytes int
	for second := time.Now(); ; {
		m := &readerapi.FromReader{}
		files, err := p.wire.Receive(m)
		if err != nil {
			if errors.Is(err, wire.ErrProtocol) {
				return broken("%v", err)
			}
			return fmt.Errorf("read from the process: %w", err)
		}
		c.mu.Lock()
		for len(c.tells) >= maxTold || c.telling >= maxTelling {
			c.changed.Wait()
		}
		c.taking = proto.Size(m)
		err = c.take(p, m, files)
		c.taking = 0 // Nobody was told.
		c.mu.Unlock()
		if err != nil {
			return err
		}
		messages, bytes = messages+1, bytes+proto.Size(m)
		if passed := time.Since(second); passed >= time.Second {
			messages, bytes, second = 0, 0, time.Now()
		} else if messages >= maxMessages || bytes >= maxBytes {
			select {
			case <-time.After(time.Second - passed):
			case <-p.over:
			}
		}
	}
}

// take checks a message and does what it says. c.mu is held. The files are closed unless a pool
// takes them.
func (c *Computer) take(p *process, m *readerapi.FromReader, files []*os.File) error {
	if o := m.GetPoolOpened(); o != nil {
		return c.poolOpened(o.GetPool(), files)
	}
	for _, f := range files {
		_ = f.Close()
	}
	if len(files) > 0 {
		return broken("it sent %d descriptors with a %T", len(files), m.GetMessage())
	}
	if f := m.GetPoolFrame(); f != nil {
		return c.poolFrame(f)
	}
	if e := m.GetEncoded(); e != nil {
		return c.encoded(e)
	}
	name, ok := deviceOf(m)
	d := c.devs[name]
	if !ok || d == nil || d.gone == nil {
		return broken("it sent a %T of %.64q, which is not attached", m.GetMessage(), name)
	}
	if up := m.GetUp(); up != nil {
		if d.up {
			return broken("%s came up twice", name)
		}
		ready, err := d.check.Ready(up.GetReady())
		if err != nil {
			return broken("%v", err)
		}
		c.wentUp(d, ready)
		return nil
	}
	if down := m.GetDown(); down != nil {
		d.detail = driver.Short(down.GetDetail())
		c.cfg.Log.Info("a device went down", "device", name, "detail", d.detail)
		c.wentDown(d)
		return nil
	}
	if !d.up {
		return broken("it sent a %T of %s, which is not up", m.GetMessage(), name)
	}
	switch m := m.GetMessage().(type) {
	case *readerapi.FromReader_Progress:
		pr, err := d.check.Progress(m.Progress.GetProgress())
		if err != nil {
			return broken("%v", err)
		}
		c.notify(func() { c.cfg.Listener.Progressed(pr.GetId(), pr.GetApplied()) })
	case *readerapi.FromReader_End:
		return c.ended(d, m.End.GetEnd())
	case *readerapi.FromReader_WentNeutral:
		c.notify(func() { c.cfg.Listener.WentNeutral(d.Capability) })
	case *readerapi.FromReader_IsNeutral:
		answer := d.neutrals[m.IsNeutral.GetNumber()]
		if answer == nil {
			return broken("it answers a stop %d of %s nobody asked for", m.IsNeutral.GetNumber(), name)
		}
		if m.IsNeutral.GetConfirmed() {
			delete(d.neutrals, m.IsNeutral.GetNumber())
			c.tell(func() { answer <- true })
		}
		// Else the Down that comes answers, after the ends.
	case *readerapi.FromReader_Event:
		e, err := d.check.Event(m.Event.GetEvent())
		if err != nil {
			return broken("%v", err)
		}
		if e != nil {
			return c.observed(d, e, m.Event.GetSame())
		}
	}
	return nil
}

func deviceOf(m *readerapi.FromReader) (string, bool) {
	switch m := m.GetMessage().(type) {
	case *readerapi.FromReader_Up:
		return m.Up.GetDevice(), true
	case *readerapi.FromReader_Down:
		return m.Down.GetDevice(), true
	case *readerapi.FromReader_Progress:
		return m.Progress.GetDevice(), true
	case *readerapi.FromReader_End:
		return m.End.GetDevice(), true
	case *readerapi.FromReader_WentNeutral:
		return m.WentNeutral.GetDevice(), true
	case *readerapi.FromReader_IsNeutral:
		return m.IsNeutral.GetDevice(), true
	case *readerapi.FromReader_Event:
		return m.Event.GetDevice(), true
	}
	return "", false
}

var outcomes = map[driverv1alpha1.Outcome]computerv1alpha1.Outcome{
	driverv1alpha1.Outcome_OUTCOME_UNSPECIFIED: computerv1alpha1.Outcome_OUTCOME_UNCERTAIN,
	driverv1alpha1.Outcome_OUTCOME_DONE:        computerv1alpha1.Outcome_OUTCOME_DONE,
	driverv1alpha1.Outcome_OUTCOME_FAILED:      computerv1alpha1.Outcome_OUTCOME_FAILED,
	driverv1alpha1.Outcome_OUTCOME_CANCELLED:   computerv1alpha1.Outcome_OUTCOME_CANCELLED,
	driverv1alpha1.Outcome_OUTCOME_EXPIRED:     computerv1alpha1.Outcome_OUTCOME_EXPIRED,
	// Nothing was done, since the device had let everything go.
	driverv1alpha1.Outcome_OUTCOME_OLD_EPOCH: computerv1alpha1.Outcome_OUTCOME_CANCELLED,
}

// ended takes the end of an action. c.mu is held.
func (c *Computer) ended(d *device, raw []byte) error {
	e, err := d.check.End(raw)
	if err != nil {
		return broken("%v", err)
	}
	since := c.acts[e.GetId()].picture
	delete(c.acts, e.GetId())
	if size := e.GetApplied().GetMonitor().GetSize(); size != nil {
		c.resized(d, size)
	}
	if e.GetOutcome() == driverv1alpha1.Outcome_OUTCOME_DONE {
		c.done(e.GetId(), since)
	}
	end := devices.End{ID: e.GetId(), Outcome: outcomes[e.GetOutcome()], Applied: e.GetApplied(), Detail: e.GetDetail(), FromGuest: e.GetOutcome() != driverv1alpha1.Outcome_OUTCOME_UNSPECIFIED}
	c.notify(func() { c.cfg.Listener.Ended(end) })
	return nil
}

// done has the next frame and tree of each watch name an action. An action of any device may show on
// the screen, and a driver names only its own. What it did may be on a picture that came before its end,
// one after since, and nothing changes any more. c.mu is held.
func (c *Computer) done(id, since uint64) {
	if since < c.record.last && len(c.screens) > 0 && !c.naming {
		c.naming = true
		time.AfterFunc(nameTime, c.name)
	}
	for _, w := range c.screens {
		w.done.add(id, c.record.last)
	}
	for _, w := range c.trees {
		w.done.add(id, 0)
	}
}

// send leaves a message for the process, which ends when too much waits for it.
func (p *process) send(m any, files ...*os.File) {
	if err := p.out.Put(toReader(m), files...); err != nil {
		p.fail(err)
	}
}

func toReader(m any) *readerapi.ToReader {
	switch m := m.(type) {
	case *readerapi.Attach:
		return &readerapi.ToReader{Message: &readerapi.ToReader_Attach{Attach: m}}
	case *readerapi.Observe:
		return &readerapi.ToReader{Message: &readerapi.ToReader_Observe{Observe: m}}
	case *readerapi.SendWhole:
		return &readerapi.ToReader{Message: &readerapi.ToReader_SendWhole{SendWhole: m}}
	case *readerapi.Perform:
		return &readerapi.ToReader{Message: &readerapi.ToReader_Perform{Perform: m}}
	case *readerapi.Cancel:
		return &readerapi.ToReader{Message: &readerapi.ToReader_Cancel{Cancel: m}}
	case *readerapi.MicrophoneSound:
		return &readerapi.ToReader{Message: &readerapi.ToReader_MicrophoneSound{MicrophoneSound: m}}
	case *readerapi.Neutral:
		return &readerapi.ToReader{Message: &readerapi.ToReader_Neutral{Neutral: m}}
	case *readerapi.Hold:
		return &readerapi.ToReader{Message: &readerapi.ToReader_Hold{Hold: m}}
	case *readerapi.OpenPool:
		return &readerapi.ToReader{Message: &readerapi.ToReader_OpenPool{OpenPool: m}}
	case *readerapi.ClosePool:
		return &readerapi.ToReader{Message: &readerapi.ToReader_ClosePool{ClosePool: m}}
	case *readerapi.ReleaseSlots:
		return &readerapi.ToReader{Message: &readerapi.ToReader_ReleaseSlots{ReleaseSlots: m}}
	case *readerapi.Encode:
		return &readerapi.ToReader{Message: &readerapi.ToReader_Encode{Encode: m}}
	case *readerapi.SendPicture:
		return &readerapi.ToReader{Message: &readerapi.ToReader_SendPicture{SendPicture: m}}
	}
	panic(fmt.Sprintf("%T is no message to the process", m))
}

var _ devices.Computer = (*Computer)(nil)
