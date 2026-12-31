package computer

import (
	"fmt"
	"os"
	"slices"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/host/internal/devices"
	"github.com/garamsh/mica/host/internal/devices/readerapi"
	"github.com/garamsh/mica/lib/computerapi"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	speakerv1alpha1 "github.com/garamsh/mica/lib/computerapi/speaker/v1alpha1"
)

const (
	// pixel is the bytes of a pixel in FORMAT_XRGB8888.
	pixel = 4
	// slotAlign is what a slot's size is a multiple of, so that a client can map one.
	slotAlign = 1 << 16
	// maxSequence is more events than a driver has in a computer's life; one above it is made up, to
	// have the numbers of trees run over.
	maxSequence = 1 << 48
)

// screenWatch is a watch of the monitor. Its fields are the Computer's mu's.
type screenWatch struct {
	c      *Computer
	opts   devices.MonitorOptions
	fn     func(devices.Frame)
	share  *share
	pool   *pool
	closed bool
	// sent is the number of the picture of its last frame.
	sent uint64
	done done
	// format is what its frames are in: those in H.264 come in no pool. waits says of such a watch that it
	// is given nothing before a whole one.
	format monitorv1alpha1.Format
	waits  bool
}

// pool is a pool the process was asked for.
type pool struct {
	id        uint64
	slotBytes uint64
	busy      []bool
	w         *screenWatch
	// file is nil until the process made the pool.
	file *os.File
	// told says that the watch was given the pool with a frame.
	told bool
}

type soundWatch struct {
	c      *Computer
	format *speakerv1alpha1.Format
	fn     func(*speakerv1alpha1.Sound)
	closed bool
}

type treeWatch struct {
	c      *Computer
	fn     func(devices.Tree)
	closed bool
	done   done
	// whole is the number of the SendWhole that the next tree has to answer, and 0 when it need not be.
	whole uint64
}

// done is the actions done since the last frame or tree of a watch.
type done struct {
	ids []uint64
	// after has for each the number of the picture there was when it ended, so that it shows on a later
	// one.
	after []uint64
	// before is above every one that was left out, and 0 when none was.
	before uint64
}

func (d *done) add(id, picture uint64) {
	d.ids, d.after = append(d.ids, id), append(d.after, picture)
	if len(d.ids) > maxAfter {
		d.before = max(d.before, d.ids[0]+1)
		d.ids, d.after = slices.Delete(d.ids, 0, 1), slices.Delete(d.after, 0, 1)
	}
}

// shownBy takes those that a picture shows.
func (d *done) shownBy(picture uint64) done {
	n := 0
	for n < len(d.after) && d.after[n] < picture {
		n++
	}
	shown := done{ids: slices.Clone(d.ids[:n]), before: d.before}
	*d = done{ids: slices.Clone(d.ids[n:]), after: slices.Clone(d.after[n:])}
	return shown
}

// due has the newest picture show all there are.
func (d *done) due(newest uint64) {
	for i := range d.after {
		d.after[i] = min(d.after[i], newest-1)
	}
}

// watch notifies a watch of something unless it is closed by then. c.mu is held.
func (c *Computer) watch(closed *bool, f func()) {
	c.notify(func() {
		c.mu.Lock()
		over := *closed
		c.mu.Unlock()
		if !over {
			f()
		}
	})
}

