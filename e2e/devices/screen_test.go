//go:build devices_real

package devices

import (
	"bufio"
	"image"
	"os"
	"os/exec"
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

	"github.com/garamsh/mica/e2e/waylandwindow"
)

const (
	screenWidth  = 800
	screenHeight = 600
	windowSide   = 200
	// firstKey is how much an X key is above the evdev code of the same place.
	firstKey = 8
)

// screen is what the drivers of a monitor, a pointer and a keyboard drive, with a program's window that
// has the keyboard's focus and is seen at the top left corner.
type screen interface {
	// drive runs the driver of a device of the screen.
	drive(kind string) *driver
	// keys and buttons answer the evdev codes of the keys, and of the first three buttons, that are down.
	keys() []uint32
	buttons() []uint32
	// redraw draws parts of the window in one redraw, and returns once the server has it.
	redraw(colour uint32, parts ...image.Rectangle)

	// seen answers what the program saw of its keys, buttons and wheel since it was told to forget, in
	// their order, and text what the keys wrote.
	seen() []any
	text() string
	forget()
	// colour is what the bars were redrawn in last, and next another one for them.
	colour() uint32
	next() uint32
}

// record is what a program saw and drew.
type record struct {
	mu     sync.Mutex
	events []any

	changes uint32
}

// onEveryServer runs a test on a screen of X and on one of a Wayland compositor.
func onEveryServer(t *testing.T, test func(t *testing.T, s screen)) {
	t.Helper()
	t.Parallel()
	t.Run("x11", func(t *testing.T) {
		t.Parallel()
		test(t, startXScreen(t))
	})
	t.Run("wayland", func(t *testing.T) {
		t.Parallel()
		test(t, startWaylandScreen(t))
	})
}

// key is a key press as a program reads it: which key, the character it writes and the modifiers it
// comes with but for Shift and Lock, by the bits X and xkb have for them.
type key struct {
	code  uint32
	write rune
	with  uint32
}

// button is a button that was pressed or released, by its evdev code.
type button struct {
	code uint32
	down bool
	x, y int
}

// notch is one notch of the wheel.
type notch struct {
	way  waylandwindow.Way
	x, y int
}

func (r *record) add(event any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
}

func (r *record) seen() []any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]any(nil), r.events...)
}

func (r *record) forget() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = nil
}

func (r *record) text() string {
	var b strings.Builder
	for _, e := range r.seen() {
		if k, ok := e.(key); ok && k.write != 0 {
			b.WriteRune(k.write)
		}
	}
	return b.String()
}

func (r *record) colour() uint32 { return r.changes*0x010305 | 0x400000 }

func (r *record) next() uint32 {
	r.changes++
	return r.colour()
}

// bars are the parts of the window that a redraw changes.
var bars = []image.Rectangle{image.Rect(10, 20, 40, 50), image.Rect(60, 20, 90, 50)}

// change redraws the bars in a new colour, and returns once the next redraw is one of its own.
func change(s screen) {
	s.redraw(s.next(), bars...)
	time.Sleep(20 * time.Millisecond)
}

// xScreen is an Xvfb of a test's own.
type xScreen struct {
	record
	t       *testing.T
	display string
	conn    *xgb.Conn
	root    xproto.Window
	window  xproto.Window
	paint   xproto.Gcontext
}

func startXScreen(t *testing.T) *xScreen {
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

	return openXWindow(t, ":"+strings.TrimSpace(number), true)
}

