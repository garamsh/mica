package reader

import (
	"bytes"
	"slices"

	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/host/internal/devices/driver"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
)

const (
	// pixel is the bytes of a pixel in FORMAT_XRGB8888.
	pixel = 4
	// tile is the side of the squares two pictures are compared by.
	tile = 64
	// maxChanged is the most parts of a picture that are told apart; one with more changed whole.
	maxChanged = 256
)

// screen is this process's own copy of the newest picture, which the guest cannot reach. What every
// pool is given and what changed both come from it, so a client is told of the change it sees.
type screen struct {
	size *monitorv1alpha1.Size
	// pixels are the picture in rows with nothing between them, and band the rows that are compared.
	pixels, band []byte
}

// take copies a picture out of the guest's memory, and answers the parts whose pixels are not those of
// the picture before. None are answered when all of it may have changed, and same when nothing has.
// After an error there is no picture.
func (s *screen) take(m *driver.Memory, f *monitorv1alpha1.Frame) (changed []*monitorv1alpha1.Rect, same bool, err error) {
	before := s.size
	s.size = nil
	w, h := int(f.GetSize().GetWidth()), int(f.GetSize().GetHeight())
	if !proto.Equal(before, f.GetSize()) {
		s.pixels = slices.Grow(s.pixels[:0], w*h*pixel)[:w*h*pixel]
		if err := m.Copy(s.pixels, f, 0, h); err != nil {
			return nil, false, err
		}
		s.size = f.GetSize()
		return nil, false, nil
	}
	row := w * pixel
	s.band = slices.Grow(s.band[:0], tile*row)[:tile*row]
	for y := 0; y < h; y += tile {
		rows := min(tile, h-y)
		now, was := s.band[:rows*row], s.pixels[y*row:(y+rows)*row]
		if err := m.Copy(now, f, y, rows); err != nil {
			return nil, false, err
		}
		if bytes.Equal(now, was) {
			continue
		}
		above := changed
		for x := 0; x < w; x += tile {
			width := min(tile, w-x)
			if equal(now, was, row, x*pixel, (x+width)*pixel) {
				continue
			}
			if last := len(changed) - 1; last >= len(above) && int(changed[last].GetX()+changed[last].GetWidth()) == x {
				changed[last].Width += uint32(width)
				continue
			}
			changed = append(changed, &monitorv1alpha1.Rect{X: uint32(x), Y: uint32(y), Width: uint32(width), Height: uint32(rows)})
		}
		copy(was, now)
	}
	s.size = f.GetSize()
	if len(changed) > maxChanged {
		return nil, false, nil
	}
	return changed, len(changed) == 0, nil
}

// equal compares the bytes from one place to another of every row.
func equal(a, b []byte, row, from, to int) bool {
	for at := 0; at < len(a); at += row {
		if !bytes.Equal(a[at+from:at+to], b[at+from:at+to]) {
			return false
		}
	}
	return true
}
