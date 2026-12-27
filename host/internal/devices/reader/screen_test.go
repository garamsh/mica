package reader

import (
	"bytes"
	"io"
	"math/rand/v2"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/host/internal/devices/driver"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

// painted is a guest's memory of one slot with a picture of w times h.
type painted struct {
	w, h int
	raw  []byte
}

func paint(w, h int) *painted { return &painted{w, h, make([]byte, w*h*pixel)} }

func (p *painted) dot(x, y int) { p.raw[(y*p.w+x)*pixel]++ }

func (p *painted) take(t *testing.T, s *screen) ([]*monitorv1alpha1.Rect, bool) {
	t.Helper()
	m := &driver.Memory{Slots: 1, SlotBytes: uint64(len(p.raw)), At: bytes.NewReader(p.raw)}
	changed, same, err := s.take(m, p.frame())
	require.NoError(t, err)
	require.True(t, bytes.Equal(p.raw, s.pixels), "the copy is the picture")
	return changed, same
}

func (p *painted) frame() *monitorv1alpha1.Frame {
	return &monitorv1alpha1.Frame{
		Size: &monitorv1alpha1.Size{Width: uint32(p.w), Height: uint32(p.h)}, Stride: uint32(p.w * pixel),
		Pixels: &monitorv1alpha1.Frame_Slot{Slot: &monitorv1alpha1.Slot{}},
	}
}

func rect(x, y, w, h uint32) *monitorv1alpha1.Rect {
	return &monitorv1alpha1.Rect{X: x, Y: y, Width: w, Height: h}
}

func TestScreen_TellsWhatChangedByThePixels(t *testing.T) {
	var s screen
	p := paint(200, 130)
	changed, same := p.take(t, &s)
	assert.Empty(t, changed)
	assert.False(t, same, "all of the first may have changed")
	_, same = p.take(t, &s)
	assert.True(t, same)

	p.dot(0, 0)
	p.dot(70, 3)   // Beside it.
	p.dot(199, 0)  // Apart, in the last square, which is narrower.
	p.dot(63, 129) // In the last rows, which are fewer.
	changed, same = p.take(t, &s)
	assert.Equal(t, []*monitorv1alpha1.Rect{rect(0, 0, 128, 64), rect(192, 0, 8, 64), rect(0, 128, 64, 2)}, changed)
	assert.False(t, same)

	changed, same = paint(130, 200).take(t, &s)
	assert.Empty(t, changed)
	assert.False(t, same, "another size changes all of it")
	changed, _ = paint(200, 130).take(t, &s)
	assert.Empty(t, changed)
}

func TestScreen_MissesNoChange(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	var s screen
	p := paint(300, 200)
	p.take(t, &s)
	for range 200 {
		x, y := r.IntN(p.w), r.IntN(p.h)
		p.dot(x, y)
		changed, same := p.take(t, &s)
		require.False(t, same)
		require.Len(t, changed, 1)
		c := changed[0]
		require.True(t, int(c.GetX()) <= x && x < int(c.GetX()+c.GetWidth()) && int(c.GetY()) <= y && y < int(c.GetY()+c.GetHeight()), "%d,%d is not in %v", x, y, c)
		require.LessOrEqual(t, int(c.GetX()+c.GetWidth()), p.w)
		require.LessOrEqual(t, int(c.GetY()+c.GetHeight()), p.h)
	}
}

func TestScreen_ManyChangesAreOne(t *testing.T) {
	var s screen
	p := paint(64*40, 64*20)
	p.take(t, &s)
	for y := range 20 {
		for x := range 20 {
			p.dot(x*128, y*64)
		}
	}
	changed, same := p.take(t, &s)
	assert.Empty(t, changed)
	assert.False(t, same)
}

func TestScreen_HasNoPictureAfterAReadFailed(t *testing.T) {
	var s screen
	p := paint(100, 100)
	p.take(t, &s)
	m := &driver.Memory{Slots: 1, SlotBytes: uint64(len(p.raw)), At: bytes.NewReader(p.raw[:len(p.raw)/2])}
	_, _, err := s.take(m, p.frame())
	require.ErrorIs(t, err, io.EOF)
	changed, same := p.take(t, &s)
	assert.Empty(t, changed)
	assert.False(t, same, "what was read before the failure is compared with nothing")
}

// The link gives a picture on that it looked at just before the watch was turned off.
func TestListener_KeepsNoPictureThatComesAfterTheWatch(t *testing.T) {
	node, far := net.Pipe()
	t.Cleanup(func() { _ = node.Close() })
	go func() { _, _ = io.Copy(io.Discard, far) }()
	p, link, up := paint(4, 4), new(driver.Link), make(chan struct{})
	close(up)
	r := &reader{node: wire.NewConn(node, wire.MaxMedia), pools: map[uint64]*pool{}}
	l := &listener{r: r, link: link, up: up, memory: &driver.Memory{Slots: 1, SlotBytes: uint64(len(p.raw)), At: bytes.NewReader(p.raw)}}
	picture := &driverv1alpha1.DriverEvent{Event: &driverv1alpha1.DriverEvent_Frame{Frame: p.frame()}}

	l.Observed(picture, 0)
	assert.Nil(t, r.shown, "a picture of a watch that is off")
	r.watched = link
	l.Observed(picture, 0)
	assert.Same(t, link, r.shown, "control: one that is watched")
}