// WatchMonitor implements devices.Computer.
func (c *Computer) WatchMonitor(o devices.MonitorOptions, fn func(devices.Frame)) (devices.MonitorWatch, error) {
	i := slices.IndexFunc(o.Formats, func(f monitorv1alpha1.Format) bool { return slices.Contains(formats, f) })
	if i < 0 {
		return nil, devices.ErrFormat
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	d, err := c.upDevice(computerapi.CapabilityMonitor)
	if err != nil {
		return nil, err
	}
	w := &screenWatch{c: c, opts: o, fn: fn, format: o.Formats[i], waits: true}
	if w.format == monitorv1alpha1.Format_FORMAT_XRGB8888 {
		if w.share, err = c.openShare(o); err != nil {
			return nil, err
		}
	}
	c.screens = append(c.screens, w)
	if len(c.screens) == 1 {
		c.observe(d)
	}
	c.openPool(w)
	if w.share == nil {
		c.encode()
	}
	return w, nil
}

func (c *Computer) openShare(o devices.MonitorOptions) (*share, error) {
	if o.Readers == 0 || o.Readers > maxReaders {
		return nil, fmt.Errorf("%w: a pool for %d readers, of 1 to %d", devices.ErrLimit, o.Readers, maxReaders)
	}
	return c.accounts.open(o, time.Now())
}

// WatchSpeaker implements devices.Computer. A driver plays one format at a time, so while one is
// watched another is refused.
func (c *Computer) WatchSpeaker(f *speakerv1alpha1.Format, fn func(*speakerv1alpha1.Sound)) (devices.Watch, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d, err := c.upDevice(computerapi.CapabilitySpeaker)
	if err != nil {
		return nil, err
	}
	is := func(o *speakerv1alpha1.Format) bool { return proto.Equal(o, f) }
	if !slices.ContainsFunc(d.desc.GetSpeaker().GetFormats(), is) || len(c.sounds) > 0 && !is(c.sounds[0].format) {
		return nil, devices.ErrFormat
	}
	w := &soundWatch{c: c, format: proto.CloneOf(f), fn: fn}
	c.sounds = append(c.sounds, w)
	if len(c.sounds) == 1 {
		c.observe(d)
	}
	return w, nil
}

// WatchElements implements devices.Computer.
func (c *Computer) WatchElements(fn func(devices.Tree)) (devices.Watch, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d, err := c.upDevice(computerapi.CapabilityElements)
	if err != nil {
		return nil, err
	}
	w := &treeWatch{c: c, fn: fn}
	c.trees = append(c.trees, w)
	if len(c.trees) == 1 {
		c.observe(d)
	} else {
		c.wholeTree(d)
	}
	return w, nil
}

// observe has a device that is up observe or not, by whether it is watched. c.mu is held.
func (c *Computer) observe(d *device) {
	w := &driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Off{Off: &driverv1alpha1.Off{}}}
	switch d.Capability {
	case computerapi.CapabilityMonitor:
		if len(c.screens) > 0 {
			w.Watch = &driverv1alpha1.Watch_Monitor{Monitor: &monitorv1alpha1.Watch{}}
		} else {
			c.record.forget()
		}
	case computerapi.CapabilitySpeaker:
		if len(c.sounds) > 0 {
			w.Watch = &driverv1alpha1.Watch_Speaker{Speaker: &speakerv1alpha1.Watch{Format: c.sounds[0].format}}
		}
	case computerapi.CapabilityElements:
		if len(c.trees) > 0 {
			w.Watch = &driverv1alpha1.Watch_Elements{}
		}
	default:
		return
	}
	if err := d.check.Watch(w); err != nil {
		panic(err) // The kinds above are each their own device's.
	}
	c.proc.send(&readerapi.Observe{Device: d.Capability, Watch: encoded(w)})
}

// openPool asks for a pool of the watch's share, where it has one, when the monitor is up. c.mu is held.
func (c *Computer) openPool(w *screenWatch) {
	d := c.devs[computerapi.CapabilityMonitor]
	if !d.up || w.share == nil {
		return // wentUp opens it.
	}
	c.lastPool++
	bytes := uint64(d.largest.GetWidth()) * uint64(d.largest.GetHeight()) * pixel
	p := &pool{id: c.lastPool, slotBytes: (bytes + slotAlign - 1) / slotAlign * slotAlign, busy: make([]bool, w.share.slots), w: w}
	w.pool, c.pools[p.id] = p, p
	c.proc.send(&readerapi.OpenPool{Pool: p.id, Slots: w.share.slots, SlotBytes: p.slotBytes})
}

// closePool lets the watch's pool go. c.mu is held.
func (c *Computer) closePool(w *screenWatch) {
	p := w.pool
	if p == nil {
		return
	}
	w.pool = nil
	delete(c.pools, p.id)
	c.proc.send(&readerapi.ClosePool{Pool: p.id})
	if p.file != nil {
		// After the frames that name it.
		c.tell(func() { _ = p.file.Close() })
	}
}

// poolOpened takes a pool the process made. c.mu is held.
func (c *Computer) poolOpened(id uint64, files []*os.File) error {
	p := c.pools[id]
	err := func() error {
		switch {
		case len(files) != 1:
			return broken("it opened pool %d with %d descriptors", id, len(files))
		case p == nil && (id == 0 || id > c.lastPool):
			return broken("it opened pool %d, which nobody asked for", id)
		case p != nil && p.file != nil:
			return broken("it opened pool %d twice", id)
		}
		return checkPool(files[0], poolBytes(p))
	}()
	if err != nil || p == nil { // One that is closed already is on its way.
		for _, f := range files {
			_ = f.Close()
		}
		return err
	}
	p.file = files[0]
	return nil
}

func poolBytes(p *pool) uint64 {
	if p == nil {
		return 0
	}
	return uint64(len(p.busy)) * p.slotBytes
}

