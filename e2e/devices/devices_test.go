//go:build devices_real

package devices

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/computerapi"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/driver/v1alpha1/drivertest"
	keyboardv1alpha1 "github.com/garamsh/mica/lib/computerapi/keyboard/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	pointerv1alpha1 "github.com/garamsh/mica/lib/computerapi/pointer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"

	"github.com/garamsh/mica/e2e/waylandwindow"
)

const (
	monitor  = computerapi.CapabilityMonitor
	pointer  = computerapi.CapabilityPointer
	keyboard = computerapi.CapabilityKeyboard
)

// driver is a running mica-device-driver-unix.
type driver struct {
	cmd    *exec.Cmd
	socket string
	// log is the file that holds what the program writes to its standard error.
	log string
}

// drive runs the driver of a device of a server, with env added to its environment, until the test ends.
func drive(t *testing.T, server []string, kind string, env ...string) *driver {
	t.Helper()
	program := os.Getenv("MICA_DEVICE_DRIVER")
	require.NotEmpty(t, program, "MICA_DEVICE_DRIVER names no program: make test-devices builds it and sets it")
	// A socket's path is at most 107 bytes, and a test's own directory may be longer.
	dir, err := os.MkdirTemp("", "drv")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	d := &driver{socket: filepath.Join(dir, "s"), log: filepath.Join(dir, "log")}
	log, err := os.Create(d.log)
	require.NoError(t, err)
	defer log.Close()
	name, _, _ := strings.Cut(kind, "/")
	d.cmd = exec.Command(program, append(server, name, d.socket)...)
	d.cmd.Env = append(os.Environ(), env...)
	d.cmd.Stderr = log
	require.NoError(t, d.cmd.Start())
	t.Cleanup(func() {
		_ = d.cmd.Process.Signal(syscall.SIGTERM)
		_ = d.cmd.Wait()
		if said, err := os.ReadFile(d.log); err == nil && len(said) > 0 {
			t.Logf("the driver of the %s said:\n%s", name, said)
		}
	})
	require.Eventually(t, func() bool { _, err := os.Stat(d.socket); return err == nil }, 10*time.Second, 5*time.Millisecond, "the driver listens")
	return d
}

func (d *driver) dial(ctx context.Context) (net.Conn, error) {
	return new(net.Dialer).DialContext(ctx, "unix", d.socket)
}

// memory is a file both sides map, as they map the shared memory of a virtual machine.
func memory(t *testing.T, pool uint64) (*driverv1alpha1.SharedMemory, *os.File) {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "frames")
	require.NoError(t, err)
	t.Cleanup(func() { _ = file.Close() })
	m := &driverv1alpha1.SharedMemory{Pool: pool, Path: file.Name(), Slots: 3, SlotBytes: 2 << 20}
	require.NoError(t, file.Truncate(int64(m.GetSlots())*int64(m.GetSlotBytes())))
	return m, file
}

func TestTheDriversPassTheSuite(t *testing.T) {
	for _, kind := range []string{monitor, pointer, keyboard} {
		t.Run(strings.ReplaceAll(kind, "/", "-"), func(t *testing.T) {
			onEveryServer(t, func(t *testing.T, s screen) {
				held := s.keys
				if kind == pointer {
					held = s.buttons
				}
				pools := uint64(0)
				drivertest.Run(t, drivertest.Config{
					Kind: kind, Dial: s.drive(kind).dial, Change: func() { change(s) }, Held: held,
					Memory: func() (*driverv1alpha1.SharedMemory, io.ReaderAt) {
						pools++
						return memory(t, pools)
					},
				})
			})
		})
	}
}

// host is a driver's host.
type host struct {
	t       *testing.T
	kind    string
	actions *wire.Conn
	stop    *wire.Conn
	id      uint64
	file    *os.File
	// events are what came while an end was waited for.
	events []*driverv1alpha1.DriverEvent
}

