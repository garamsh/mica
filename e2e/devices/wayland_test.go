//go:build devices_real

package devices

import (
	"fmt"
	"image"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/e2e/waylandwindow"
)

// waylandScreen is a compositor of a test's own.
type waylandScreen struct {
	record
	t      *testing.T
	env    []string
	window *waylandwindow.Window
}

func startWaylandScreen(t *testing.T) *waylandScreen {
	t.Helper()
	// Its sockets are here, and a path of one is at most 107 bytes.
	dir, err := os.MkdirTemp("", "way")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	config := filepath.Join(dir, "config")
	require.NoError(t, os.WriteFile(config, fmt.Appendf(nil, "xwayland disable\noutput HEADLESS-1 mode --custom %dx%d@60Hz\n", screenWidth, screenHeight), 0o600))
	said, err := os.Create(filepath.Join(dir, "log"))
	require.NoError(t, err)
	defer said.Close()
	sway := exec.Command("sway", "--config", config)
	sway.Env = append(os.Environ(), "XDG_RUNTIME_DIR="+dir, "WLR_BACKENDS=headless", "WLR_RENDERER=pixman", "WLR_LIBINPUT_NO_DEVICES=1")
	sway.Stderr = said
	require.NoError(t, sway.Start(), "the tests need sway")
	t.Cleanup(func() {
		_ = sway.Process.Signal(syscall.SIGTERM)
		_ = sway.Wait()
		if text, err := os.ReadFile(said.Name()); err == nil && t.Failed() {
			t.Logf("sway said:\n%s", text)
		}
	})
	s := &waylandScreen{t: t, env: []string{"XDG_RUNTIME_DIR=" + dir, "WAYLAND_DISPLAY=wayland-1"}}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var err error
		s.window, err = waylandwindow.Open(filepath.Join(dir, "wayland-1"), s.tell)
		require.NoError(c, err)
	}, 10*time.Second, 10*time.Millisecond, "the compositor takes a window")
	t.Cleanup(s.window.Close)
	width, height := s.window.Size()
	require.Equal(t, [2]int{screenWidth, screenHeight}, [2]int{width, height}, "the window is as large as the output")
	return s
}

func (s *waylandScreen) tell(event any) {
	switch e := event.(type) {
	case waylandwindow.Key:
		s.add(key{code: e.Code, write: e.Writes, with: e.Modifiers &^ (waylandwindow.Shift | waylandwindow.Lock)})
	case waylandwindow.Button:
		s.add(button{code: e.Code, down: e.Down, x: e.X, y: e.Y})
	case waylandwindow.Notch:
		s.add(notch{way: e.Way, x: e.X, y: e.Y})
	}
}

func (s *waylandScreen) drive(kind string) *driver {
	s.t.Helper()
	d := drive(s.t, []string{"wayland"}, kind, s.env...)
	require.Eventually(s.t, func() bool {
		keys, buttons := s.window.Focused()
		return buttons && (keys || kind != keyboard) && s.window.Sync() == nil
	}, 5*time.Second, time.Millisecond, "the window has the focus")
	return d
}

func (s *waylandScreen) keys() []uint32 {
	if err := s.window.Sync(); err != nil {
		return []uint32{0}
	}
	return s.window.Keys()
}

func (s *waylandScreen) buttons() []uint32 {
	if err := s.window.Sync(); err != nil {
		return []uint32{0}
	}
	return s.window.Buttons()
}

func (s *waylandScreen) redraw(colour uint32, parts ...image.Rectangle) {
	if err := s.window.Draw(colour, parts...); err != nil {
		s.t.Errorf("draw in the window: %v", err)
	}
	_ = s.window.Sync()
}
