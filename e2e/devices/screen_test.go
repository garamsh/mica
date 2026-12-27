//go:build xvfb_real

package devices

import (
	"bufio"
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
	"github.com/stretchr/testify/require"
)

const (
	screenWidth  = 800
	screenHeight = 600
	windowSide   = 200
	// firstKey is how much an X key is above the evdev code of the same place.
	firstKey = 8
)

// screen is an Xvfb of a test's own, with one window that has the keyboard's focus and is seen at the
// top left corner.
type screen struct {
	t       *testing.T
	display string
	conn    *xgb.Conn
	root    xproto.Window
	window  xproto.Window
	paint   xproto.Gcontext
	changes uint32

	mu     sync.Mutex
	events []any
}

func startScreen(t *testing.T) *screen {
	t.Helper()
	ready, says, err := os.Pipe()
	require.NoError(t, err)
	defer ready.Close()
	x := exec.Command("Xvfb", "-displayfd", "3", "-screen", "0", strconv.Itoa(screenWidth)+"x"+strconv.Itoa(screenHeight)+"x24", "-nolisten", "tcp", "-noreset")
	x.ExtraFiles = []*os.File{says}
	x.Stderr = os.Stderr
	require.NoError(t, x.Start(), "the tests need Xvfb")
	t.Cleanup(func() {
		_ = x.Process.Signal(syscall.SIGTERM)
		_ = x.Wait()
	})
	require.NoError(t, says.Close())
	number, err := bufio.NewReader(ready).ReadString('\n')
	require.NoError(t, err, "Xvfb names its display")

	s := &screen{t: t, display: ":" + strings.TrimSpace(number)}
	s.conn, err = xgb.NewConnDisplay(s.display)
	require.NoError(t, err)
	t.Cleanup(s.conn.Close)
	info := xproto.Setup(s.conn).DefaultScreen(s.conn)
	s.root = info.Root
	s.window, err = xproto.NewWindowId(s.conn)
	require.NoError(t, err)
	require.NoError(t, xproto.CreateWindowChecked(s.conn, info.RootDepth, s.window, s.root, 0, 0, windowSide, windowSide, 0,
		xproto.WindowClassInputOutput, info.RootVisual, xproto.CwBackPixel|xproto.CwOverrideRedirect|xproto.CwEventMask,
		[]uint32{0, 1, xproto.EventMaskKeyPress | xproto.EventMaskButtonPress | xproto.EventMaskButtonRelease}).Check())
	require.NoError(t, xproto.MapWindowChecked(s.conn, s.window).Check())
	require.NoError(t, xproto.SetInputFocusChecked(s.conn, xproto.InputFocusPointerRoot, s.window, xproto.TimeCurrentTime).Check())
	s.paint, err = xproto.NewGcontextId(s.conn)
	require.NoError(t, err)
	require.NoError(t, xproto.CreateGCChecked(s.conn, s.paint, xproto.Drawable(s.window), 0, nil).Check())
	go s.listen()
	return s
}

// lag is how long after an event came the program looks at it.
const lag = 30 * time.Millisecond

// key is a key press as a program reads it: which key, the character it writes and the modifiers it
// comes with but for Shift and Lock.
type key struct {
	code  uint32
	write rune
	with  uint16
}

type button struct {
	number byte
	down   bool
	x, y   int16
}

func (s *screen) listen() {
	type arrival struct {
		event xgb.Event
		at    time.Time
	}
	arrivals := make(chan arrival, 4096)
	go func() {
		defer close(arrivals)
		for {
			event, err := s.conn.WaitForEvent()
			if event == nil && err == nil {
				return
			}
			arrivals <- arrival{event, time.Now()}
		}
	}()
	for a := range arrivals {
		time.Sleep(time.Until(a.at.Add(lag)))
		var seen any
		switch e := a.event.(type) {
		case xproto.KeyPressEvent:
			// A program looks the character up when it reads the event, and not when the key was pressed.
			seen = key{
				code: uint32(e.Detail) - firstKey, write: s.writes(e.Detail, e.State),
				with: e.State &^ (xproto.ModMaskShift | xproto.ModMaskLock),
			}
		case xproto.ButtonPressEvent:
			seen = button{number: byte(e.Detail), down: true, x: e.EventX, y: e.EventY}
		case xproto.ButtonReleaseEvent:
			seen = button{number: byte(e.Detail), x: e.EventX, y: e.EventY}
		default:
			continue
		}
		s.mu.Lock()
		s.events = append(s.events, seen)
		s.mu.Unlock()
	}
}

