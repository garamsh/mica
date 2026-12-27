package computerfake

import (
	"encoding/binary"
	"os"
	"slices"
	"time"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	speakerv1alpha1 "github.com/garamsh/mica/lib/computerapi/speaker/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

const (
	// soundPiece is how many samples of one channel one Sound holds, and keptSound how many pieces
	// wait for a slow client.
	soundPiece = soundRate / 100
	keptSound  = 100
	// outputPiece is the most of a process's output one message holds.
	outputPiece = 32 << 10
)

// watch is what a lease that watches is sent.
type watch struct {
	kind   string
	format monitorv1alpha1.Format
	pool   *pool
	// dirty says that something changed since the last frame or tree, and whole that the next one
	// begins anew.
	dirty, whole bool
	damage       []rect
	causes       []string
	skipped      uint64

	// The speaker plays since since; made counts the pieces it made, and sounds are the positions of
	// those not sent.
	since  time.Time
	made   uint64
	sounds []uint64
}

func (w *watch) changedWhole() {
	if w.dirty {
		w.skipped++
	}
	w.dirty, w.whole = true, true
}

func (w *watch) changed(damage []rect) {
	if w.dirty {
		w.skipped++
	}
	w.dirty = true
	w.damage = append(w.damage, damage...)
}

type mediaOut struct {
	msg *computerv1alpha1.MediaMessage
	// file goes with the message.
	file *os.File
}

func (o *mediaOut) drop() {
	if o.file != nil {
		_ = o.file.Close()
	}
}

// reader is a client's read of one process's output.
type reader struct {
	p      *process
	lease  *lease
	offset uint64
}

func (c *Computer) newWatch(s *session, l *lease, r *computerv1alpha1.Acquire) (*watch, computerv1alpha1.RefusalReason, string) {
	const invalid = computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID
	const unsupported = computerv1alpha1.RefusalReason_REFUSAL_REASON_UNSUPPORTED
	w := &watch{kind: l.capability, dirty: true, whole: true, since: time.Now()}
	switch l.capability {
	case computerapi.CapabilityMonitor:
		if r.GetMonitor() == nil {
			return nil, invalid, "a watch of the monitor names its formats"
		}
		offered := monitorv1alpha1.Format_FORMAT_H264
		if s.conn.Binding() == wire.BindingUnix {
			offered = monitorv1alpha1.Format_FORMAT_XRGB8888
		}
		if !slices.Contains(r.GetMonitor().GetFormats(), offered) {
			return nil, unsupported, "no such format"
		}
		if r.GetMonitor().GetReaders() > maxReaders {
			return nil, invalid, "too many readers"
		}
		w.format = offered
		if offered == monitorv1alpha1.Format_FORMAT_XRGB8888 {
			readers := int(max(r.GetMonitor().GetReaders(), 1))
			if !c.takePool(s, readers) {
				return nil, computerv1alpha1.RefusalReason_REFUSAL_REASON_LIMIT, "too much memory for pools"
			}
			p, err := c.newPool(readers)
			if err != nil {
				return nil, unsupported, err.Error()
			}
			w.pool = p
		}
	case computerapi.CapabilitySpeaker:
		f := r.GetSpeaker().GetFormat()
		if f.GetRate() != soundRate || f.GetChannels() != 2 {
			return nil, unsupported, "no such format"
		}
	case computerapi.CapabilityElements:
		if r.GetElements() == nil {
			return nil, invalid, "a watch of the elements says so"
		}
	default:
		// The state of a pointer or keyboard comes with its control.
		return nil, unsupported, "the device is not watched"
	}
	return w, 0, ""
}

// takePool notes one more pool of s, or answers false when it may have none. One that closed still
// counts, since a client may have kept it. A session that named the role person at its upgrade may
// have one of one reader beyond the bounds.
func (c *Computer) takePool(s *session, readers int) bool {
	c.newPools = slices.DeleteFunc(c.newPools, func(p newPool) bool { return time.Since(p.at) > time.Minute })
	lately := map[bool]int{}
	for _, p := range c.newPools {
		if p.caller.same(s.caller) {
			lately[p.kept]++
		}
	}
	share := maxPoolSlots
	if c.faults[faultGivesThreePools] {
		share = 9
	}
	mine, all := readers+2, readers+2
	for _, other := range c.sessions {
		slots := other.closedSlots
		if c.faults[faultClosedPoolsAreFree] {
			slots, lately = 0, nil
		}
		for _, l := range other.leases {
			if l.watch != nil && l.watch.pool != nil {
				slots += l.watch.pool.slots
			}
		}
		all += slots
		if other.caller.same(s.caller) {
			mine += slots
		}
	}
	fits := (mine <= share && all <= maxAllPoolSlots && lately[false] < maxNewPools) || c.faults[faultBoundsNothing]
	kept := !fits && s.named == person && readers == 1 && !c.faults[faultKeepsNoRoomForAPerson] &&
		mine <= share+readers+2 && (lately[true] < maxNewPools || c.faults[faultKeptPoolsWithoutEnd])
	if fits || kept {
		c.newPools = append(c.newPools, newPool{caller: s.caller, at: time.Now(), kept: kept})
	}
	return fits || kept
}

func (c *Computer) setReaders(s *session, id uint64, r *computerv1alpha1.SetReaders) {
	l := s.leases[r.GetLease()]
	switch {
	case l == nil:
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "no such lease")
	case l.watch == nil || l.watch.pool == nil:
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_UNSUPPORTED, "the lease has no pool")
	case r.GetReaders() > maxReaders:
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "too many readers")
	case !c.takePool(s, int(max(r.GetReaders(), 1))):
		s.refuse(id, computerv1alpha1.RefusalReason_REFUSAL_REASON_LIMIT, "too much memory for pools")
	default:
		if !c.faults[faultKeepsPoolForNewReaders] {
			s.closedSlots += l.watch.pool.slots
			c.replacePool(s, l, int(max(r.GetReaders(), 1)))
		}
		s.answer(id, &computerv1alpha1.Answer{Answer: &computerv1alpha1.Answer_ReadersSet{ReadersSet: &computerv1alpha1.ReadersSet{Pool: l.watch.pool.id}}})
	}
}

