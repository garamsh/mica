//go:build ffmpeg_real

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
	width, height := (e.width+1)/2, (e.height+1)/2 // Of the chroma.
	for y := range 2 * height {
		out = append(out, e.last.y[y*stride:][:2*width]...)
	}
	for _, p := range [][]byte{e.last.u, e.last.v} {
		for y := range height {
			out = append(out, p[y*half:][:width]...)
		}
	}
	return out
}

func TestADecoderHasWhatTheEncoderHas(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	// Every entry of the tables of codes is used by these pictures.
	for _, size := range [][2]int{{16, 16}, {2, 2}, {200, 98}, {101, 75}, {320, 240}, {640, 530}} {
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
		one := (w + 1) / 2 * ((h + 1) / 2) * 6
		for n := range 40 {
			if !assert.True(t, bytes.Equal(want[n*one:(n+1)*one], got[n*one:(n+1)*one]), "%v picture %d", size, n) {
				break
			}
		}
	}
}