// connect opens the two connections of a host.
func (d *driver) connect(t *testing.T, kind string) *host {
	t.Helper()
	h := &host{t: t, kind: kind}
	pair := uint64(time.Now().UnixNano())
	connect := func(channel driverv1alpha1.Channel) *wire.Conn {
		raw, err := d.dial(t.Context())
		require.NoError(t, err)
		conn := wire.NewConn(raw, wire.MaxDriver)
		t.Cleanup(func() { _ = conn.Close() })
		require.NoError(t, raw.SetReadDeadline(time.Now().Add(time.Minute)))
		require.NoError(t, conn.Send(&driverv1alpha1.Preamble{Kind: kind, Channel: channel, Pair: pair}))
		return conn
	}
	h.actions, h.stop = connect(driverv1alpha1.Channel_CHANNEL_ACTIONS), connect(driverv1alpha1.Channel_CHANNEL_STOP)
	return h
}

func (d *driver) open(t *testing.T, kind string) *host {
	t.Helper()
	h := d.connect(t, kind)
	open := &driverv1alpha1.Open{Settings: "{}", Epoch: 1}
	if kind == monitor {
		open.Memory, h.file = memory(t, 1)
	}
	h.send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Open{Open: open}})
	require.NotNil(t, h.receive().GetReady())
	return h
}

func (h *host) send(m *driverv1alpha1.HostMessage) {
	h.t.Helper()
	require.NoError(h.t, h.actions.Send(m))
}

func (h *host) receive() *driverv1alpha1.DriverMessage {
	h.t.Helper()
	m := &driverv1alpha1.DriverMessage{}
	_, err := h.actions.Receive(m)
	require.NoError(h.t, err)
	return m
}

func (h *host) perform(p *driverv1alpha1.Perform) uint64 {
	h.t.Helper()
	h.id++
	p.Id, p.Epoch, p.ValidFor = h.id, 1, durationpb.New(10*time.Second)
	h.send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Perform{Perform: p}})
	return h.id
}

// end waits for the end of an action, and lets the driver hear from its host meanwhile.
func (h *host) end(id uint64) *driverv1alpha1.ActionEnd {
	h.t.Helper()
	alive, over := context.WithCancel(h.t.Context())
	defer over()
	go func() {
		for alive.Err() == nil {
			_ = h.actions.Send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_KeepAlive{KeepAlive: &driverv1alpha1.KeepAlive{}}})
			time.Sleep(300 * time.Millisecond)
		}
	}()
	for {
		m := h.receive()
		if e := m.GetEvent(); e != nil {
			h.events = append(h.events, e)
		}
		if m.GetActionEnd().GetId() == id {
			return m.GetActionEnd()
		}
	}
}

func (h *host) done(p *driverv1alpha1.Perform) *driverv1alpha1.Applied {
	h.t.Helper()
	e := h.end(h.perform(p))
	require.Equal(h.t, driverv1alpha1.Outcome_OUTCOME_DONE.String(), e.GetOutcome().String(), "%s", e.GetDetail())
	return e.GetApplied()
}

func (h *host) failed(p *driverv1alpha1.Perform) {
	h.t.Helper()
	e := h.end(h.perform(p))
	require.Equal(h.t, driverv1alpha1.Outcome_OUTCOME_FAILED.String(), e.GetOutcome().String())
	require.NotEmpty(h.t, e.GetDetail())
}

func onKeyboard(a *keyboardv1alpha1.Action) *driverv1alpha1.Perform {
	return &driverv1alpha1.Perform{Action: &driverv1alpha1.Perform_Keyboard{Keyboard: a}}
}

func typing(text string) *driverv1alpha1.Perform {
	return onKeyboard(&keyboardv1alpha1.Action{Action: &keyboardv1alpha1.Action_Type{Type: &keyboardv1alpha1.Type{Text: text}}})
}

func pressing(code uint32, text string) *driverv1alpha1.Perform {
	return onKeyboard(&keyboardv1alpha1.Action{Action: &keyboardv1alpha1.Action_Press{Press: &keyboardv1alpha1.Press{Key: &keyboardv1alpha1.Key{Code: code, Text: text}}}})
}

func releasing(code uint32) *driverv1alpha1.Perform {
	return onKeyboard(&keyboardv1alpha1.Action{Action: &keyboardv1alpha1.Action_Release{Release: &keyboardv1alpha1.Release{Code: code}}})
}

func onPointer(a *pointerv1alpha1.Action) *driverv1alpha1.Perform {
	return &driverv1alpha1.Perform{Action: &driverv1alpha1.Perform_Pointer{Pointer: a}}
}

