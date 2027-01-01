package waylandwindow

import (
	"image"
	"net"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A compositor may show a window from the memory of its buffer, where half a redraw would be a picture too.
func TestDraw_WritesToNoBufferThatTheCompositorHas(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	require.NoError(t, err)
	defer listener.Close()
	socket, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	require.NoError(t, err)
	defer socket.Close()

	w := &Window{connection: &connection{socket: socket}, sized: make(chan struct{}), last: display, wanted: [2]int{4, 4}}
	require.NoError(t, w.configure(1))
	defer func() { assert.NoError(t, w.drop()) }()
	release := func(b *buffer) {
		_, err := w.event(&message{object: b.id})
		require.NoError(t, err)
	}
	red := func(x, y int) byte { return w.shown.picture[(y*4+x)*pixel+2] }

	first := w.shown
	blank := slices.Clone(first.picture)
	require.NoError(t, w.Draw(0xff0000, image.Rect(0, 0, 1, 1)))
	second := w.shown
	assert.NotSame(t, first, second)
	assert.Equal(t, blank, first.picture)
	assert.Equal(t, byte(0xff), red(0, 0))

	release(first)
	shown := slices.Clone(second.picture)
	require.NoError(t, w.Draw(0xff0000, image.Rect(1, 1, 2, 2)))
	assert.Same(t, first, w.shown, "one that was given back is used again")
	assert.Equal(t, shown, second.picture)
	assert.Equal(t, []byte{0xff, 0xff, 0}, []byte{red(0, 0), red(1, 1), red(2, 2)}, "what was drawn before is still there")

	require.NoError(t, w.Draw(0xff0000, image.Rect(2, 2, 3, 3)))
	assert.Len(t, w.buffers, 3, "the compositor has the other two")
}