// writes answers the character of a key by the core protocol's rules, or 0 for one that writes none.
func (s *screen) writes(code xproto.Keycode, state uint16) rune {
	got, err := xproto.GetKeyboardMapping(s.conn, code, 1).Reply()
	if err != nil || got.KeysymsPerKeycode < 2 {
		return 0
	}
	lower, upper := got.Keysyms[0], got.Keysyms[1]
	if upper == 0 {
		upper = lower
	}
	letter := lower != upper && unicode.ToUpper(character(lower)) == character(upper)
	shift := state&xproto.ModMaskShift != 0
	if letter && state&xproto.ModMaskLock != 0 {
		shift = !shift
	}
	if shift {
		return character(upper)
	}
	return character(lower)
}

func character(symbol xproto.Keysym) rune {
	switch {
	case symbol == 0xff0d:
		return '\n'
	case symbol == 0xff09:
		return '\t'
	case symbol >= 0x01000100:
		return rune(symbol - 0x01000000)
	case symbol < 0x100:
		return rune(symbol)
	}
	return 0
}

func (s *screen) seen() []any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]any(nil), s.events...)
}

func (s *screen) forget() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = nil
}

// text is what the keys that were pressed wrote.
func (s *screen) text() string {
	var b strings.Builder
	for _, e := range s.seen() {
		if k, ok := e.(key); ok && k.write != 0 {
			b.WriteRune(k.write)
		}
	}
	return b.String()
}

// change is paintBars, and returns once the redraw is one of its own.
func (s *screen) change() {
	s.paintBars(func() {})
	time.Sleep(20 * time.Millisecond)
}

// paintBars redraws a part of the window in two parts, and calls between them.
func (s *screen) paintBars(between func()) {
	s.changes++
	colour := s.changes*0x010305 | 0x400000
	xproto.ChangeGC(s.conn, s.paint, xproto.GcForeground, []uint32{colour})
	for _, x := range []int16{10, 60} {
		xproto.PolyFillRectangle(s.conn, xproto.Drawable(s.window), s.paint, []xproto.Rectangle{{X: x, Y: 20, Width: 30, Height: 30}})
		between()
	}
	s.conn.Sync()
}

// keys answers the evdev codes of the keys that are down.
func (s *screen) keys() []uint32 {
	got, err := xproto.QueryKeymap(s.conn).Reply()
	if err != nil {
		return []uint32{0}
	}
	var down []uint32
	for code := range uint32(256) {
		if got.Keys[code/8]&(1<<(code%8)) != 0 {
			down = append(down, code-firstKey)
		}
	}
	return down
}

// buttons answers the evdev codes of the first three buttons that are down.
func (s *screen) buttons() []uint32 {
	got, err := xproto.QueryPointer(s.conn, s.root).Reply()
	if err != nil {
		return []uint32{0}
	}
	var down []uint32
	for _, b := range []struct {
		mask uint16
		code uint32
	}{{xproto.ButtonMask1, 272}, {xproto.ButtonMask3, 273}, {xproto.ButtonMask2, 274}} {
		if got.Mask&b.mask != 0 {
			down = append(down, b.code)
		}
	}
	return down
}

// driver is a running mica-device-driver-unix.
type driver struct {
	cmd    *exec.Cmd
	socket string
	// log is the file that holds what the program writes to its standard error.
	log string
}

func (s *screen) drive(kind string) *driver {
	s.t.Helper()
	program := os.Getenv("MICA_DEVICE_DRIVER")
	require.NotEmpty(s.t, program, "MICA_DEVICE_DRIVER names no program: make test-devices builds it and sets it")
	// A socket's path is at most 107 bytes, and a test's own directory may be longer.
	dir, err := os.MkdirTemp("", "drv")
	require.NoError(s.t, err)
	s.t.Cleanup(func() { _ = os.RemoveAll(dir) })
	d := &driver{socket: filepath.Join(dir, "s"), log: filepath.Join(dir, "log")}
	log, err := os.Create(d.log)
	require.NoError(s.t, err)
	defer log.Close()
	name, _, _ := strings.Cut(kind, "/")
	d.cmd = exec.Command(program, name, d.socket)
	d.cmd.Env = append(os.Environ(), "DISPLAY="+s.display)
	d.cmd.Stderr = log
	require.NoError(s.t, d.cmd.Start())
	s.t.Cleanup(func() {
		_ = d.cmd.Process.Signal(syscall.SIGTERM)
		_ = d.cmd.Wait()
		if said, err := os.ReadFile(d.log); err == nil && len(said) > 0 {
			s.t.Logf("the driver of the %s said:\n%s", name, said)
		}
	})
	require.Eventually(s.t, func() bool { _, err := os.Stat(d.socket); return err == nil }, 10*time.Second, 5*time.Millisecond, "the driver listens")
	return d
}

func (d *driver) dial(ctx context.Context) (net.Conn, error) {
	return new(net.Dialer).DialContext(ctx, "unix", d.socket)
}