func pressingButton(code uint32) *driverv1alpha1.Perform {
	return onPointer(&pointerv1alpha1.Action{Action: &pointerv1alpha1.Action_Press{Press: &pointerv1alpha1.Press{Button: code}}})
}

const (
	leftShift, capsLock, leftCtrl, altGr = 42, 58, 29, 100
	keyQ, keyA, keyUp                    = 16, 30, 103
	left, right, middle, side            = 272, 273, 274, 275
)

// inner answers the process that is the driver itself, whose parent is its guard.
func (d *driver) inner(t *testing.T) int {
	t.Helper()
	pid := strconv.Itoa(d.cmd.Process.Pid)
	list, err := os.ReadFile("/proc/" + pid + "/task/" + pid + "/children")
	require.NoError(t, err)
	child, err := strconv.Atoi(strings.TrimSpace(string(list)))
	require.NoError(t, err, "the guard has one child")
	return child
}

// stop returns once no thread of the process runs any more. One still may when the signal was sent.
func stop(t *testing.T, process int) {
	t.Helper()
	require.NoError(t, syscall.Kill(process, syscall.SIGSTOP))
	require.Eventually(t, func() bool {
		threads, err := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/stat", process))
		for _, thread := range threads {
			// The state comes after the name, which is in brackets.
			stat, gone := os.ReadFile(thread)
			_, state, _ := strings.Cut(string(stat), ") ")
			if gone != nil || !strings.HasPrefix(state, "T") {
				return false
			}
		}
		return err == nil && len(threads) > 0
	}, 5*time.Second, time.Millisecond, "the process stops")
}

func TestNothingStaysDownWhenTheDriverOrItsGuardDies(t *testing.T) {
	for _, kind := range []string{pointer, keyboard} {
		for _, dies := range []string{"driver", "guard"} {
			t.Run(strings.ReplaceAll(kind, "/", "-")+"/"+dies, func(t *testing.T) {
				onEveryServer(t, func(t *testing.T, s screen) {
					d := s.drive(kind)
					h := d.open(t, kind)
					held := s.keys
					if kind == pointer {
						held = s.buttons
						h.done(pressingButton(left))
						h.done(pressingButton(right))
						require.ElementsMatch(t, []uint32{left, right}, held())
					} else {
						h.done(pressing(leftShift, ""))
						h.done(pressing(keyA, ""))
						require.ElementsMatch(t, []uint32{leftShift, keyA}, held())
					}
					inner := d.inner(t)
					victim := inner
					if dies == "guard" {
						victim = d.cmd.Process.Pid
					}
					require.NoError(t, syscall.Kill(victim, syscall.SIGKILL))
					require.Eventually(t, func() bool { return len(held()) == 0 }, 5*time.Second, time.Millisecond, "what was held is let go")
					require.Eventually(t, func() bool { return syscall.Kill(inner, 0) != nil }, 5*time.Second, time.Millisecond, "the driver does not outlive its guard")
				})
			})
		}
	}
}

func TestAMonitorThatCannotMapItsMemorySaysWhyToItsHostAndInItsLog(t *testing.T) {
	onEveryServer(t, func(t *testing.T, s screen) {
		d := s.drive(monitor)
		h := d.connect(t, monitor)
		// It opens and does not map.
		refused := &driverv1alpha1.SharedMemory{Pool: 1, Path: "/dev/null", Slots: 2, SlotBytes: 4 * screenWidth * screenHeight}
		h.send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Open{Open: &driverv1alpha1.Open{Settings: "{}", Epoch: 1, Memory: refused}}})
		why := h.receive().GetFault().GetDetail()
		require.Contains(t, why, "map /dev/null: ")
		said, err := os.ReadFile(d.log)
		require.NoError(t, err)
		assert.Contains(t, string(said), why)
		// The control: the same driver opens with memory that maps, and says nothing more.
		d.open(t, monitor)
		after, err := os.ReadFile(d.log)
		require.NoError(t, err)
		assert.Equal(t, string(said), string(after))
	})
}