func (c *Computer) replacePool(s *session, l *lease, readers int) {
	p, err := c.newPool(readers)
	if err != nil {
		return
	}
	old := l.watch.pool
	l.watch.pool = p
	l.watch.changedWhole()
	s.mediaOut = append(s.mediaOut, p.opened(l))
	c.closePool(s, old)
}

func (c *Computer) closePool(s *session, p *pool) {
	p.unmap()
	s.mediaOut = append(s.mediaOut, mediaOut{msg: &computerv1alpha1.MediaMessage{Message: &computerv1alpha1.MediaMessage_PoolClosed{PoolClosed: &computerv1alpha1.PoolClosed{Pool: p.id}}}})
	c.changed.Broadcast()
}

func (c *Computer) openMedia(conn *wire.Conn, caller Caller, r *computerv1alpha1.MediaRequest) (*session, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.sessions[r.GetOpenMedia().GetSession()]
	if s == nil || s.token != r.GetOpenMedia().GetMediaToken() || !caller.same(s.caller) {
		return nil, false
	}
	if s.media != nil {
		_ = s.media.Close()
	}
	s.media = conn
	s.mediaSeq, s.readers = map[string]uint64{}, map[string]*reader{}
	for _, out := range s.mediaOut {
		out.drop()
	}
	// A new connection is given the pools again, and begins with whole frames.
	s.mediaOut = []mediaOut{{msg: &computerv1alpha1.MediaMessage{Message: &computerv1alpha1.MediaMessage_MediaOpened{MediaOpened: &computerv1alpha1.MediaOpened{}}}}}
	for _, l := range s.leases {
		if l.watch == nil {
			continue
		}
		if !c.faults[faultNewMediaBeginsAnywhere] {
			l.watch.changedWhole()
		}
		if l.watch.pool != nil {
			clear(l.watch.pool.busy)
			s.mediaOut = append(s.mediaOut, l.watch.pool.opened(l))
		}
	}
	c.changed.Broadcast()
	return s, true
}

func (c *Computer) closeMedia(s *session, conn *wire.Conn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s.media == conn {
		s.media = nil
	}
	c.changed.Broadcast()
}

func (s *session) sendMedia(conn *wire.Conn) {
	c := s.c
	for {
		c.mu.Lock()
		var out *mediaOut
		for {
			if s.media != conn || s.ended {
				c.mu.Unlock()
				_ = conn.Close()
				return
			}
			if out = c.nextMedia(s); out != nil {
				break
			}
			c.changed.Wait()
		}
		c.mu.Unlock()
		var err error
		if out.file != nil {
			err = conn.Send(out.msg, out.file)
			_ = out.file.Close()
		} else {
			err = conn.Send(out.msg)
		}
		if err != nil {
			_ = conn.Close()
			return
		}
	}
}