// checkPool checks that a descriptor is memory as large as the pool's slots, or of any size when bytes
// is 0, that nobody can resize, map to write from now on, or take a seal from. The kernel answers for
// the seals only of a memfd and of a file on tmpfs, which has none of them.
func checkPool(f *os.File, bytes uint64) error {
	const need = unix.F_SEAL_SHRINK | unix.F_SEAL_GROW | unix.F_SEAL_FUTURE_WRITE | unix.F_SEAL_SEAL
	seals, err := unix.FcntlInt(f.Fd(), unix.F_GET_SEALS, 0)
	if err != nil || seals&need != need {
		return broken("a pool has the seals %#x (%v)", seals, err)
	}
	info, err := f.Stat()
	if err != nil || bytes != 0 && uint64(info.Size()) != bytes {
		return broken("a pool is not of %d bytes (%v)", bytes, err)
	}
	return nil
}

// resized notes the size of the screen. c.mu is held.
func (c *Computer) resized(d *device, size *monitorv1alpha1.Size) {
	if proto.Equal(d.desc.GetMonitor().GetSize(), size) {
		return
	}
	c.otherScreen()
	// A new one, since Ready's may be what somebody was given.
	d.desc = proto.CloneOf(d.desc)
	d.desc.GetMonitor().Size = size
	c.change(func() { c.cfg.Listener.Resized(proto.CloneOf(size)) })
}

// observed takes an event that was checked. c.mu is held.
func (c *Computer) observed(d *device, e *driverv1alpha1.DriverEvent, same bool) error {
	if e.GetSequence() > maxSequence {
		return broken("an event has the number %d", e.GetSequence())
	}
	switch o := e.GetEvent().(type) {
	case *driverv1alpha1.DriverEvent_Frame:
		c.resized(d, o.Frame.GetSize())
		c.record.add(o.Frame, same, e.GetSequence(), e.GetHappenedNs())
	case *driverv1alpha1.DriverEvent_Sound:
		for _, w := range c.sounds {
			c.watch(&w.closed, func() { w.fn(o.Sound) })
		}
	case *driverv1alpha1.DriverEvent_Tree:
		d.lastTree = d.trees + e.GetSequence()
		c.taking += len(o.Tree.GetNodes()) * nodeCost
		picture := c.record.asOf(time.Now().Add(-time.Duration(o.Tree.GetReadNs())))
		for _, w := range c.trees {
			if e.GetAnswers() < w.whole {
				continue
			}
			w.whole = 0
			t := devices.Tree{ID: d.lastTree, Picture: picture, Message: o.Tree, After: w.done.ids, Before: w.done.before, GuestNs: e.GetHappenedNs()}
			w.done = done{}
			c.watch(&w.closed, func() { w.fn(t) })
		}
	default:
		c.notify(func() { c.cfg.Listener.State(d.Capability, e) })
	}
	return nil
}

// poolFrame takes the latest picture in a slot of a pool. c.mu is held.
func (c *Computer) poolFrame(m *readerapi.PoolFrame) error {
	p := c.pools[m.GetPool()]
	if p == nil {
		if m.GetPool() == 0 || m.GetPool() > c.lastPool {
			return broken("it wrote to pool %d, which nobody asked for", m.GetPool())
		}
		return nil // One that was closed meanwhile.
	}
	slot, size := m.GetSlot(), c.record.size
	switch {
	case p.file == nil:
		return broken("it wrote to pool %d before it opened it", p.id)
	case uint64(slot) >= uint64(len(p.busy)):
		return broken("it wrote to slot %d of %d", slot, len(p.busy))
	case p.busy[slot]:
		return broken("it wrote to slot %d, which a client has", slot)
	case size == nil:
		return broken("it wrote a picture nobody saw")
	case c.record.last < c.record.first:
		// It was asked for once more, and the screen has another size since.
		c.proc.send(&readerapi.ReleaseSlots{Pool: p.id, Slots: []uint32{slot}})
		return nil
	}
	stride := uint64(size.GetWidth()) * pixel
	// The slot holds the monitor's largest picture, which no frame is above.
	length := stride * uint64(size.GetHeight())
	p.busy[slot] = true

	w := p.w
	f := devices.Frame{Picture: c.record.last, After: w.done.ids, Before: w.done.before, GuestNs: c.record.pictures[len(c.record.pictures)-1].at, Message: &monitorv1alpha1.Frame{
		Size: size, Format: monitorv1alpha1.Format_FORMAT_XRGB8888, Stride: uint32(stride), Whole: true,
		Pixels: &monitorv1alpha1.Frame_Slot{Slot: &monitorv1alpha1.Slot{Pool: p.id, Slot: slot, Length: length}},
	}}
	f.Message.Damage, f.Message.Skipped = c.record.between(w.sent, c.record.last)
	w.sent, w.done = c.record.last, done{}
	if !p.told {
		p.told = true
		f.Pool = &devices.Pool{ID: p.id, Slots: uint32(len(p.busy)), SlotBytes: p.slotBytes, File: p.file}
	}
	c.watch(&w.closed, func() { w.fn(f) })
	return nil
}

// nameTime is how long after an action ended a picture may come that names it, before the one there is
// comes again to do so.
const nameTime = 50 * time.Millisecond