func TestADriverThatStartsLetsGoWhatTheOneBeforeLeft(t *testing.T) {
	for _, kind := range []string{pointer, keyboard} {
		t.Run(strings.ReplaceAll(kind, "/", "-"), func(t *testing.T) {
			onEveryServer(t, func(t *testing.T, s screen) {
				d := s.drive(kind)
				h := d.open(t, kind)
				held, one, press := s.keys, uint32(keyA), pressing(keyA, "")
				if kind == pointer {
					held, one, press = s.buttons, left, pressingButton(left)
				}
				h.done(press)
				require.Equal(t, []uint32{one}, held())
				inner := d.inner(t)
				// Both die at once. It is the guard that stands still for it: a stopped driver would go on
				// once its guard died, as the system has it for a group that nobody is left to continue.
				stop(t, d.cmd.Process.Pid)
				require.NoError(t, syscall.Kill(inner, syscall.SIGKILL))
				require.NoError(t, syscall.Kill(d.cmd.Process.Pid, syscall.SIGKILL))
				time.Sleep(200 * time.Millisecond)
				if _, compositor := s.(*waylandScreen); compositor && kind == keyboard {
					// A compositor's keys belong to the keyboard that pressed them, and go with it.
					require.Empty(t, held())
				} else {
					require.Equal(t, []uint32{one}, held(), "nobody was there to let go")
				}
				s.drive(kind).open(t, kind)
				require.Empty(t, held(), "nothing is down once a host is served")
			})
		})
	}
}

func TestAProgramReadsTheTextThatWasTyped(t *testing.T) {
	onEveryServer(t, func(t *testing.T, s screen) {
		h := s.drive(keyboard).open(t, keyboard)
		// More characters than a layout has empty keys, so that keys are used again.
		var many strings.Builder
		for r := range 300 {
			many.WriteRune(rune(0xac00 + 7*r))
		}
		typed := func(text, want string) {
			t.Helper()
			s.forget()
			assert.Equal(t, uint32(len(text)), h.done(typing(text)).GetKeyboard().GetTextBytes())
			require.Eventually(t, func() bool { return len(s.text()) >= len(want) }, 10*time.Second, time.Millisecond)
			assert.Equal(t, want, s.text())
		}
		mixed := "Hello, World! ~{}|\\\t안녕하세요 Жж ñÑ ß €\n"
		typed(mixed, mixed)
		typed(many.String(), many.String())
		typed("a\r\nb\rc", "a\nb\nc")

		h.done(pressing(leftShift, ""))
		h.done(pressing(leftCtrl, ""))
		typed("aB1 가", "aB1 가")
		assert.ElementsMatch(t, []uint32{leftShift, leftCtrl}, s.keys(), "what was held is held again")
		h.done(releasing(leftShift))
		h.done(releasing(leftCtrl))
		h.done(pressing(capsLock, ""))
		h.done(releasing(capsLock))
		typed("aB1 жЖ", "aB1 жЖ")

		s.forget()
		h.failed(typing("a\a"))
		h.failed(typing(strings.Repeat("a", 4097)))
		assert.Empty(t, s.text(), "nothing of a text that cannot be typed is typed")
	})
}

func TestAKeyWritesWhatTheClientMeansByIt(t *testing.T) {
	onEveryServer(t, func(t *testing.T, s screen) {
		h := s.drive(keyboard).open(t, keyboard)
		press := func(code uint32, text string) key {
			t.Helper()
			s.forget()
			h.done(pressing(code, text))
			var got []key
			require.Eventually(t, func() bool {
				got = nil
				for _, e := range s.seen() {
					if k, ok := e.(key); ok && k.code != altGr && k.code != leftShift {
						got = append(got, k)
					}
				}
				return len(got) == 1
			}, 5*time.Second, time.Millisecond)
			h.done(releasing(code))
			return got[0]
		}
		assert.Equal(t, key{code: keyA, write: 'a'}, press(keyA, "a"), "the layout writes it at that place")
		assert.Equal(t, uint32(keyUp), press(keyUp, "").code)
		assert.Equal(t, 'ä', press(keyA, "ä").write)
		h.done(pressing(altGr, ""))
		assert.Equal(t, [2]any{'@', uint32(0)}, func(k key) [2]any { return [2]any{k.write, k.with} }(press(keyQ, "@")), "it comes without Alt")
		assert.Equal(t, []uint32{altGr}, s.keys())
		h.done(releasing(altGr))
		h.done(pressing(leftShift, ""))
		assert.Equal(t, '"', press(3, "\"").write, "another layout's Shift and 2")
		assert.Equal(t, 'q', press(keyQ, "q").write, "the client's Shift does something else there")
		assert.Equal(t, []uint32{leftShift}, s.keys())
		h.done(releasing(leftShift))
		assert.Empty(t, s.keys())
		h.failed(pressing(0, ""))
		h.failed(pressing(5000, ""))
	})
}

