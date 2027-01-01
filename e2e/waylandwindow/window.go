// Package waylandwindow is a program with one window over the whole output of a Wayland compositor. It
// draws rectangles, and tells of the keys, the clicks and the wheel that reach it.
package waylandwindow

import (
	"errors"
	"fmt"
	"image"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"golang.org/x/sys/unix"
)

// Key is a key that was pressed: which by its evdev code, the character it writes or 0, and the
// modifiers it comes with, by xkb's bits.
type Key struct {
	Code      uint32
	Writes    rune
	Modifiers uint32
}

// Button is a button that was pressed or released, by its evdev code, and where.
type Button struct {
	Code uint32
	Down bool
	X, Y int
}

// Way is a way the wheel turns.
type Way string

// The ways the wheel turns.
const (
	Up    Way = "up"
	Down  Way = "down"
	Left  Way = "left"
	Right Way = "right"
)

// Notch is one notch of the wheel, and where the pointer was.
type Notch struct {
	Way  Way
	X, Y int
}

// Shift and Lock are the bits of Key.Modifiers that change what a key writes.
const (
	Shift uint32 = 1 << iota
	Lock
)

// firstKey is how much a keymap's key is above the evdev code of the same place.
const firstKey = 8

const pixel = 4

// Window is the window. What it is asked for is done on the compositor's side once Sync returned.
type Window struct {
	connection *connection
	tell       func(any)

	mu      sync.Mutex
	last    object
	over    error
	ended   chan struct{}
	waiting map[object]chan struct{}

	globals map[string]global
	surface object
	parent  object // the xdg_surface
	shm     object
	seat    object
	ping    object // the xdg_wm_base
	top     object

	keyboard, pointer object
	focused, entered  bool
	keymap            string
	keys              map[uint32]symbols
	modifiers, locked uint32
	down, pressed     []uint32
	x, y              int

	width, height int
	wanted        [2]int
	sized         chan struct{}
	placed        sync.Once // closes sized once the window has the output's size
	// shown is the buffer that was given last, and buffers are all of the window's size.
	shown   *buffer
	buffers []*buffer
}

// buffer holds one picture of the window. A compositor may show it from the memory itself, so nobody
// writes to one until the compositor gave it back.
type buffer struct {
	id      object
	picture []byte
	given   bool
}

type global struct {
	name, version uint32
}

// Open shows the window on the compositor whose socket is given, or the one that WAYLAND_DISPLAY
// names. The keys, buttons and notches that reach it are told in their order, each as its own type.
func Open(socket string, tell func(event any)) (*Window, error) {
	if socket == "" {
		socket = os.Getenv("WAYLAND_DISPLAY")
	}
	if !filepath.IsAbs(socket) {
		socket = filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), socket)
	}
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return nil, err
	}
	w := &Window{
		connection: &connection{socket: conn}, tell: tell, last: display, ended: make(chan struct{}), sized: make(chan struct{}),
		waiting: map[object]chan struct{}{}, globals: map[string]global{},
	}
	go w.read()
	if err := w.show(); err != nil {
		w.Close()
		return nil, err
	}
	return w, nil
}

// Close ends the connection, and the window with it.
func (w *Window) Close() {
	_ = w.connection.socket.Close()
	<-w.ended
}

// Wait returns once the window is gone, with why.
func (w *Window) Wait() error {
	<-w.ended
	return w.over
}

func (w *Window) show() error {
	w.mu.Lock()
	registry := w.new()
	err := w.send(display, 1, registry)
	w.mu.Unlock()
	if err := errors.Join(err, w.Sync()); err != nil {
		return err
	}
	w.mu.Lock()
	compositor := w.bind(registry, "wl_compositor", 4, &err)
	w.shm = w.bind(registry, "wl_shm", 1, &err)
	w.ping = w.bind(registry, "xdg_wm_base", 1, &err)
	w.seat = w.bind(registry, "wl_seat", 5, &err)
	pointers := w.bind(registry, "zwlr_virtual_pointer_manager_v1", 1, &err)
	ask := func(of object, number uint16, arguments ...any) {
		if err == nil {
			err = w.send(of, number, arguments...)
		}
	}
	// With this one the seat keeps its pointer when a driver's ends, so the window hears of what is
	// released then, or is not.
	ask(pointers, 0, w.seat, w.new())
	w.surface, w.parent, w.top = w.new(), w.new(), w.new()
	ask(compositor, 0, w.surface)
	ask(w.ping, 2, w.parent, w.surface)
	ask(w.parent, 1, w.top)
	ask(w.top, 11, object(0))
	ask(w.surface, 6)
	w.mu.Unlock()
	if err != nil {
		return err
	}
	select {
	case <-w.sized:
		return w.Sync()
	case <-w.ended:
		return w.over
	}
}

func (w *Window) bind(registry object, name string, version uint32, err *error) object {
	got, ok := w.globals[name]
	if *err == nil && (!ok || got.version < version) {
		*err = fmt.Errorf("the compositor has no %s of version %d", name, version)
	}
	id := w.new()
	if *err == nil {
		*err = w.send(registry, 0, got.name, name, version, id)
	}
	return id
}