func (s *session) mediaEvent(stream, source string, observation uint64, causes []string, e *computerv1alpha1.MediaEvent) *mediaOut {
	var because []*computerv1alpha1.Cause
	for _, key := range causes {
		because = append(because, &computerv1alpha1.Cause{Cause: &computerv1alpha1.Cause_Action{Action: key}})
	}
	e.Header, e.Observation = s.header(s.mediaSeq, stream, source, true, because), observation
	return &mediaOut{msg: &computerv1alpha1.MediaMessage{Message: &computerv1alpha1.MediaMessage_Event{Event: e}}}
}

// nextMedia answers what the media connection sends next, or nil.
func (c *Computer) nextMedia(s *session) *mediaOut {
	if len(s.mediaOut) > 0 {
		out := s.mediaOut[0]
		s.mediaOut = s.mediaOut[1:]
		return &out
	}
	if c.power == computerv1alpha1.Power_POWER_RUNNING {
		for _, l := range s.leases {
			if l.watch != nil {
				if out := c.nextWatched(s, l); out != nil {
					return out
				}
			}
		}
	}
	for id, r := range s.readers {
		if r.offset < r.p.base {
			r.offset = r.p.base
		}
		if data, output := r.p.from(r.offset, outputPiece); len(data) > 0 {
			at := r.offset
			r.offset += uint64(len(data))
			return s.mediaEvent(r.lease.id, computerapi.CapabilityProcess, 0, nil, &computerv1alpha1.MediaEvent{Event: &computerv1alpha1.MediaEvent_ProcessOutput{
				ProcessOutput: &computerv1alpha1.ProcessOutput{Process: r.p.id, Offset: at, Output: output, Data: data},
			}})
		}
		if r.p.end != nil {
			delete(s.readers, id)
		}
	}
	return nil
}

func (c *Computer) nextWatched(s *session, l *lease) *mediaOut {
	w := l.watch
	if w.kind == computerapi.CapabilitySpeaker {
		if len(w.sounds) == 0 {
			return nil
		}
		at := w.sounds[0]
		w.sounds = w.sounds[1:]
		return s.mediaEvent(l.id, l.capability, 0, nil, &computerv1alpha1.MediaEvent{Event: &computerv1alpha1.MediaEvent_Sound{Sound: &speakerv1alpha1.Sound{Position: at, Samples: tone(at)}}})
	}
	if !w.dirty || !c.devices[w.kind].restarts.IsZero() {
		return nil
	}
	o := &observation{sent: time.Now(), generation: c.generation, serial: c.desk.serial, size: [2]int{c.desk.width, c.desk.height}, nodes: nodes}
	e := &computerv1alpha1.MediaEvent{}
	if w.kind == computerapi.CapabilityElements {
		e.Event = &computerv1alpha1.MediaEvent_Tree{Tree: c.desk.tree()}
	} else {
		f := &monitorv1alpha1.Frame{Size: c.desk.size(), Format: w.format, Whole: true, Skipped: w.skipped}
		if !w.whole {
			for _, r := range w.damage {
				f.Damage = append(f.Damage, &monitorv1alpha1.Rect{X: uint32(r.x), Y: uint32(r.y), Width: uint32(r.w), Height: uint32(r.h)})
			}
		}
		if w.pool != nil {
			slot := w.pool.take(c.desk.pixels, c.faults[faultWritesHeldSlots])
			if slot < 0 {
				return nil
			}
			f.Stride = uint32(c.desk.width * 4)
			f.Pixels = &monitorv1alpha1.Frame_Slot{Slot: &monitorv1alpha1.Slot{Pool: w.pool.id, Slot: uint32(slot), Length: uint64(len(c.desk.pixels))}}
		} else {
			f.Pixels = &monitorv1alpha1.Frame_Data{Data: encodeH264(c.desk.pixels, c.desk.width, c.desk.height)}
		}
		o.frame = true
		e.Event = &computerv1alpha1.MediaEvent_Frame{Frame: f}
	}
	s.lastObs++
	o.id = s.lastObs
	s.observed = append(s.observed, o)
	if len(s.observed) > 128 && c.faults[faultForgetsObservations] {
		s.observed = s.observed[1:]
	}
	causes := w.causes
	w.dirty, w.whole, w.damage, w.causes, w.skipped = false, false, nil, nil, 0
	return s.mediaEvent(l.id, l.capability, o.id, causes, e)
}