func TestAStopCutsALongText(t *testing.T) {
	onEveryServer(t, func(t *testing.T, s screen) {
		h := s.drive(keyboard).open(t, keyboard)
		var long strings.Builder
		for r := range 1000 {
			long.WriteRune(rune(0xac00 + r))
		}
		h.done(pressing(leftShift, ""))
		id := h.perform(typing(long.String()))
		require.Eventually(t, func() bool { return s.text() != "" }, 5*time.Second, time.Millisecond)
		sent := time.Now()
		require.NoError(t, h.stop.Send(&driverv1alpha1.StopRequest{Epoch: 2}))
		_, err := h.stop.Receive(&driverv1alpha1.StopAnswer{})
		require.NoError(t, err)
		assert.Less(t, time.Since(sent), time.Second)
		assert.Empty(t, s.keys())
		e := h.end(id)
		assert.Equal(t, driverv1alpha1.Outcome_OUTCOME_CANCELLED.String(), e.GetOutcome().String())
		bytes := e.GetApplied().GetKeyboard().GetTextBytes()
		time.Sleep(10 * lag)
		assert.Equal(t, long.String()[:bytes], s.text(), "the end says how much was entered")
	})
}

func TestAProgramSeesClicksAndTheWheel(t *testing.T) {
	onEveryServer(t, func(t *testing.T, s screen) {
		h := s.drive(pointer).open(t, pointer)
		at := &pointerv1alpha1.Position{X: 30, Y: 40}
		sees := func(p *driverv1alpha1.Perform, want ...any) {
			t.Helper()
			s.forget()
			got := h.done(p).GetPointer().GetPosition()
			assert.Equal(t, [2]uint32{30, 40}, [2]uint32{got.GetX(), got.GetY()})
			require.Eventually(t, func() bool { return len(s.seen()) >= len(want) }, 5*time.Second, time.Millisecond)
			assert.Equal(t, want, s.seen())
		}
		pressed := func(code uint32, times int) (all []any) {
			for range times {
				all = append(all, button{code: code, down: true, x: 30, y: 40}, button{code: code, x: 30, y: 40})
			}
			return all
		}
		turned := func(ways ...waylandwindow.Way) (all []any) {
			for _, way := range ways {
				all = append(all, notch{way: way, x: 30, y: 40})
			}
			return all
		}
		click := func(code, count uint32) *driverv1alpha1.Perform {
			return onPointer(&pointerv1alpha1.Action{Action: &pointerv1alpha1.Action_Click{Click: &pointerv1alpha1.Click{At: at, Button: code, Count: count}}})
		}
		scroll := func(horizontal, vertical int32) *driverv1alpha1.Perform {
			return onPointer(&pointerv1alpha1.Action{Action: &pointerv1alpha1.Action_Scroll{Scroll: &pointerv1alpha1.Scroll{At: at, Horizontal: horizontal, Vertical: vertical}}})
		}
		sees(click(left, 0), pressed(left, 1)...)
		sees(click(right, 2), pressed(right, 2)...)
		sees(click(side, 1), pressed(side, 1)...)
		sees(scroll(0, 240), turned(waylandwindow.Up, waylandwindow.Up)...)
		sees(scroll(-120, -180), turned(waylandwindow.Left, waylandwindow.Down)...)
		sees(scroll(120, -60), turned(waylandwindow.Right, waylandwindow.Down)...)
		h.failed(click(left, 4))
		h.failed(click(300, 1))
		h.failed(onPointer(&pointerv1alpha1.Action{Action: &pointerv1alpha1.Action_Move{Move: &pointerv1alpha1.Move{To: &pointerv1alpha1.Position{X: screenWidth, Y: 0}}}}))
		h.done(pressingButton(left))
		h.failed(click(left, 1))
	})
}

func (h *host) frame() *monitorv1alpha1.Frame {
	h.t.Helper()
	for {
		if len(h.events) > 0 {
			f := h.events[0].GetFrame()
			h.events = h.events[1:]
			return f
		}
		if e := h.receive().GetEvent(); e != nil {
			h.events = append(h.events, e)
		}
	}
}

