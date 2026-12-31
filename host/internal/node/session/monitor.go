package session

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"golang.org/x/sys/unix"

	"github.com/garamsh/mica/host/internal/devices"
	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
)

const (
	// maxDamage and maxCauses bound what is gathered for a client that is slow.
	maxDamage = 64
	maxCauses = 256
	// maxWaiting and maxWaitingBytes bound the pictures in H.264 that wait for a client, about as many as
	// come in half a second. One that is given no more of them goes on with a whole one (CC-48).
	maxWaiting      = 30
	maxWaitingBytes = 4 << 20
)

// watch is what a lease that watches a device is sent. c.mu guards it.
type watch interface {
	// next answers the next message for the media connection, or nil when nothing waits.
	next(*Media) (*computerv1alpha1.MediaMessage, *os.File)
	// anew has what comes next be of now, and whole (CC-33).
	anew()
	close()
}

// watch begins the watch of l that r asks for, or answers why not.
func (s *Session) watch(l *lease, r *computerv1alpha1.Acquire) (watch, *computerv1alpha1.Refusal) {
	var w watch
	var err error
	switch l.capability {
	case computerapi.CapabilitySpeaker:
		w, err = s.watchSpeaker(l, r.GetSpeaker())
	case computerapi.CapabilityElements:
		w, err = s.watchElements(l)
	default:
		w, err = s.watchMonitor(l, r.GetMonitor())
	}
	if err != nil {
		return nil, s.c.refusedWatch(err)
	}
	return w, nil
}

// monitor answers the lease's watch of the monitor, or nil.
func (l *lease) monitor() *monitorWatch {
	w, _ := l.watch.(*monitorWatch)
	return w
}

// monitorWatch is a lease that watches the monitor. c.mu guards it.
type monitorWatch struct {
	s      *Session
	l      *lease
	on     *turnedOn
	driven devices.MonitorWatch
	closed bool
	// pool is what the latest pictures are in, nil until the first one comes.
	pool *pool
	// newest is the newest picture, until the media connection takes it. damage, causes and skipped are
	// since the one the client was given last, and all says that everything may have changed.
	newest  *devices.Frame
	damage  []*monitorv1alpha1.Rect
	all     bool
	causes  []*computerv1alpha1.Cause
	skipped uint64

	// film says that the pictures come in H.264, in no pool. Each is of the one before it, so they wait in
	// order, those of waiting, and of that many bytes. behind says that one was left out, so none is given
	// before a whole one.
	film         bool
	waiting      []waitingPicture
	waitingBytes int
	behind       bool
}

// waitingPicture is one with what is to be told of it.
type waitingPicture struct {
	frame  devices.Frame
	causes []*computerv1alpha1.Cause
}

// pool is a pool of a watch, whose file is the session's own.
type pool struct {
	id, slotBytes uint64
	slots         uint32
	file          *os.File
}

// slot is one a client holds.
type slot struct {
	pool uint64
	slot uint32
}

func (s *Session) watchMonitor(l *lease, r *monitorv1alpha1.Watch) (watch, error) {
	w := &monitorWatch{s: s, l: l, on: s.c.on, all: true}
	who := s.principal.caller()
	driven, err := w.on.driven.WatchMonitor(devices.MonitorOptions{
		Formats: slices.DeleteFunc(slices.Clone(r.GetFormats()), func(f monitorv1alpha1.Format) bool { return !readable(f, s.onHost) }), Readers: max(r.GetReaders(), 1),
		Caller: fmt.Sprintf("%q %q", who.name, who.actor), Session: s.id, ForPerson: s.named == rolePerson,
	}, w.shown)
	if err != nil {
		return nil, err
	}
	w.driven, w.film = driven, driven.Format() == monitorv1alpha1.Format_FORMAT_H264
	return w, nil
}

// readable says whether a client that is on this host or is not may be given pictures of a format: those
// in a pool need it to be.
func readable(f monitorv1alpha1.Format, onHost bool) bool {
	return onHost || f != monitorv1alpha1.Format_FORMAT_XRGB8888
}

func (c *Computer) refusedWatch(err error) *computerv1alpha1.Refusal {
	switch {
	case errors.Is(err, devices.ErrDown):
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_DEVICE_DOWN, "")
	case errors.Is(err, devices.ErrLimit):
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_LIMIT, "too much memory for pools")
	case errors.Is(err, devices.ErrFormat):
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_UNSUPPORTED, "no such format")
	}
	c.log.Error("a watch is not begun", "error", err)
	return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_DEVICE_DOWN, "")
}