// new is the number of the next object, which has to be made before any later one.
func (w *Window) new() object {
	w.last++
	return w.last
}

func (w *Window) send(of object, number uint16, arguments ...any) error {
	data, files, err := request(of, number, arguments...)
	if err != nil {
		return err
	}
	_, _, err = w.connection.socket.WriteMsgUnix(data, files, nil)
	return err
}

// Sync returns once the compositor has done everything asked before, by this program and by any other
// whose request was answered, and what it told of that has been taken.
func (w *Window) Sync() error {
	done := make(chan struct{})
	w.mu.Lock()
	id := w.new()
	w.waiting[id] = done
	err := w.send(display, 0, id)
	w.mu.Unlock()
	if err != nil {
		return err
	}
	select {
	case <-done:
		return nil
	case <-w.ended:
		return w.over
	}
}

// Size is the size of the window, which is that of the output.
func (w *Window) Size() (width, height int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.width, w.height
}

// Draw draws rectangles in a colour, as 0xRRGGBB, in one redraw of the window.
func (w *Window) Draw(colour uint32, rectangles ...image.Rectangle) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.shown == nil {
		return nil
	}
	next, err := w.free()
	if err != nil {
		return err
	}
	copy(next.picture, w.shown.picture)
	for _, r := range rectangles {
		r = r.Intersect(image.Rect(0, 0, w.width, w.height))
		for y := r.Min.Y; y < r.Max.Y; y++ {
			for x := r.Min.X; x < r.Max.X; x++ {
				copy(next.picture[(y*w.width+x)*pixel:], []byte{byte(colour), byte(colour >> 8), byte(colour >> 16), 0xff})
			}
		}
		err = errors.Join(err, w.send(w.surface, 9, r.Min.X, r.Min.Y, r.Dx(), r.Dy()))
	}
	return errors.Join(err, w.give(next))
}

// give has the window show a buffer, with what was said to have changed in it.
func (w *Window) give(b *buffer) error {
	w.shown, b.given = b, true
	return errors.Join(w.send(w.surface, 1, b.id, 0, 0), w.send(w.surface, 6))
}

// free is a buffer that the compositor does not have, a new one when it has them all.
func (w *Window) free() (*buffer, error) {
	for _, b := range w.buffers {
		if !b.given {
			return b, nil
		}
	}
	length := w.width * w.height * pixel
	fd, err := unix.MemfdCreate("window", unix.MFD_CLOEXEC)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "window")
	defer file.Close()
	if err := file.Truncate(int64(length)); err != nil {
		return nil, err
	}
	picture, err := unix.Mmap(fd, 0, length, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return nil, err
	}
	raw, err := file.SyscallConn()
	if err != nil {
		return nil, err
	}
	pool, id := w.new(), w.new()
	const xrgb8888 = 1
	b := &buffer{id: id, picture: picture}
	w.buffers = append(w.buffers, b)
	return b, errors.Join(
		w.send(w.shm, 0, pool, raw, length),
		w.send(pool, 0, id, 0, w.width, w.height, w.width*pixel, xrgb8888),
		w.send(pool, 1),
	)
}

// drop gives up the memory of every buffer.
func (w *Window) drop() error {
	var err error
	for _, b := range w.buffers {
		err = errors.Join(err, unix.Munmap(b.picture))
	}
	w.shown, w.buffers = nil, nil
	return err
}

// Focused says whether the window has the keyboard and the pointer.
func (w *Window) Focused() (keyboard, pointer bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.focused, w.entered
}

// Keys are the evdev codes of the keys that are down, as the window was told.
func (w *Window) Keys() []uint32 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.down)
}

// Buttons are the evdev codes of the buttons that are down, as the window was told.
func (w *Window) Buttons() []uint32 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.pressed)
}

func (w *Window) read() {
	var err error
	for err == nil {
		var m *message
		if m, err = w.connection.receive(); err == nil {
			err = w.take(m)
		}
	}
	w.over = fmt.Errorf("the compositor: %w", err)
	_ = w.connection.socket.Close()
	close(w.ended)
	w.mu.Lock()
	defer w.mu.Unlock()
	_ = w.drop()
	w.width, w.height = 0, 0
}

// take does what one event asks for, and tells of it.
func (w *Window) take(m *message) error {
	w.mu.Lock()
	told, err := w.event(m)
	w.mu.Unlock()
	for _, event := range told {
		w.tell(event)
	}
	return err
}