// openXWindow opens the window on a display. One that is above goes around the window manager, which
// gives any other its place, its size and the focus.
func openXWindow(t *testing.T, display string, above bool) *xScreen {
	t.Helper()
	s := &xScreen{t: t, display: display}
	var err error
	s.conn, err = xgb.NewConnDisplay(s.display)
	require.NoError(t, err)
	t.Cleanup(s.conn.Close)
	info := xproto.Setup(s.conn).DefaultScreen(s.conn)
	s.root = info.Root
	s.window, err = xproto.NewWindowId(s.conn)
	require.NoError(t, err)
	override := uint32(0)
	if above {
		override = 1
	}
	require.NoError(t, xproto.CreateWindowChecked(s.conn, info.RootDepth, s.window, s.root, 0, 0, windowSide, windowSide, 0,
		xproto.WindowClassInputOutput, info.RootVisual, xproto.CwBackPixel|xproto.CwOverrideRedirect|xproto.CwEventMask,
		[]uint32{0, override, xproto.EventMaskKeyPress | xproto.EventMaskButtonPress | xproto.EventMaskButtonRelease}).Check())
	// Its hints say that it takes the keyboard's focus.
	hints := make([]byte, 9*4)
	hints[0], hints[4] = 1, 1
	require.NoError(t, xproto.ChangePropertyChecked(s.conn, xproto.PropModeReplace, s.window, xproto.AtomWmHints, xproto.AtomWmHints, 32, 9, hints).Check())
	require.NoError(t, xproto.MapWindowChecked(s.conn, s.window).Check())
	if above {
		require.NoError(t, xproto.SetInputFocusChecked(s.conn, xproto.InputFocusPointerRoot, s.window, xproto.TimeCurrentTime).Check())
	}
	s.paint, err = xproto.NewGcontextId(s.conn)
	require.NoError(t, err)
	require.NoError(t, xproto.CreateGCChecked(s.conn, s.paint, xproto.Drawable(s.window), 0, nil).Check())
	go s.listen()
	return s
}

// lag is how long after an event came the program looks at it.
const lag = 30 * time.Millisecond

func (s *xScreen) listen() {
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
	var turning xproto.Button
	for a := range arrivals {
		time.Sleep(time.Until(a.at.Add(lag)))
		var seen any
		switch e := a.event.(type) {
		case xproto.KeyPressEvent:
			// A program looks the character up when it reads the event, and not when the key was pressed.
			seen = key{
				code: uint32(e.Detail) - firstKey, write: s.writes(e.Detail, e.State),
				with: uint32(e.State &^ (xproto.ModMaskShift | xproto.ModMaskLock)),
			}
		case xproto.ButtonPressEvent:
			seen = button{code: buttonsOfX[e.Detail], down: true, x: int(e.EventX), y: int(e.EventY)}
			if _, ok := wheelOfX[e.Detail]; ok {
				turning, seen = e.Detail, nil
			}
		case xproto.ButtonReleaseEvent:
			seen = button{code: buttonsOfX[e.Detail], x: int(e.EventX), y: int(e.EventY)}
			// A notch is a press and a release of its button.
			if way, ok := wheelOfX[e.Detail]; ok && turning == e.Detail {
				turning, seen = 0, notch{way: way, x: int(e.EventX), y: int(e.EventY)}
			}
		}
		if seen != nil {
			s.add(seen)
		}
	}
}

// buttonsOfX are the evdev codes of X's buttons, and the buttons that are a way of the wheel.
var (
	buttonsOfX = map[xproto.Button]uint32{1: left, 2: middle, 3: right, 8: side}
	wheelOfX   = map[xproto.Button]waylandwindow.Way{4: waylandwindow.Up, 5: waylandwindow.Down, 6: waylandwindow.Left, 7: waylandwindow.Right}
)

// writes answers the character of a key by the core protocol's rules, or 0 for one that writes none.
func (s *xScreen) writes(code xproto.Keycode, state uint16) rune {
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

func (s *xScreen) redraw(colour uint32, parts ...image.Rectangle) {
	xproto.ChangeGC(s.conn, s.paint, xproto.GcForeground, []uint32{colour})
	for _, r := range parts {
		xproto.PolyFillRectangle(s.conn, xproto.Drawable(s.window), s.paint,
			[]xproto.Rectangle{{X: int16(r.Min.X), Y: int16(r.Min.Y), Width: uint16(r.Dx()), Height: uint16(r.Dy())}})
	}
	s.conn.Sync()
}

func (s *xScreen) keys() []uint32 {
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

func (s *xScreen) buttons() []uint32 {
	got, err := xproto.QueryPointer(s.conn, s.root).Reply()
	if err != nil {
		return []uint32{0}
	}
	var down []uint32
	for _, b := range []struct {
		mask uint16
		code uint32
	}{{xproto.ButtonMask1, left}, {xproto.ButtonMask3, right}, {xproto.ButtonMask2, middle}} {
		if got.Mask&b.mask != 0 {
			down = append(down, b.code)
		}
	}
	return down
}

func (s *xScreen) drive(kind string) *driver {
	s.t.Helper()
	return drive(s.t, nil, kind, "DISPLAY="+s.display)
}