// name has the newest picture come again for the watches that were not told yet of an action that ended:
// nothing changed since, so it shows what that did.
func (c *Computer) name() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.naming = false
	again := false
	for _, w := range c.screens {
		switch {
		case len(w.done.ids) == 0:
		case w.pool != nil:
			c.proc.send(&readerapi.SendPicture{Pool: w.pool.id})
		case w.share == nil:
			w.done.due(c.record.last)
			again = true
		}
	}
	if again && c.devs[computerapi.CapabilityMonitor].up {
		c.proc.send(&readerapi.Encode{On: true, Again: true})
	}
}

func (w *screenWatch) Format() monitorv1alpha1.Format { return w.format }

// Whole implements devices.Watch. Every picture in a pool is whole, so the one there is comes again.
func (w *screenWatch) Whole() {
	w.c.mu.Lock()
	defer w.c.mu.Unlock()
	switch {
	case w.closed:
	case w.share == nil:
		w.waits = true
		w.c.encode()
	case w.pool != nil:
		w.c.proc.send(&readerapi.SendPicture{Pool: w.pool.id})
	}
}

// Close implements devices.Watch. Its share counts until its session ends.
func (w *screenWatch) Close() {
	c := w.c
	c.mu.Lock()
	defer c.mu.Unlock()
	if w.closed {
		return
	}
	w.closed = true
	c.screens = slices.DeleteFunc(c.screens, func(o *screenWatch) bool { return o == w })
	c.closePool(w)
	if w.share == nil && !c.watchesVideo() && c.devs[computerapi.CapabilityMonitor].up {
		c.proc.send(&readerapi.Encode{})
	}
	c.unwatched(computerapi.CapabilityMonitor, len(c.screens))
}

// endWatches ends what is still watched when the computer is closed, whose calls do nothing from then
// on. c.mu is held.
func (c *Computer) endWatches() {
	for _, w := range c.screens {
		w.closed = true
	}
	for _, w := range c.sounds {
		w.closed = true
	}
	for _, w := range c.trees {
		w.closed = true
	}
	c.screens, c.sounds, c.trees = nil, nil, nil
}

// unwatched has a device observe nothing once no watch is left. c.mu is held.
func (c *Computer) unwatched(capability string, left int) {
	if d := c.devs[capability]; left == 0 && d != nil && d.up {
		c.observe(d)
	}
}

// SetReaders implements devices.MonitorWatch.
func (w *screenWatch) SetReaders(readers uint32) (uint64, error) {
	c := w.c
	c.mu.Lock()
	defer c.mu.Unlock()
	if w.closed || w.share == nil {
		return 0, devices.ErrDown
	}
	if _, err := c.upDevice(computerapi.CapabilityMonitor); err != nil {
		return 0, err
	}
	o := w.opts
	o.Readers = readers
	s, err := c.openShare(o)
	if err != nil {
		return 0, err
	}
	w.opts, w.share = o, s
	c.closePool(w)
	c.openPool(w)
	return w.pool.id, nil
}

// Release implements devices.MonitorWatch.
func (w *screenWatch) Release(pool uint64, slot uint32) {
	w.c.mu.Lock()
	defer w.c.mu.Unlock()
	if p := w.pool; p != nil && p.id == pool && uint64(slot) < uint64(len(p.busy)) && p.busy[slot] {
		p.busy[slot] = false
		w.c.proc.send(&readerapi.ReleaseSlots{Pool: p.id, Slots: []uint32{slot}})
	}
}

// Whole implements devices.Watch. Sound has no whole.
func (w *soundWatch) Whole() {}

func (w *soundWatch) Close() {
	c := w.c
	c.mu.Lock()
	defer c.mu.Unlock()
	if !w.closed {
		w.closed = true
		c.sounds = slices.DeleteFunc(c.sounds, func(o *soundWatch) bool { return o == w })
		c.unwatched(computerapi.CapabilitySpeaker, len(c.sounds))
	}
}

func (w *treeWatch) Whole() {
	w.c.mu.Lock()
	defer w.c.mu.Unlock()
	if d := w.c.devs[computerapi.CapabilityElements]; !w.closed && d.up {
		w.whole = w.c.wholeTree(d)
	}
}

// wholeTree asks for a tree, which every watch is given, and answers the number of the request. c.mu is
// held.
func (c *Computer) wholeTree(d *device) uint64 {
	c.proc.send(&readerapi.SendWhole{Device: d.Capability})
	return d.check.SendWhole()
}

func (w *treeWatch) Close() {
	c := w.c
	c.mu.Lock()
	defer c.mu.Unlock()
	if !w.closed {
		w.closed = true
		c.trees = slices.DeleteFunc(c.trees, func(o *treeWatch) bool { return o == w })
		c.unwatched(computerapi.CapabilityElements, len(c.trees))
	}
}