func (w *Window) event(m *message) ([]any, error) {
	if done, ok := w.waiting[m.object]; ok {
		delete(w.waiting, m.object)
		close(done)
		return nil, nil
	}
	if at := slices.IndexFunc(w.buffers, func(b *buffer) bool { return b.id == m.object }); at >= 0 {
		w.buffers[at].given = false // release, its one event
		return nil, nil
	}
	switch m.object {
	case display:
		if m.event == 0 {
			of, code := m.uint32(), m.uint32()
			return nil, fmt.Errorf("error %d of object %d: %s", code, of, m.string())
		}
	case display + 1:
		if m.event == 0 {
			name, is := m.uint32(), m.string()
			w.globals[is] = global{name: name, version: m.uint32()}
		}
	case w.ping:
		return nil, w.send(w.ping, 3, m.uint32())
	case w.top:
		if m.event == 0 {
			w.wanted = [2]int{int(m.int32()), int(m.int32())}
		} else if m.event == 1 {
			return nil, io.EOF
		}
	case w.parent:
		return nil, w.configure(m.uint32())
	case w.seat:
		if m.event == 0 {
			return nil, w.has(m.uint32())
		}
	case w.keyboard:
		return w.keyboardEvent(m)
	case w.pointer:
		return w.pointerEvent(m), nil
	}
	return nil, nil
}

// configure takes the size the compositor gives the window, with nothing drawn.
func (w *Window) configure(serial uint32) error {
	if err := w.send(w.parent, 4, serial); err != nil {
		return err
	}
	width, height := w.wanted[0], w.wanted[1]
	switch {
	case width == 0 || height == 0:
		// The compositor gives a window its place, and with it the size, once it has a picture.
		width, height = 1, 1
	default:
		w.placed.Do(func() { close(w.sized) })
	}
	if width == w.width && height == w.height {
		return nil
	}
	var err error
	for _, b := range w.buffers {
		err = errors.Join(err, w.send(b.id, 0))
	}
	err = errors.Join(err, w.drop())
	w.width, w.height = width, height
	first, made := w.free()
	if err = errors.Join(err, made); err != nil {
		return err
	}
	return errors.Join(w.send(w.surface, 9, 0, 0, width, height), w.give(first))
}

// has takes and gives back the seat's pointer and keyboard as it gets and loses them.
func (w *Window) has(capabilities uint32) error {
	var err error
	if had, has := w.pointer != 0, capabilities&1 != 0; has && !had {
		w.pointer = w.new()
		err = w.send(w.seat, 0, w.pointer)
	} else if had && !has {
		err = w.send(w.pointer, 1)
		w.pointer, w.pressed, w.entered = 0, nil, false
	}
	if had, has := w.keyboard != 0, capabilities&2 != 0; has && !had {
		w.keyboard = w.new()
		err = errors.Join(err, w.send(w.seat, 1, w.keyboard))
	} else if had && !has {
		err = errors.Join(err, w.send(w.keyboard, 0))
		w.keyboard, w.down, w.focused = 0, nil, false
	}
	return err
}

func without(all []uint32, one uint32) []uint32 {
	return slices.DeleteFunc(all, func(other uint32) bool { return other == one })
}

func (w *Window) keyboardEvent(m *message) ([]any, error) {
	switch m.event {
	case 0: // keymap
		m.uint32()
		fd, err := w.connection.file()
		if err != nil {
			return nil, err
		}
		file := os.NewFile(uintptr(fd), "keymap")
		defer file.Close()
		text := make([]byte, m.uint32())
		if _, err := file.ReadAt(text, 0); err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		w.keymap, w.keys = string(text), nil
	case 1: // enter
		m.uint32()
		m.uint32()
		w.down, w.focused = nil, true
		for down := (&message{data: m.array()}); len(down.data) > 0; {
			w.down = append(w.down, down.uint32())
		}
	case 2: // leave
		w.down, w.focused = nil, false
	case 3: // key
		m.uint32()
		m.uint32()
		code, pressed := m.uint32(), m.uint32() == 1
		w.down = without(w.down, code)
		if !pressed {
			return nil, nil
		}
		w.down = append(w.down, code)
		if w.keys == nil {
			var err error
			if w.keys, err = parse(w.keymap); err != nil {
				return nil, err
			}
		}
		writes := w.keys[code].writes(w.modifiers&Shift != 0, w.locked&Lock != 0)
		return []any{Key{Code: code, Writes: writes, Modifiers: w.modifiers | w.locked}}, nil
	case 4: // modifiers
		m.uint32()
		w.modifiers = m.uint32() | m.uint32()
		w.locked = m.uint32()
	}
	return nil, nil
}

func (w *Window) pointerEvent(m *message) []any {
	at := func() { w.x, w.y = int(m.fixed()>>8), int(m.fixed()>>8) }
	switch m.event {
	case 0: // enter
		m.uint32()
		m.uint32()
		at()
		w.entered = true
	case 1: // leave
		w.pressed, w.entered = nil, false
	case 2: // motion
		m.uint32()
		at()
	case 3: // button
		m.uint32()
		m.uint32()
		code, pressed := m.uint32(), m.uint32() == 1
		w.pressed = without(w.pressed, code)
		if pressed {
			w.pressed = append(w.pressed, code)
		}
		return []any{Button{Code: code, Down: pressed, X: w.x, Y: w.y}}
	case 8: // axis_discrete
		axis, notches := m.uint32(), m.int32()
		ways := [2]Way{Up, Left}
		if notches > 0 {
			ways = [2]Way{Down, Right}
		}
		var all []any
		for range max(notches, -notches) {
			all = append(all, Notch{Way: ways[axis&1], X: w.x, Y: w.y})
		}
		return all
	}
	return nil
}
