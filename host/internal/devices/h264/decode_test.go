package h264

import (
	"bytes"
	"math/rand/v2"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// decoded answers the samples of every picture of a stream by ffmpeg, cropped.
func decoded(t *testing.T, stream []byte) []byte {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "ffmpeg", "-v", "warning", "-err_detect", "explode", "-f", "h264", "-i", "-", "-f", "rawvideo", "-pix_fmt", "yuv420p", "-fps_mode", "passthrough", "-")
	var out, said bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(stream), &out, &said
	require.NoError(t, cmd.Run(), "%s", said.String())
	require.Empty(t, said.String())
	return out.Bytes()
}

// shown is what a decoder has of the picture that was encoded last, by the encoder.
func (e *Encoder) shown() []byte {
	var out []byte
	stride, half := e.strides()
	for y := range e.height {
		out = append(out, e.last.y[y*stride:][:e.width]...)
	}
	for _, p := range [][]byte{e.last.u, e.last.v} {
		for y := range e.height / 2 {
			out = append(out, p[y*half:][:e.width/2]...)
		}
	}
	return out
}

func noise(r *rand.Rand, pixels []byte, width, x0, y0, w, h, most int) {
	for y := y0; y < y0+h; y++ {
		for x := x0; x < x0+w; x++ {
			for c := range 3 {
				pixels[(y*width+x)*4+c] = byte(r.IntN(most))
			}
		}
	}
}

func TestADecoderHasWhatTheEncoderHas(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for _, size := range [][2]int{{16, 16}, {2, 2}, {200, 98}, {320, 240}, {640, 530}} {
		w, h := size[0], size[1]
		e := New(w, h, 1<<30)
		pixels := make([]byte, w*h*4)
		var stream, want []byte
		for n := range 40 {
			switch n % 5 {
			case 0:
				noise(r, pixels, w, 0, 0, w, h, 1+r.IntN(256))
				e.Load(pixels, 0, 0, w, h)
			case 1, 2:
				x, y := r.IntN(w), r.IntN(h)
				pw, ph := 1+r.IntN(w-x), 1+r.IntN(h-y)
				noise(r, pixels, w, x, y, pw, ph, 1+r.IntN(256))
				e.Load(pixels, x, y, pw, ph)
			case 3:
				up := r.IntN(min(h, 100))
				copy(pixels, pixels[up*w*4:])
				e.Load(pixels, 0, 0, w, h)
			}
			stream = e.Encode(stream, n == 20)
			want = append(want, e.shown()...)
		}
		got := decoded(t, stream)
		require.Len(t, got, len(want))
		one := w * h * 3 / 2
		for n := range 40 {
			if !assert.True(t, bytes.Equal(want[n*one:(n+1)*one], got[n*one:(n+1)*one]), "%v picture %d", size, n) {
				break
			}
		}
	}
}
