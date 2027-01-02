package h264

import (
	"bytes"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/assert"
)

func noise(r *rand.Rand, pixels []byte, width, x0, y0, w, h, most int) {
	for y := y0; y < y0+h; y++ {
		for x := x0; x < x0+w; x++ {
			for c := range 3 {
				pixels[(y*width+x)*4+c] = byte(r.IntN(most))
			}
		}
	}
}

// page is a screen with a bar at its top and lines of something like text below, from one row of a long
// page on.
func page(width, height, from int) []byte {
	const bar = 32
	pixels := bytes.Repeat([]byte{255}, width*height*4)
	for y := range height {
		line := (y - bar + from) / 20
		r := rand.New(rand.NewPCG(uint64(line), uint64((y-bar+from)%20)))
		for x := range width {
			dark := y < bar || (y-bar+from)%20 < 12 && r.IntN(4) == 0
			if dark {
				copy(pixels[(y*width+x)*4:], []byte{40, 40, 40})
			}
		}
	}
	return pixels
}

func TestAPictureCostsWhatChanged(t *testing.T) {
	const width, height = 640, 480
	e := New(width, height, 1<<30)
	pixels := page(width, height, 0)
	e.Load(pixels, 0, 0, width, height)
	whole := len(e.Encode(nil, false))
	assert.Less(t, len(e.Encode(nil, false)), 100, "nothing changed")

	noise(rand.New(rand.NewPCG(1, 2)), pixels, width, 100, 100, 16, 16, 256)
	e.Load(pixels, 100, 100, 16, 16)
	assert.Less(t, len(e.Encode(nil, false)), whole/20)

	pixels = page(width, height, 0)
	e.Load(pixels, 0, 0, width, height)
	e.Encode(nil, false)
	for _, from := range []int{37, 30} {
		pixels = page(width, height, from)
		e.Load(pixels, 0, 0, width, height)
		assert.Less(t, len(e.Encode(nil, false)), whole/3, "it was scrolled")
	}
	assert.Greater(t, len(e.Encode(nil, true)), whole/2, "one that is read alone")
}

func TestAPictureThatIsTooLargeIsCoarser(t *testing.T) {
	const width, height = 320, 240
	pixels := make([]byte, width*height*4)
	noise(rand.New(rand.NewPCG(1, 2)), pixels, width, 0, 0, width, height, 256)
	size := func(most int) int {
		e := New(width, height, most)
		e.Load(pixels, 0, 0, width, height)
		return len(e.Encode(nil, false))
	}
	free := size(1 << 30)
	assert.LessOrEqual(t, size(free/3), free/3)
	assert.Positive(t, size(1), "it is written as coarse as it can be")
}

func TestTheLevelAllowsTheSize(t *testing.T) {
	for size, want := range map[[2]int]uint32{{640, 480}: 31, {1920, 1080}: 42, {3840, 2160}: 52, {16384, 64}: 60, {16384, 16384}: 62} {
		assert.Equal(t, want, (&Encoder{across: (size[0] + 15) / 16, down: (size[1] + 15) / 16}).level(), "%v", size)
	}
}