// shown takes a picture of the devices. The newest takes the place of one the client was not given.
func (w *monitorWatch) shown(f devices.Frame) {
	c := w.s.c
	c.mu.Lock()
	defer c.mu.Unlock()
	if w.closed {
		return
	}
	if f.Pool != nil {
		if err := w.take(f.Pool); err != nil {
			c.log.Error("a watch ends, as its pool of pictures cannot be given to its client", "error", err)
			w.s.loseLease(w.l, computerv1alpha1.LeaseLostReason_LEASE_LOST_REASON_DEVICE_GONE)
			return
		}
	}
	if !w.film {
		w.leaveOut()
	}
	w.skipped += f.Message.GetSkipped()
	w.causes = append(w.causes, w.on.causes(w.s, f.After)...)
	w.causes = w.causes[max(len(w.causes)-maxCauses, 0):]
	if damage := f.Message.GetDamage(); len(damage) == 0 || len(w.damage)+len(damage) > maxDamage {
		w.all, w.damage = true, nil
	} else if !w.all {
		w.damage = append(w.damage, damage...)
	}
	if w.film {
		w.waitFor(f)
		return
	}
	w.newest = &f
	if !w.on.fits(f.Message.GetSize()) {
		w.leaveOut()
		return
	}
	w.s.media.look()
}

// waitFor has a picture in H.264 wait for the client, or leaves out all there are when that is too many.
func (w *monitorWatch) waitFor(f devices.Frame) {
	if w.behind && !f.Message.GetWhole() {
		w.skipped++
		return
	}
	size, fits := len(f.Message.GetData()), w.on.fits(f.Message.GetSize())
	if !fits || len(w.waiting) >= maxWaiting || w.waitingBytes+size > maxWaitingBytes {
		w.leaveOut()
		w.all, w.damage = true, nil
		if !fits || !f.Message.GetWhole() {
			w.skipped++
			w.behind = true
			w.driven.Behind()
			return
		}
	}
	// What every watch is given is not changed.
	f.Message = &monitorv1alpha1.Frame{
		Size: f.Message.GetSize(), Format: f.Message.GetFormat(), Whole: f.Message.GetWhole(), Pixels: f.Message.GetPixels(), Damage: w.damage, Skipped: w.skipped,
	}
	w.waiting = append(w.waiting, waitingPicture{frame: f, causes: w.causes})
	w.waitingBytes += size
	w.skipped, w.damage, w.all, w.causes, w.behind = 0, nil, false, nil, false
	w.s.media.look()
}

// fits says whether a picture is of the screen there is.
func (on *turnedOn) fits(size *monitorv1alpha1.Size) bool {
	now := on.sizeNow()
	return now == nil || size.GetWidth() == now.GetWidth() && size.GetHeight() == now.GetHeight()
}

// sizeNow answers the size a picture has to have, or nil while any may.
func (on *turnedOn) sizeNow() *monitorv1alpha1.Size {
	if on.size != nil && !time.Now().Before(on.sizeUntil) {
		on.size = nil
	}
	return on.size
}

// take has the watch's pictures be in p from now on, in place of the pool before it.
func (w *monitorWatch) take(p *devices.Pool) error {
	file, err := duplicate(p.File)
	if err != nil {
		return err
	}
	w.letGo()
	w.pool = &pool{id: p.ID, slotBytes: p.SlotBytes, slots: p.Slots, file: file}
	return nil
}

func duplicate(f *os.File) (*os.File, error) {
	fd, err := unix.FcntlInt(f.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("duplicate a pool's descriptor: %w", err)
	}
	return os.NewFile(uintptr(fd), f.Name()), nil
}

// letGo ends the watch's use of its pool. The client is told that it closed.
func (w *monitorWatch) letGo() {
	w.leaveOut()
	if w.pool != nil {
		_ = w.pool.file.Close()
		w.pool = nil
		w.s.media.look()
	}
}

// leaveOut gives the pictures that wait back, and counts them.
func (w *monitorWatch) leaveOut() {
	var causes []*computerv1alpha1.Cause
	for _, p := range w.waiting {
		w.skipped += p.frame.Message.GetSkipped() + 1
		causes = append(causes, p.causes...)
	}
	w.causes = append(causes, w.causes...)
	w.causes = w.causes[max(len(w.causes)-maxCauses, 0):]
	w.waiting, w.waitingBytes = nil, 0
	if w.newest == nil {
		return
	}
	at := w.newest.Message.GetSlot()
	w.driven.Release(at.GetPool(), at.GetSlot())
	w.newest = nil
	w.skipped++
}

// anew has the next picture be one from now, and everything of it be new (CC-33).
func (w *monitorWatch) anew() {
	if w.closed {
		return
	}
	w.leaveOut()
	w.all, w.damage, w.behind = true, nil, true
	w.driven.Whole()
}

func (w *monitorWatch) close() {
	if w.closed {
		return
	}
	w.letGo()
	w.closed = true
	w.driven.Close()
}

func (s *Session) setReaders(id uint64, r *computerv1alpha1.SetReaders) {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	l := s.leases[r.GetLease()]
	switch {
	case s.ended:
		return
	case l == nil:
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "no such lease")
		return
	case l.monitor() == nil || l.monitor().film:
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_UNSUPPORTED, "the lease has no pool")
		return
	case r.GetReaders() > s.c.maxReaders():
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "too many readers")
		return
	}
	w := l.monitor()
	pool, err := w.driven.SetReaders(max(r.GetReaders(), 1))
	if err != nil {
		refused := s.c.refusedWatch(err)
		s.refuse(id, refused.GetReason(), refused.GetDetail())
		return
	}
	w.letGo()
	w.all, w.damage = true, nil
	s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_ReadersSet{ReadersSet: &computerv1alpha1.ReadersSet{Pool: pool}}})
}