// media does what a client asks on the media connection.
func (c *Computer) media(s *session, conn *wire.Conn, req *computerv1alpha1.MediaRequest) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s.media != conn || s.ended {
		return
	}
	if _, slot := req.GetRequest().(*computerv1alpha1.MediaRequest_ReleaseSlot); !slot && s.lapsed() && !c.faults[faultMediaOutlivesTheCredential] {
		s.mediaRefused(req.GetId(), refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_CREDENTIAL_EXPIRED, ""))
		return
	}
	var no *computerv1alpha1.Refusal
	switch r := req.GetRequest().(type) {
	case *computerv1alpha1.MediaRequest_ReleaseSlot:
		no = releaseSlot(s, r.ReleaseSlot)
	case *computerv1alpha1.MediaRequest_MicrophoneSound:
		no = c.takeSound(s, r.MicrophoneSound)
	case *computerv1alpha1.MediaRequest_ProcessInput:
		no = c.takeInput(s, r.ProcessInput)
	case *computerv1alpha1.MediaRequest_ReadProcess:
		no = c.readProcess(s, r.ReadProcess)
	default:
		no = refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "the request is empty")
	}
	if wire.UnknownField(req) {
		no = refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_UNKNOWN_FIELD, "")
	}
	if no != nil {
		s.mediaRefused(req.GetId(), no)
	}
	c.changed.Broadcast()
}

func (s *session) mediaRefused(id uint64, why *computerv1alpha1.Refusal) {
	s.mediaOut = append(s.mediaOut, mediaOut{msg: &computerv1alpha1.MediaMessage{Message: &computerv1alpha1.MediaMessage_MediaRefused{MediaRefused: &computerv1alpha1.MediaRefused{Id: id, Refusal: why}}}})
	s.c.changed.Broadcast()
}

func releaseSlot(s *session, r *computerv1alpha1.ReleaseSlot) *computerv1alpha1.Refusal {
	for _, l := range s.leases {
		if l.watch == nil || l.watch.pool == nil || l.watch.pool.id != r.GetPool() {
			continue
		}
		if p := l.watch.pool; !p.busy[int(r.GetSlot())] {
			return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "the slot is not held")
		}
		l.watch.pool.busy[int(r.GetSlot())] = false
		return nil
	}
	return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "no such pool")
}

func (c *Computer) takeSound(s *session, r *computerv1alpha1.MicrophoneSound) *computerv1alpha1.Refusal {
	a := s.acts[r.GetAction()]
	switch {
	case a == nil || a.speak() == nil || a.end != nil:
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "no such Speak")
	case r.GetEpoch() != s.epoch:
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_HALTED, "")
	case a.last || r.GetSound().GetPosition() != a.received || len(r.GetSound().GetSamples())%2 != 0:
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID, "the piece does not follow the one before it")
	}
	n := uint64(len(r.GetSound().GetSamples()) / 2)
	if a.received+n-a.heard > maxAhead {
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_BUSY, "too far ahead")
	}
	a.received += n
	a.last = r.GetSound().GetLast()
	return nil
}

// playSpeaker makes the sound a computer with a program that hums plays.
func (c *Computer) playSpeaker(now time.Time) {
	for _, s := range c.sessions {
		for _, l := range s.leases {
			w := l.watch
			if w == nil || w.kind != computerapi.CapabilitySpeaker {
				continue
			}
			for due := uint64(now.Sub(w.since) / (10 * time.Millisecond)); w.made < due; w.made++ {
				w.sounds = append(w.sounds, w.made*soundPiece)
				if len(w.sounds) > keptSound {
					w.sounds = w.sounds[1:]
				}
				c.changed.Broadcast()
			}
		}
	}
}

// tone is a piece of a triangle wave of 480 Hz in two channels, from the sample at.
func tone(at uint64) []byte {
	out := make([]byte, 0, soundPiece*4)
	for i := range uint64(soundPiece) {
		phase := int((at + i) % 100)
		if phase > 50 {
			phase = 100 - phase
		}
		sample := uint16(int16((phase - 25) * 200))
		out = binary.LittleEndian.AppendUint16(binary.LittleEndian.AppendUint16(out, sample), sample)
	}
	return out
}
