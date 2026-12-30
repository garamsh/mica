package driverfake

import (
	"io"

	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
)

// slots is the memory frames are written to.
type slots interface {
	io.WriterAt
	io.Closer
}

// screen is a monitor's picture and the slots it is written to. For the elements it only says
// whether there is something new.
type screen struct {
	width, height int
	pixels        []byte
	changes       int
	damage        []*monitorv1alpha1.Rect
	dirty, all    bool
	skipped       uint64

	mem       slots
	pool      uint64
	slotBytes int64
	count     uint32
	busy      map[uint32]bool
}

func (s *screen) size() *monitorv1alpha1.Size {
	return &monitorv1alpha1.Size{Width: uint32(s.width), Height: uint32(s.height)}
}

func (s *screen) resize(width, height int) {
	s.width, s.height = width, height
	s.pixels = make([]byte, width*height*4)
	s.whole()
}

// whole has the next frame be the whole picture, changed or not.
func (s *screen) whole() { s.dirty, s.all, s.damage = true, true, nil }

// change paints a square, each time at another place and in another colour.
func (s *screen) change() { s.paint(uint32((s.changes+1)*16%(s.width-8)), 8) }

// paint paints one with its top left corner at a place, as far as it is in the picture.
func (s *screen) paint(left, top uint32) {
	s.changes++
	x, y := min(left, uint32(s.width-1)), min(top, uint32(s.height-1))
	r := &monitorv1alpha1.Rect{X: x, Y: y, Width: min(8, uint32(s.width)-x), Height: min(8, uint32(s.height)-y)}
	for y := r.GetY(); y < r.GetY()+r.GetHeight(); y++ {
		for x := r.GetX(); x < r.GetX()+r.GetWidth(); x++ {
			s.pixels[(int(y)*s.width+int(x))*4] = byte(s.changes)
			s.pixels[(int(y)*s.width+int(x))*4+1] = 0xff
		}
	}
	if s.dirty {
		s.skipped++
	}
	s.dirty = true
	s.damage = append(s.damage, r)
}

func (s *screen) sent() { s.dirty, s.all, s.damage, s.skipped = false, false, nil, 0 }

// give has the pictures written to new memory from now on.
func (s *screen) give(mem slots, m *driverv1alpha1.SharedMemory) {
	s.unmap()
	s.mem, s.pool, s.count, s.slotBytes, s.busy = mem, m.GetPool(), m.GetSlots(), int64(m.GetSlotBytes()), map[uint32]bool{}
}

func (s *screen) unmap() {
	if s.mem != nil {
		_ = s.mem.Close()
		s.mem = nil
	}
}

// frame writes the picture to a free slot, or answers nil when nothing changed or none is free.
func (s *screen) frame(held bool) *monitorv1alpha1.Frame {
	if !s.dirty || s.mem == nil {
		return nil
	}
	slot := uint32(0)
	for slot < s.count && s.busy[slot] {
		slot++
	}
	if slot == s.count {
		if !held {
			return nil
		}
		slot = 0
	}
	if _, err := s.mem.WriteAt(s.pixels, int64(slot)*s.slotBytes); err != nil {
		return nil
	}
	s.busy[slot] = true
	f := &monitorv1alpha1.Frame{
		Size: s.size(), Format: monitorv1alpha1.Format_FORMAT_XRGB8888, Stride: uint32(s.width * 4), Whole: true, Skipped: s.skipped,
		Pixels: &monitorv1alpha1.Frame_Slot{Slot: &monitorv1alpha1.Slot{Pool: s.pool, Slot: slot, Length: uint64(len(s.pixels))}},
	}
	if !s.all {
		f.Damage = s.damage
	}
	s.sent()
	return f
}