func (c *Computer) maxReaders() uint32 {
	return c.device(computerapi.CapabilityMonitor).detail.GetMonitor().GetMaxReaders()
}

// leaseOf answers the lease whose watch has its pictures in a pool now, or nil.
func (s *Session) leaseOf(pool uint64) *lease {
	for _, l := range s.leases {
		if w := l.monitor(); w != nil && w.pool != nil && w.pool.id == pool {
			return l
		}
	}
	return nil
}

// watched answers the next message about the session's watches, or nil: first the pools that closed, so
// that the client lets their memory go, then one that opened, then a picture in one it was given
// or what another device observed (CC-30, CC-32).
func (m *Media) watched() (*computerv1alpha1.MediaMessage, *os.File) {
	s := m.s
	for id := range m.given {
		if s.leaseOf(id) != nil {
			continue
		}
		delete(m.given, id)
		for at := range m.held {
			if at.pool == id {
				delete(m.held, at)
			}
		}
		return &computerv1alpha1.MediaMessage{Message: &computerv1alpha1.MediaMessage_PoolClosed{PoolClosed: &computerv1alpha1.PoolClosed{Pool: id}}}, nil
	}
	for _, l := range s.leases {
		if l.watch == nil {
			continue
		}
		if msg, file := l.watch.next(m); msg != nil {
			return msg, file
		}
	}
	return nil, nil
}

func (w *monitorWatch) next(m *Media) (*computerv1alpha1.MediaMessage, *os.File) {
	switch {
	case len(w.waiting) > 0:
		return m.film(w), nil
	case w.pool != nil && !m.given[w.pool.id]:
		file, err := duplicate(w.pool.file)
		if err != nil {
			w.s.c.log.Error("a pool of pictures is not given to its client", "error", err)
			return nil, nil
		}
		m.given[w.pool.id] = true
		return &computerv1alpha1.MediaMessage{Message: &computerv1alpha1.MediaMessage_PoolOpened{PoolOpened: &computerv1alpha1.PoolOpened{
			Pool: w.pool.id, Lease: w.l.id, Slots: w.pool.slots, SlotBytes: w.pool.slotBytes,
		}}}, file
	case w.newest != nil:
		return m.picture(w), nil
	}
	return nil, nil
}

// picture gives the client the picture that waits in w.
func (m *Media) picture(w *monitorWatch) *computerv1alpha1.MediaMessage {
	f := w.newest
	at := f.Message.GetSlot()
	m.held[slot{pool: at.GetPool(), slot: at.GetSlot()}] = true
	f.Message.Skipped, f.Message.Damage = w.skipped, w.damage
	msg := m.shows(w, f, w.causes)
	w.newest, w.skipped, w.damage, w.all, w.causes = nil, 0, nil, false, nil
	return msg
}

// film gives the client the first picture in H.264 that waits in w.
func (m *Media) film(w *monitorWatch) *computerv1alpha1.MediaMessage {
	p := w.waiting[0]
	w.waiting[0] = waitingPicture{}
	w.waiting = w.waiting[1:]
	w.waitingBytes -= len(p.frame.Message.GetData())
	return m.shows(w, &p.frame, p.causes)
}

func (m *Media) shows(w *monitorWatch, f *devices.Frame, causes []*computerv1alpha1.Cause) *computerv1alpha1.MediaMessage {
	return m.observed(w.l, f.GuestNs, causes, &computerv1alpha1.MediaEvent{
		Observation: m.s.seen.frame(f), Event: &computerv1alpha1.MediaEvent_Frame{Frame: f.Message},
	})
}

// observed gives the client an event of a device that l watches.
func (m *Media) observed(l *lease, at uint64, causes []*computerv1alpha1.Cause, e *computerv1alpha1.MediaEvent) *computerv1alpha1.MediaMessage {
	m.sequences[l.id]++
	e.Header = m.s.c.deviceHeader(l, m.sequences[l.id], says{guest: true, at: at}, causes)
	return &computerv1alpha1.MediaMessage{Message: &computerv1alpha1.MediaMessage_Event{Event: e}}
}

// release takes a slot back from the client (CC-31).
func (m *Media) release(r *computerv1alpha1.ReleaseSlot) *computerv1alpha1.Refusal {
	l := m.s.leaseOf(r.GetPool())
	at := slot{pool: r.GetPool(), slot: r.GetSlot()}
	switch {
	case l == nil:
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "no such pool")
	case !m.held[at]:
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "the slot is not held")
	}
	delete(m.held, at)
	l.monitor().driven.Release(at.pool, at.slot)
	return nil
}