func resizing(width, height uint32) *driverv1alpha1.Perform {
	return &driverv1alpha1.Perform{Action: &driverv1alpha1.Perform_Monitor{Monitor: &monitorv1alpha1.Action{Action: &monitorv1alpha1.Action_Resize{
		Resize: &monitorv1alpha1.Resize{Size: &monitorv1alpha1.Size{Width: width, Height: height}},
	}}}}
}

func (h *host) watch() {
	h.t.Helper()
	h.send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Watch{Watch: &driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Monitor{Monitor: &monitorv1alpha1.Watch{}}}}})
}

func (h *host) release(f *monitorv1alpha1.Frame) {
	h.t.Helper()
	h.send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_ReleaseSlot{ReleaseSlot: &driverv1alpha1.ReleaseSlot{Slot: f.GetSlot().GetSlot()}}})
}

func (h *host) pixel(f *monitorv1alpha1.Frame, x, y uint32) string {
	h.t.Helper()
	var at [4]byte
	_, err := h.file.ReadAt(at[:], int64(f.GetSlot().GetSlot())*(2<<20)+int64(y*f.GetStride()+x*4))
	require.NoError(h.t, err)
	return fmt.Sprintf("%06x", binary.LittleEndian.Uint32(at[:])&0xffffff)
}

func TestAFrameShowsTheScreen(t *testing.T) {
	onEveryServer(t, func(t *testing.T, s screen) {
		h := s.drive(monitor).open(t, monitor)
		h.watch()
		first := h.frame()
		assert.Equal(t, [2]uint32{screenWidth, screenHeight}, [2]uint32{first.GetSize().GetWidth(), first.GetSize().GetHeight()})
		// Every slot is written again, each with what it missed.
		shows := func(f *monitorv1alpha1.Frame) {
			t.Helper()
			colour := fmt.Sprintf("%06x", s.colour())
			assert.Equal(t, []string{colour, colour, "000000"}, []string{h.pixel(f, 10, 20), h.pixel(f, 89, 49), h.pixel(f, 50, 30)})
		}
		h.release(first)
		for range 7 {
			change(s)
			f := h.frame()
			shows(f)
			for _, r := range f.GetDamage() {
				assert.LessOrEqual(t, r.GetX()+r.GetWidth(), uint32(90), "%v", r)
				assert.GreaterOrEqual(t, r.GetY(), uint32(20), "%v", r)
			}
			h.release(f)
		}
		for _, size := range [][2]uint32{{400, 300}, {screenWidth, screenHeight}, {640, 480}, {400, 300}} {
			applied := h.done(resizing(size[0], size[1])).GetMonitor().GetSize()
			assert.Equal(t, size, [2]uint32{applied.GetWidth(), applied.GetHeight()})
			var f *monitorv1alpha1.Frame
			for f == nil || f.GetSize().GetWidth() != size[0] {
				if f != nil {
					h.release(f)
				}
				f = h.frame()
			}
			assert.Equal(t, size[0]*4, f.GetStride())
			h.release(f)
			// The screen cleared its windows, which their programs draw again.
			change(s)
			for f = h.frame(); h.pixel(f, 10, 20) == "000000"; f = h.frame() {
				h.release(f)
			}
			shows(f)
			h.release(f)
		}
		h.failed(resizing(1<<20, 300))
	})
}

func TestTheMonitorGoesOnWhenAnotherResizesTheScreen(t *testing.T) {
	onEveryServer(t, func(t *testing.T, s screen) {
		h, other := s.drive(monitor).open(t, monitor), s.drive(monitor).open(t, monitor)
		h.watch()
		for n := range uint32(100) {
			width := 400 + 100*(n%4)
			id := other.perform(resizing(width, 300+n))
			for range 20 {
				colour := s.next()
				for _, bar := range bars {
					s.redraw(colour, bar)
				}
			}
			require.Equal(t, driverv1alpha1.Outcome_OUTCOME_DONE.String(), other.end(id).GetOutcome().String())
			for {
				f := h.frame()
				h.release(f)
				if f.GetSize().GetWidth() == width && f.GetSize().GetHeight() == 300+n {
					break
				}
			}
		}
	})
}
