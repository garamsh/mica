package computer_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/host/internal/devices"
	"github.com/garamsh/mica/host/internal/devices/computer"
	"github.com/garamsh/mica/host/internal/devices/confine"
	"github.com/garamsh/mica/host/internal/devices/confine/confinetest"
	"github.com/garamsh/mica/host/internal/devices/devicestest"
	"github.com/garamsh/mica/host/internal/devices/readerapi"
	"github.com/garamsh/mica/lib/computerapi"
	computerv1beta1 "github.com/garamsh/mica/lib/computerapi/computer/v1beta1"
	driverv1beta1 "github.com/garamsh/mica/lib/computerapi/driver/v1beta1"
	elementsv1beta1 "github.com/garamsh/mica/lib/computerapi/elements/v1beta1"
	keyboardv1beta1 "github.com/garamsh/mica/lib/computerapi/keyboard/v1beta1"
	microphonev1beta1 "github.com/garamsh/mica/lib/computerapi/microphone/v1beta1"
	monitorv1beta1 "github.com/garamsh/mica/lib/computerapi/monitor/v1beta1"
	speakerv1beta1 "github.com/garamsh/mica/lib/computerapi/speaker/v1beta1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

const (
	monitor    = computerapi.CapabilityMonitor
	keyboard   = computerapi.CapabilityKeyboard
	microphone = computerapi.CapabilityMicrophone
	elements   = computerapi.CapabilityElements
	speaker    = computerapi.CapabilitySpeaker
	slow       = 20 * time.Second
	slotBytes  = 1 << 20
)

func TestMain(m *testing.M) {
	confinetest.Main(m, map[string]string{"mica-device-reader": "../../../cmd/mica-device-reader"})
}

// told keeps what the Listener and the watches were told, in one order.
type told struct {
	t  *testing.T
	ch chan any
	// hold is held by a test that has the Listener wait in Down.
	hold sync.Mutex
}

type (
	up      string
	down    string
	neutral string
	state   *driverv1beta1.DriverEvent
	resized *monitorv1beta1.Size
)

func (l *told) Progressed(uint64, *driverv1beta1.Applied) {}
func (l *told) Ended(e devices.End)                       { l.ch <- e }
func (l *told) State(_ string, e *driverv1beta1.DriverEvent) {
	l.ch <- state(e)
}
func (l *told) WentNeutral(c string)           { l.ch <- neutral(c) }
func (l *told) Up(c string)                    { l.ch <- up(c) }
func (l *told) Resized(s *monitorv1beta1.Size) { l.ch <- resized(s) }
func (l *told) Down(c string)                  { l.ch <- down(c); l.hold.Lock(); l.hold.Unlock() } //nolint:staticcheck // It waits.
func (l *told) frame(f devices.Frame)          { l.ch <- f }
func (l *told) tree(t devices.Tree)            { l.ch <- t }
func (l *told) sound(s *speakerv1beta1.Sound)  { l.ch <- s }

// next waits for the next thing told that is a T.
func next[T any](l *told) T {
	l.t.Helper()
	for late := time.After(slow); ; {
		select {
		case m := <-l.ch:
			if is, ok := m.(T); ok {
				return is
			}
		case <-late:
			require.Fail(l.t, "nothing was told", "%T", *new(T))
		}
	}
}

type fixture struct {
	*computer.Computer
	*told
	guest *devicestest.Guest
	log   *log
}

type log struct {
	mu   sync.Mutex
	text strings.Builder
}

func (l *log) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(b)
}

func (l *log) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

// awake makes a computer and waits until each device is up.
func awake(t *testing.T, start func() (net.Conn, computer.Process, error), on ...string) *fixture {
	t.Helper()
	x := &fixture{told: &told{t: t, ch: make(chan any, 1<<16)}, guest: devicestest.NewGuest(t, nil), log: &log{}}
	cfg := computer.Config{Guest: x.guest, Start: start, Listener: x.told, Log: slog.New(slog.NewTextHandler(io.MultiWriter(x.log, t.Output()), nil))}
	for _, d := range on {
		cfg.Devices = append(cfg.Devices, computer.Device{Capability: d, Settings: "{}"})
	}
	x.Computer = computer.New(cfg)
	t.Cleanup(func() {
		x.Close()
		x.guest.Close()
	})
	return x
}

// wait returns once each device is up and takes actions, which it does after the Listener was told.
func (x *fixture) wait(on ...string) {
	x.t.Helper()
	left := map[string]bool{}
	for _, d := range on {
		left[d] = true
	}
	for len(left) > 0 {
		delete(left, string(next[up](x.told)))
	}
	for _, d := range on {
		settled(x.t, func() error { return x.Perform(devices.Action{Capability: d}) })
	}
}

// each runs a test with the reader in this process, and as mica-node starts it.
func each(t *testing.T, on []string, test func(t *testing.T, x *fixture)) {
	t.Run("here", func(t *testing.T) {
		x := awake(t, devicestest.Start(t), on...)
		x.wait(on...)
		test(t, x)
	})
	t.Run("confined", func(t *testing.T) {
		s, err := confine.New(confine.Config{Program: confinetest.Program(t, "mica-device-reader", "mica-device-reader"), Cgroup: confinetest.Cgroup(), MemoryBytes: confinetest.MemoryBytes, Users: confinetest.Users})
		require.NoError(t, err)
		t.Cleanup(s.Close)
		x := awake(t, func() (net.Conn, computer.Process, error) {
			p, err := s.Start("reader", 256<<20)
			if err != nil {
				return nil, nil, err
			}
			defer p.Conn.Close()
			conn, err := net.FileConn(p.Conn)
			return conn, p, err
		}, on...)
		x.wait(on...)
		test(t, x)
	})
}

func press(id uint64) devices.Action {
	return devices.Action{Capability: keyboard, ID: id, Expires: time.Now().Add(time.Minute), Request: &computerv1beta1.Act{Action: &computerv1beta1.Act_Keyboard{
		Keyboard: &keyboardv1beta1.Action{Action: &keyboardv1beta1.Action_Press{Press: &keyboardv1beta1.Press{Key: &keyboardv1beta1.Key{Code: 30}}}},
	}}}
}

func resize(id uint64, w, h uint32) devices.Action {
	return devices.Action{Capability: monitor, ID: id, Expires: time.Now().Add(time.Minute), Request: &computerv1beta1.Act{Action: &computerv1beta1.Act_Monitor{
		Monitor: &monitorv1beta1.Action{Action: &monitorv1beta1.Action_Resize{Resize: &monitorv1beta1.Resize{Size: &monitorv1beta1.Size{Width: w, Height: h}}}},
	}}}
}

func options(readers uint32) devices.MonitorOptions {
	return devices.MonitorOptions{Formats: []monitorv1beta1.Format{monitorv1beta1.Format_FORMAT_XRGB8888}, Readers: readers, Caller: "agent", Session: "1"}
}

// pixels maps a frame's pool as a client does and answers the picture.
func pixels(t *testing.T, p *devices.Pool, f devices.Frame) []byte {
	t.Helper()
	mem, err := unix.Mmap(int(p.File.Fd()), 0, int(uint64(p.Slots)*p.SlotBytes), unix.PROT_READ, unix.MAP_SHARED)
	require.NoError(t, err)
	defer func() { require.NoError(t, unix.Munmap(mem)) }()
	at := uint64(f.Message.GetSlot().GetSlot()) * p.SlotBytes
	return append([]byte(nil), mem[at:at+f.Message.GetSlot().GetLength()]...)
}

// release gives every slot back of the pool that a frame was in.
func (x *fixture) release(w devices.MonitorWatch, in devices.Frame) {
	for slot := range uint32(3) {
		w.Release(in.Message.GetSlot().GetPool(), slot)
	}
}

// slowToTell is a Listener that takes an Up only once release is closed.
type slowToTell struct {
	*told
	telling, release chan struct{}
}

func (l slowToTell) Up(c string) {
	l.telling <- struct{}{}
	<-l.release
	l.told.Up(c)
}

// A node says that a computer's devices are up by States, and a client that heard it asks for one.
func TestComputer_IsUpOnceItsListenerWasToldSo(t *testing.T) {
	l := slowToTell{told: &told{t: t, ch: make(chan any, 16)}, telling: make(chan struct{}, 1), release: make(chan struct{})}
	guest := devicestest.NewGuest(t, nil)
	c := computer.New(computer.Config{Devices: []computer.Device{{Capability: keyboard, Settings: "{}"}}, Guest: guest, Start: devicestest.Start(t), Listener: l, Log: slog.New(slog.NewTextHandler(t.Output(), nil))})
	release := sync.OnceFunc(func() { close(l.release) })
	t.Cleanup(func() {
		release() // Close waits for the Listener.
		c.Close()
		guest.Close()
	})

	select {
	case <-l.telling:
	case <-time.After(slow):
		require.Fail(t, "the keyboard did not come up")
	}
	assert.False(t, c.States()[keyboard].Up, "the Listener does not know of it yet")

	release()
	require.Eventually(t, func() bool { return c.States()[keyboard].Up }, slow, time.Millisecond)
}

func TestComputer_TheScreen(t *testing.T) {
	each(t, []string{monitor, keyboard}, func(t *testing.T, x *fixture) {
		_, err := x.WatchMonitor(devices.MonitorOptions{Formats: []monitorv1beta1.Format{monitorv1beta1.Format_FORMAT_UNSPECIFIED}, Readers: 1}, x.frame)
		require.ErrorIs(t, err, devices.ErrFormat)
		for _, readers := range []uint32{0, 5} {
			_, err = x.WatchMonitor(options(readers), x.frame)
			require.ErrorIs(t, err, devices.ErrLimit, "%d readers", readers)
		}
		w, err := x.WatchMonitor(options(1), x.frame)
		require.NoError(t, err)
		first := next[devices.Frame](x.told)
		require.NotNil(t, first.Pool)
		assert.Equal(t, uint32(3), first.Pool.Slots)
		file, err := unix.Dup(int(first.Pool.File.Fd()))
		require.NoError(t, err)
		mine := &devices.Pool{Slots: first.Pool.Slots, SlotBytes: first.Pool.SlotBytes, File: os.NewFile(uintptr(file), "pool")}
		defer mine.File.Close()

		require.NoError(t, x.Perform(press(1)))
		assert.Equal(t, computerv1beta1.Outcome_OUTCOME_DONE, next[devices.End](x.told).Outcome)
		x.guest.Fake(monitor).Change()
		second := next[devices.Frame](x.told)
		assert.Nil(t, second.Pool)
		assert.Greater(t, second.Picture, first.Picture)
		assert.Equal(t, []uint64{1}, second.After, "an action of another device names itself in the next frame")
		require.Len(t, second.Message.GetDamage(), 1)
		r := second.Message.GetDamage()[0]
		assert.Contains(t, pixels(t, mine, second), byte(0xff))

		same, known := x.Unchanged(first.Picture, r)
		assert.Equal(t, []bool{false, true}, []bool{same, known})
		same, known = x.Unchanged(first.Picture, &monitorv1beta1.Rect{X: 0, Y: 100, Width: 300, Height: 50})
		assert.Equal(t, []bool{true, true}, []bool{same, known})

		// Two slots are held of three. The third is written, and then the newest waits.
		for range 4 {
			x.guest.Fake(monitor).Change()
		}
		third := next[devices.Frame](x.told)
		w.Release(first.Message.GetSlot().GetPool(), first.Message.GetSlot().GetSlot())
		last := next[devices.Frame](x.told)
		assert.Equal(t, first.Message.GetSlot().GetSlot(), last.Message.GetSlot().GetSlot())
		assert.Greater(t, last.Picture, third.Picture)

		x.release(w, first)
		require.NoError(t, x.Perform(resize(2, 100, 80)))
		size := next[resized](x.told)
		assert.Equal(t, uint32(100), (*monitorv1beta1.Size)(size).GetWidth())
		for f := next[devices.Frame](x.told); f.Message.GetSize().GetWidth() != 100; {
			f = next[devices.Frame](x.told)
		}
		assert.Equal(t, uint32(80), x.Capabilities()[1].GetMonitor().GetSize().GetHeight())

		_, err = w.SetReaders(5)
		require.ErrorIs(t, err, devices.ErrLimit)
		x.release(w, first)
		w.Whole()
		assert.Nil(t, next[devices.Frame](x.told).Pool, "the old pool goes on")
		pool, err := w.SetReaders(1)
		require.NoError(t, err)
		again := next[devices.Frame](x.told)
		require.NotNil(t, again.Pool)
		assert.Equal(t, pool, again.Pool.ID)
		assert.NotEqual(t, first.Message.GetSlot().GetPool(), again.Pool.ID)
		w.Close()
		w.Close()
		_, err = x.WatchMonitor(options(4), x.frame)
		require.NoError(t, err)
		_, err = x.WatchMonitor(options(1), x.frame)
		require.ErrorIs(t, err, devices.ErrLimit, "a client may hold what it closed until its session ends")
		x.SessionEnded("1")
		w, err = x.WatchMonitor(options(1), x.frame)
		require.NoError(t, err)
		require.NotNil(t, next[devices.Frame](x.told).Pool)
		w.Close()
	})
}

func TestComputer_TheOtherDevices(t *testing.T) {
	on := []string{keyboard, microphone, speaker, elements}
	each(t, on, func(t *testing.T, x *fixture) {
		for _, c := range x.Capabilities() {
			assert.NotNil(t, c.GetDetail(), c.GetName())
		}
		x.Hold(keyboard, true)
		require.NoError(t, x.Perform(press(1)))
		e := next[devices.End](x.told)
		assert.Equal(t, devices.End{ID: 1, Outcome: computerv1beta1.Outcome_OUTCOME_DONE, Applied: e.Applied, FromGuest: true}, e)
		assert.NotEmpty(t, (*driverv1beta1.DriverEvent)(next[state](x.told)).GetKeyboard().GetHeld())
		require.Error(t, x.Perform(press(1)), "an ID comes once")
		late := press(2)
		late.Expires = time.Now().Add(-time.Second)
		require.NoError(t, x.Perform(late))
		assert.Equal(t, devices.End{ID: 2, Outcome: computerv1beta1.Outcome_OUTCOME_EXPIRED}, next[devices.End](x.told))

		confirmed, err := x.Neutral(t.Context(), keyboard)
		require.NoError(t, err)
		assert.True(t, confirmed)
		require.NoError(t, x.Perform(press(3)))
		assert.Equal(t, computerv1beta1.Outcome_OUTCOME_DONE, next[devices.End](x.told).Outcome)

		require.NoError(t, x.Perform(devices.Action{Capability: microphone, ID: 4, Expires: time.Now().Add(time.Minute), Request: &computerv1beta1.Act{Action: &computerv1beta1.Act_Microphone{
			Microphone: &microphonev1beta1.Action{Action: &microphonev1beta1.Action_Speak{Speak: &microphonev1beta1.Speak{Format: &microphonev1beta1.Format{Rate: 48000, Channels: 1}}}},
		}}}))
		require.NoError(t, x.Sound(4, &microphonev1beta1.Sound{Samples: make([]byte, 960)}))
		x.Cancel(4)
		assert.Equal(t, computerv1beta1.Outcome_OUTCOME_CANCELLED, next[devices.End](x.told).Outcome)
		require.NoError(t, x.Sound(4, &microphonev1beta1.Sound{Samples: make([]byte, 960)}), "what comes late is left out")

		_, err = x.WatchSpeaker(&speakerv1beta1.Format{Rate: 1, Channels: 1}, x.sound)
		require.ErrorIs(t, err, devices.ErrFormat)
		s, err := x.WatchSpeaker(&speakerv1beta1.Format{Rate: 48000, Channels: 2}, x.sound)
		require.NoError(t, err)
		assert.NotEmpty(t, next[*speakerv1beta1.Sound](x.told).GetSamples())
		s.Close()

		el, err := x.WatchElements(x.tree)
		require.NoError(t, err)
		tree := next[devices.Tree](x.told)
		el.Whole()
		assert.Greater(t, next[devices.Tree](x.told).ID, tree.ID)
		focus := devices.Action{Capability: elements, ID: 5, Tree: tree.ID, Expires: time.Now().Add(time.Minute), Request: &computerv1beta1.Act{Action: &computerv1beta1.Act_Elements{
			Elements: &elementsv1beta1.Action{Node: tree.Message.GetNodes()[0].GetId(), Action: &elementsv1beta1.Action_Focus{Focus: &elementsv1beta1.Focus{}}},
		}}}
		require.NoError(t, x.Perform(focus))
		assert.Equal(t, uint64(5), next[devices.End](x.told).ID)
		focus.ID, focus.Tree = 6, tree.ID+1000
		require.ErrorIs(t, x.Perform(focus), devices.ErrDown)
		el.Close()
	})
}

func TestComputer_ADriverThatEndsComesAgain(t *testing.T) {
	each(t, []string{monitor, keyboard, microphone}, func(t *testing.T, x *fixture) {
		_, err := x.WatchMonitor(options(1), x.frame)
		require.NoError(t, err)
		first := next[devices.Frame](x.told)
		speak := devices.Action{Capability: microphone, ID: 1, Expires: time.Now().Add(time.Minute), Request: &computerv1beta1.Act{Action: &computerv1beta1.Act_Microphone{
			Microphone: &microphonev1beta1.Action{Action: &microphonev1beta1.Action_Speak{Speak: &microphonev1beta1.Speak{Format: &microphonev1beta1.Format{Rate: 48000, Channels: 1}}}},
		}}}
		require.NoError(t, x.Perform(speak))

		x.hold.Lock()
		x.guest.Fake(microphone).Close()
		end := next[devices.End](x.told)
		assert.Equal(t, []any{uint64(1), computerv1beta1.Outcome_OUTCOME_UNCERTAIN, false}, []any{end.ID, end.Outcome, end.FromGuest})
		require.Equal(t, down(microphone), next[down](x.told))
		require.ErrorIs(t, x.Perform(press(2)), devices.ErrDown, "no action of any device goes while the Listener is told of a change")
		x.hold.Unlock()
		x.wait(microphone)
		require.Eventually(t, func() bool { return x.Perform(press(3)) == nil }, slow, time.Millisecond)

		x.guest.Fake(monitor).Close()
		require.Equal(t, down(monitor), next[down](x.told))
		_, known := x.Unchanged(first.Picture, &monitorv1beta1.Rect{Width: 1, Height: 1})
		assert.False(t, known)
		require.Equal(t, up(monitor), next[up](x.told))
		again := next[devices.Frame](x.told)
		require.NotNil(t, again.Pool)
		assert.NotEqual(t, first.Pool.ID, again.Pool.ID)
		assert.Greater(t, again.Picture, first.Picture)
	})
}

func TestComputer_SleepsAndWakes(t *testing.T) {
	each(t, []string{monitor, keyboard}, func(t *testing.T, x *fixture) {
		_, err := x.WatchMonitor(options(1), x.frame)
		require.NoError(t, err)
		first := next[devices.Frame](x.told)
		x.Sleep()
		next[down](x.told)
		next[down](x.told)
		require.ErrorIs(t, x.Perform(press(1)), devices.ErrDown)
		confirmed, err := x.Neutral(t.Context(), keyboard)
		require.NoError(t, err)
		assert.False(t, confirmed)
		opened := x.guest.Opened()
		time.Sleep(300 * time.Millisecond)
		assert.Equal(t, opened, x.guest.Opened(), "a sleeping guest is not asked")

		x.Wake()
		again := next[devices.Frame](x.told)
		require.NotNil(t, again.Pool)
		assert.NotEqual(t, first.Pool.ID, again.Pool.ID)
	})
}

// taken is a process a guest broke into: the test speaks for it.
type taken struct {
	t    *testing.T
	conn *wire.Conn
	got  chan got
	devicestest.Process
}

type got struct {
	m     *readerapi.ToReader
	files []*os.File
}

// broken makes a computer whose process is the test's, and answers the first there is. Each later one
// says nothing.
func broken(t *testing.T, on ...string) (*fixture, *taken) {
	t.Helper()
	made := make(chan *taken, 64)
	x := awake(t, func() (net.Conn, computer.Process, error) {
		ours, theirs := devicestest.Pair(t)
		k := &taken{t: t, conn: wire.NewConn(theirs, wire.MaxMedia), got: make(chan got, 4096), Process: devicestest.Process{Conn: theirs, Over: make(chan struct{})}}
		k.conn.TakeFiles()
		go func() {
			defer close(k.Over)
			defer close(k.got)
			for {
				m := &readerapi.ToReader{}
				files, err := k.conn.Receive(m)
				if err != nil {
					return
				}
				k.got <- got{m, files}
			}
		}()
		made <- k
		return ours, k, nil
	}, on...)
	return x, <-made
}

func (k *taken) say(m proto.Message, files ...*os.File) {
	k.t.Helper()
	from := &readerapi.FromReader{}
	switch m := m.(type) {
	case *readerapi.Hello:
		from.Message = &readerapi.FromReader_Hello{Hello: m}
	case *readerapi.Up:
		from.Message = &readerapi.FromReader_Up{Up: m}
	case *readerapi.Down:
		from.Message = &readerapi.FromReader_Down{Down: m}
	case *readerapi.Progress:
		from.Message = &readerapi.FromReader_Progress{Progress: m}
	case *readerapi.End:
		from.Message = &readerapi.FromReader_End{End: m}
	case *readerapi.WentNeutral:
		from.Message = &readerapi.FromReader_WentNeutral{WentNeutral: m}
	case *readerapi.IsNeutral:
		from.Message = &readerapi.FromReader_IsNeutral{IsNeutral: m}
	case *readerapi.Event:
		from.Message = &readerapi.FromReader_Event{Event: m}
	case *readerapi.PoolOpened:
		from.Message = &readerapi.FromReader_PoolOpened{PoolOpened: m}
	case *readerapi.PoolFrame:
		from.Message = &readerapi.FromReader_PoolFrame{PoolFrame: m}
	case *readerapi.Encoded:
		from.Message = &readerapi.FromReader_Encoded{Encoded: m}
	}
	require.NoError(k.t, k.conn.Send(from, files...))
}

// tries says what mica-node may not read to its end.
func (k *taken) tries(m *readerapi.FromReader) { _ = k.conn.Send(m) }

// asked waits for the next message of mica-node that holds a T.
func asked[T any](k *taken) (T, []*os.File) {
	k.t.Helper()
	for late := time.After(slow); ; {
		select {
		case g, ok := <-k.got:
			require.True(k.t, ok, "mica-node ended the process")
			if m, ok := g.m.GetMessage().(T); ok {
				return m, g.files
			}
		case <-late:
			require.Fail(k.t, "mica-node did not ask", "%T", *new(T))
		}
	}
}

func raw(t *testing.T, m proto.Message) []byte {
	b, err := proto.Marshal(m)
	require.NoError(t, err)
	return b
}

func ready(device string) *driverv1beta1.Ready {
	r := &driverv1beta1.Ready{MaxSilence: durationpb.New(time.Second)}
	if device == monitor {
		r.Description = &driverv1beta1.Ready_Monitor{Monitor: &monitorv1beta1.Description{Size: &monitorv1beta1.Size{Width: 256, Height: 64}, MaxSize: &monitorv1beta1.Size{Width: 256, Height: 128}}}
	} else {
		r.Description = &driverv1beta1.Ready_Keyboard{Keyboard: &keyboardv1beta1.Description{}}
	}
	switch device {
	case speaker:
		r.Description = &driverv1beta1.Ready_Speaker{Speaker: &speakerv1beta1.Description{Formats: []*speakerv1beta1.Format{{Rate: 48000, Channels: 2}, {Rate: 48000, Channels: 1}}}}
	case microphone:
		r.Description = &driverv1beta1.Ready_Microphone{Microphone: &microphonev1beta1.Description{}}
	case elements:
		r.Description = &driverv1beta1.Ready_Elements{Elements: &elementsv1beta1.Description{MaxNodes: 16384}}
	}
	return r
}

// The largest picture of ready is of this size, and a pool for one reader has three slots of it.
const poolBytes = 3 * 256 * 128 * 4

// sealed answers memory with the seals.
func sealed(t *testing.T, size int64, seals int) *os.File {
	t.Helper()
	fd, err := unix.MemfdCreate("pool", unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	require.NoError(t, err)
	f := os.NewFile(uintptr(fd), "pool")
	t.Cleanup(func() { _ = f.Close() })
	require.NoError(t, f.Truncate(size))
	_, err = unix.FcntlInt(uintptr(fd), unix.F_ADD_SEALS, seals)
	require.NoError(t, err)
	return f
}

// tooLong is more than a message of the process has.
const tooLong = 1<<20 + 64<<10

const allSeals = unix.F_SEAL_SHRINK | unix.F_SEAL_GROW | unix.F_SEAL_FUTURE_WRITE | unix.F_SEAL_SEAL

// A process a guest broke into says anything. What it says wrong ends it, and nobody is told of it.
func TestComputer_EndsAProcessThatSaysWhatIsNotSo(t *testing.T) {
	frame := func(size *monitorv1beta1.Size, sequence, pool uint64) *driverv1beta1.DriverEvent {
		return &driverv1beta1.DriverEvent{Sequence: sequence, Event: &driverv1beta1.DriverEvent_Frame{Frame: &monitorv1beta1.Frame{
			Size: size, Format: monitorv1beta1.Format_FORMAT_XRGB8888, Stride: size.GetWidth() * 4, Whole: true,
			Pixels: &monitorv1beta1.Frame_Slot{Slot: &monitorv1beta1.Slot{Pool: pool, Slot: 0, Length: uint64(size.GetWidth()) * uint64(size.GetHeight()) * 4}},
		}}}
	}
	// at is where a case begins: both devices up, action 1 performed, the monitor watched, and pool asked for.
	type at struct {
		k            *taken
		pool, memory uint64
	}
	event := func(a at, e *driverv1beta1.DriverEvent) *readerapi.Event {
		return &readerapi.Event{Device: monitor, Event: raw(t, e)}
	}
	opened := func(a at) {
		a.k.say(&readerapi.PoolOpened{Pool: a.pool}, sealed(t, poolBytes, allSeals))
	}
	shown := func(a at) {
		opened(a)
		a.k.say(event(a, frame(&monitorv1beta1.Size{Width: 256, Height: 128}, 1, a.memory)))
	}
	good := func(a at) {
		shown(a)
		a.k.say(&readerapi.PoolFrame{Pool: a.pool, Slot: 2})
	}
	for _, c := range []struct {
		name, why string
		do        func(a at)
	}{
		{"nothing wrong", "", good},
		{"a picture in H.264 without an end", "more than 4194304 bytes", func(a at) {
			for range 17 {
				a.k.say(&readerapi.Encoded{Sequence: 1, Data: make([]byte, 256<<10), More: true})
			}
		}},
		{"an empty picture in H.264", "is empty", func(a at) { shown(a); a.k.say(&readerapi.Encoded{Sequence: 1, Whole: true}) }},
		{"a slot twice", "slot 2, which a client has", func(a at) { good(a); a.k.say(&readerapi.PoolFrame{Pool: a.pool, Slot: 2}) }},
		{"a slot past the last", "slot 3 of 3", func(a at) { shown(a); a.k.say(&readerapi.PoolFrame{Pool: a.pool, Slot: 3}) }},
		{"a slot far past it", "slot 4294967295 of 3", func(a at) { shown(a); a.k.say(&readerapi.PoolFrame{Pool: a.pool, Slot: 1<<32 - 1}) }},
		{"a pool nobody asked for", "which nobody asked for", func(a at) { shown(a); a.k.say(&readerapi.PoolFrame{Pool: a.pool + 1}) }},
		{"a frame without a picture", "nobody saw", func(a at) { opened(a); a.k.say(&readerapi.PoolFrame{Pool: a.pool}) }},
		{"a frame before its pool", "before it opened it", func(a at) {
			a.k.say(event(a, frame(&monitorv1beta1.Size{Width: 256, Height: 128}, 1, a.memory)))
			a.k.say(&readerapi.PoolFrame{Pool: a.pool})
		}},
		{"a picture above the largest", "above the monitor's largest", func(a at) {
			a.k.say(event(a, frame(&monitorv1beta1.Size{Width: 256, Height: 129}, 1, a.memory)))
		}},
		{"a picture past the guest's slot", "does not fit", func(a at) {
			a.k.say(event(a, frame(&monitorv1beta1.Size{Width: 1 << 14, Height: 1 << 14}, 1, a.memory)))
		}},
		{"an event again", "came after", func(a at) {
			shown(a)
			a.k.say(event(a, frame(&monitorv1beta1.Size{Width: 256, Height: 64}, 1, a.memory)))
		}},
		{"a number that would run over", "has the number", func(a at) {
			a.k.say(event(a, frame(&monitorv1beta1.Size{Width: 256, Height: 64}, 1<<64-1, a.memory)))
		}},
		{"a pool that can shrink", "the seals", func(a at) {
			a.k.say(&readerapi.PoolOpened{Pool: a.pool}, sealed(t, poolBytes, allSeals&^unix.F_SEAL_SHRINK))
		}},
		{"a pool that can grow", "the seals", func(a at) {
			a.k.say(&readerapi.PoolOpened{Pool: a.pool}, sealed(t, poolBytes, allSeals&^unix.F_SEAL_GROW))
		}},
		{"an event above the most bytes", "a message of", func(a at) {
			a.k.tries(&readerapi.FromReader{Message: &readerapi.FromReader_Event{Event: &readerapi.Event{Device: monitor, Event: make([]byte, tooLong)}}})
		}},
		{"an Up above the most bytes", "a message of", func(a at) {
			a.k.tries(&readerapi.FromReader{Message: &readerapi.FromReader_Up{Up: &readerapi.Up{Device: monitor, Ready: make([]byte, tooLong)}}})
		}},
		{"a Down above the most bytes", "a message of", func(a at) {
			a.k.tries(&readerapi.FromReader{Message: &readerapi.FromReader_Down{Down: &readerapi.Down{Device: monitor, Detail: strings.Repeat("a", tooLong)}}})
		}},
		{"many messages in one", "messages inside", func(a at) {
			one, err := proto.Marshal(&readerapi.FromReader{Message: &readerapi.FromReader_WentNeutral{WentNeutral: &readerapi.WentNeutral{Device: keyboard}}})
			require.NoError(t, err)
			require.NoError(t, a.k.conn.SendBytes(bytes.Repeat(one, 17)))
		}},
		{"a pool that can be written", "the seals", func(a at) {
			a.k.say(&readerapi.PoolOpened{Pool: a.pool}, sealed(t, poolBytes, allSeals&^unix.F_SEAL_FUTURE_WRITE))
		}},
		{"a pool that can be sealed more", "the seals", func(a at) {
			a.k.say(&readerapi.PoolOpened{Pool: a.pool}, sealed(t, poolBytes, allSeals&^unix.F_SEAL_SEAL))
		}},
		{"a pool that is a file", "the seals", func(a at) {
			f, err := os.Open("/etc/passwd")
			require.NoError(t, err)
			defer f.Close()
			a.k.say(&readerapi.PoolOpened{Pool: a.pool}, f)
		}},
		{"a pool that is too small", "is not of", func(a at) {
			a.k.say(&readerapi.PoolOpened{Pool: a.pool}, sealed(t, poolBytes-1, allSeals))
		}},
		{"a pool without memory", "with 0 descriptors", func(a at) { a.k.say(&readerapi.PoolOpened{Pool: a.pool}) }},
		{"a pool twice", "twice", func(a at) { opened(a); opened(a) }},
		{"a pool of two descriptors", "with 2 descriptors", func(a at) {
			a.k.say(&readerapi.PoolOpened{Pool: a.pool}, sealed(t, poolBytes, allSeals), sealed(t, 1, allSeals))
		}},
		{"a device that is not up", "is not up", func(a at) {
			a.k.say(&readerapi.Down{Device: keyboard})
			m, files := asked[*readerapi.ToReader_Attach](a.k)
			require.Equal(t, keyboard, m.Attach.GetDevice())
			for _, f := range files {
				_ = f.Close()
			}
			a.k.say(&readerapi.WentNeutral{Device: keyboard})
		}},
		{"another pool", "which nobody asked for", func(a at) { a.k.say(&readerapi.PoolOpened{Pool: 99}, sealed(t, poolBytes, allSeals)) }},
		{"a descriptor nobody asked for", "sent 1 descriptors", func(a at) {
			a.k.say(&readerapi.Down{Device: monitor}, sealed(t, 1, allSeals))
		}},
		{"an end of no action", "does not run", func(a at) {
			a.k.say(&readerapi.End{Device: keyboard, End: raw(t, &driverv1beta1.ActionEnd{Id: 9, Outcome: driverv1beta1.Outcome_OUTCOME_DONE})})
		}},
		{"an end by another device", "does not run", func(a at) {
			a.k.say(&readerapi.End{Device: monitor, End: raw(t, &driverv1beta1.ActionEnd{Id: 1, Outcome: driverv1beta1.Outcome_OUTCOME_DONE})})
		}},
		{"an end twice", "does not run", func(a at) {
			for range 2 {
				a.k.say(&readerapi.End{Device: keyboard, End: raw(t, &driverv1beta1.ActionEnd{Id: 1, Outcome: driverv1beta1.Outcome_OUTCOME_DONE})})
			}
		}},
		{"progress of no action", "does not run", func(a at) {
			a.k.say(&readerapi.Progress{Device: keyboard, Progress: raw(t, &driverv1beta1.ActionProgress{Id: 7})})
		}},
		{"a device that went down again", "is not attached", func(a at) {
			a.k.say(&readerapi.Down{Device: monitor})
			a.k.say(&readerapi.Down{Device: monitor})
		}},
		{"a device that is not on", "is not attached", func(a at) { a.k.say(&readerapi.Up{Device: speaker}) }},
		{"a device that came up", "came up twice", func(a at) { a.k.say(&readerapi.Up{Device: keyboard, Ready: raw(t, ready(keyboard))}) }},
		{"a stop nobody asked for", "nobody asked for", func(a at) { a.k.say(&readerapi.IsNeutral{Device: keyboard, Number: 1, Confirmed: true}) }},
		{"bytes that are no message", "broke the contract", func(a at) { a.k.say(&readerapi.Event{Device: monitor, Event: []byte{0xff}}) }},
		{"Hello again", "is not attached", func(a at) { a.k.say(&readerapi.Hello{}) }},
		{"a length above the most", "broke the protocol", func(a at) {
			_, err := a.k.Process.Conn.Write([]byte{0xff, 0xff, 0xff, 0xff})
			require.NoError(t, err)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			x, k := broken(t, keyboard, monitor)
			k.say(&readerapi.Hello{})
			a := at{k: k}
			for range 2 {
				m, files := asked[*readerapi.ToReader_Attach](k)
				for _, f := range files {
					_ = f.Close()
				}
				if m.Attach.GetMemory() != nil {
					a.memory = m.Attach.GetMemory().GetPool()
				}
				k.say(&readerapi.Up{Device: m.Attach.GetDevice(), Ready: raw(t, ready(m.Attach.GetDevice()))})
			}
			x.wait(keyboard, monitor)
			require.Equal(t, computer.State{Up: true}, x.States()[monitor])
			require.Eventually(t, func() bool { return x.Perform(press(1)) == nil }, slow, time.Millisecond)
			_, err := x.WatchMonitor(options(1), x.frame)
			require.NoError(t, err)
			o, _ := asked[*readerapi.ToReader_OpenPool](k)
			a.pool = o.OpenPool.GetPool()
			require.Equal(t, uint64(poolBytes), uint64(o.OpenPool.GetSlots())*o.OpenPool.GetSlotBytes())

			c.do(a)
			if c.why == "" {
				assert.NotNil(t, next[devices.Frame](x.told).Pool)
				return
			}
			select {
			case <-k.Over:
			case <-time.After(slow):
				require.Fail(t, "the process goes on")
			}
			next[down](x.told)
			next[down](x.told)
			require.Eventually(t, func() bool { return strings.Contains(x.log.String(), "not to be trusted") }, slow, time.Millisecond)
			assert.Contains(t, x.log.String(), c.why)
		})
	}
}

// started answers a computer whose process, the test's, has each device up.
func started(t *testing.T, on ...string) (*fixture, *taken) {
	t.Helper()
	x, k := broken(t, on...)
	k.say(&readerapi.Hello{})
	for range on {
		m, files := asked[*readerapi.ToReader_Attach](k)
		for _, f := range files {
			_ = f.Close()
		}
		k.say(&readerapi.Up{Device: m.Attach.GetDevice(), Ready: raw(t, ready(m.Attach.GetDevice()))})
	}
	x.wait(on...)
	return x, k
}

// settled has f done once the Listener is told of no change any more.
func settled(t *testing.T, f func() error) {
	t.Helper()
	require.Eventually(t, func() bool { return !errors.Is(f(), devices.ErrDown) }, slow, time.Millisecond)
}

func TestComputer_SaysWhetherTheGuestKnewTheEnd(t *testing.T) {
	x, k := started(t, keyboard)
	settled(t, func() error { return x.Perform(press(1)) })
	require.NoError(t, x.Perform(press(2)))
	k.say(&readerapi.End{Device: keyboard, End: raw(t, &driverv1beta1.ActionEnd{Id: 1})})
	assert.Equal(t, devices.End{ID: 1, Outcome: computerv1beta1.Outcome_OUTCOME_UNCERTAIN}, next[devices.End](x.told))
	k.say(&readerapi.End{Device: keyboard, End: raw(t, &driverv1beta1.ActionEnd{Id: 2, Outcome: driverv1beta1.Outcome_OUTCOME_FAILED})})
	assert.Equal(t, devices.End{ID: 2, Outcome: computerv1beta1.Outcome_OUTCOME_FAILED, FromGuest: true}, next[devices.End](x.told))
}

func TestNeutral_IsConfirmedByTheDriverAlone(t *testing.T) {
	x, k := started(t, keyboard)
	settled(t, func() error { return x.Perform(press(1)) })
	answer := make(chan bool, 1)
	go func() {
		confirmed, err := x.Neutral(t.Context(), keyboard)
		assert.NoError(t, err)
		answer <- confirmed
	}()
	m, _ := asked[*readerapi.ToReader_Neutral](k)
	require.ErrorIs(t, x.Perform(press(2)), devices.ErrDown, "until it answered")
	k.say(&readerapi.IsNeutral{Device: keyboard, Number: m.Neutral.GetNumber()})
	k.say(&readerapi.Down{Device: keyboard})
	assert.False(t, <-answer)
}

func TestWatch_IsToldNothingAfterItsClose(t *testing.T) {
	x, k := started(t, elements, monitor)
	var w devices.Watch
	during, goes := make(chan struct{}), make(chan struct{})
	times := 0
	settled(t, func() (err error) {
		w, err = x.WatchElements(func(devices.Tree) {
			times++
			close(during)
			<-goes
		})
		return err
	})
	asked[*readerapi.ToReader_Observe](k)
	for n := range uint64(2) {
		k.say(&readerapi.Event{Device: elements, Event: raw(t, &driverv1beta1.DriverEvent{Sequence: n + 1, Event: &driverv1beta1.DriverEvent_Tree{Tree: &elementsv1beta1.Tree{}}})})
	}
	<-during
	// The second is read once what follows it is.
	screen, err := x.WatchMonitor(options(1), x.frame)
	require.NoError(t, err)
	o, _ := asked[*readerapi.ToReader_OpenPool](k)
	k.say(&readerapi.Down{Device: elements})
	require.Eventually(t, func() bool {
		_, err := x.WatchElements(x.tree)
		return errors.Is(err, devices.ErrDown)
	}, slow, time.Millisecond)
	w.Close()
	close(goes)
	next[down](x.told)
	assert.Equal(t, 1, times)

	screen.Close()
	c, _ := asked[*readerapi.ToReader_ClosePool](k)
	assert.Equal(t, o.OpenPool.GetPool(), c.ClosePool.GetPool(), "the pool goes with its watch")
}

// The process asks for a tree by itself after a stop, whose answer names the client's latest SendWhole again.
func TestWatch_TakesTwoAnswersToOneSendWhole(t *testing.T) {
	x, k := started(t, elements)
	var w devices.Watch
	settled(t, func() (err error) { w, err = x.WatchElements(x.tree); return err })
	w.Whole()
	asked[*readerapi.ToReader_SendWhole](k)
	for n := range uint64(2) {
		k.say(&readerapi.Event{Device: elements, Event: raw(t, &driverv1beta1.DriverEvent{Sequence: 2*n + 1, Answers: 1, Event: &driverv1beta1.DriverEvent_Tree{Tree: &elementsv1beta1.Tree{Nodes: []*elementsv1beta1.Node{{Id: uint32(n + 1)}}}}})})
		assert.EqualValues(t, n+1, next[devices.Tree](x.told).Message.GetNodes()[0].GetId())
	}
	select {
	case <-k.Over:
		require.Fail(t, "the process was ended")
	default:
	}
}

// A tree that was made before it was asked for a whole one is of the generation before.
func TestWatch_LeavesOutTheTreesFromBeforeAWhole(t *testing.T) {
	x, k := started(t, elements)
	var w devices.Watch
	settled(t, func() (err error) { w, err = x.WatchElements(x.tree); return err })
	sequence := uint64(0)
	tell := func(node uint32, answers uint64, after ...uint64) {
		sequence++
		k.say(&readerapi.Event{Device: elements, Event: raw(t, &driverv1beta1.DriverEvent{Sequence: sequence, Answers: answers, After: after, Event: &driverv1beta1.DriverEvent_Tree{Tree: &elementsv1beta1.Tree{Nodes: []*elementsv1beta1.Node{{Id: node}}}}})})
	}
	tell(1, 0)
	assert.EqualValues(t, 1, next[devices.Tree](x.told).Message.GetNodes()[0].GetId())
	w.Whole()
	w.Whole()
	tell(2, 0)
	tell(3, 1)
	tell(4, 2)
	tell(5, 0)
	assert.EqualValues(t, 4, next[devices.Tree](x.told).Message.GetNodes()[0].GetId())
	assert.EqualValues(t, 5, next[devices.Tree](x.told).Message.GetNodes()[0].GetId())

	// The driver that was asked has ended.
	w.Whole()
	k.say(&readerapi.Down{Device: elements})
	next[down](x.told)
	m, files := asked[*readerapi.ToReader_Attach](k)
	for _, f := range files {
		_ = f.Close()
	}
	k.say(&readerapi.Up{Device: m.Attach.GetDevice(), Ready: raw(t, ready(elements))})
	next[up](x.told)
	sequence = 0
	tell(6, 0)
	assert.EqualValues(t, 6, next[devices.Tree](x.told).Message.GetNodes()[0].GetId())
}

func TestWatch_OneFormatOfTheSpeakerAtATime(t *testing.T) {
	x, _ := started(t, speaker)
	settled(t, func() error {
		_, err := x.WatchSpeaker(&speakerv1beta1.Format{Rate: 48000, Channels: 2}, x.sound)
		return err
	})
	_, err := x.WatchSpeaker(&speakerv1beta1.Format{Rate: 48000, Channels: 1}, x.sound)
	require.ErrorIs(t, err, devices.ErrFormat)
	_, err = x.WatchSpeaker(&speakerv1beta1.Format{Rate: 48000, Channels: 2}, x.sound)
	require.NoError(t, err)
}

func TestWatch_GivesASlotBackOnce(t *testing.T) {
	x, k := started(t, monitor)
	var w devices.MonitorWatch
	settled(t, func() (err error) {
		w, err = x.WatchMonitor(options(1), x.frame)
		return err
	})
	o, _ := asked[*readerapi.ToReader_OpenPool](k)
	id := o.OpenPool.GetPool()
	k.say(&readerapi.PoolOpened{Pool: id}, sealed(t, poolBytes, allSeals))
	w.Release(id, 0) // Nobody was given it.
	w.Release(id, 9)
	w.Whole()
	for {
		g := <-k.got
		require.Nil(t, g.m.GetReleaseSlots())
		if g.m.GetSendPicture() != nil {
			return
		}
	}
}

func TestComputer_RefusesWhatIsTooMuch(t *testing.T) {
	x, k := started(t, microphone, keyboard)
	speak := devices.Action{Capability: microphone, ID: 1, Expires: time.Now().Add(time.Minute), Request: &computerv1beta1.Act{Action: &computerv1beta1.Act_Microphone{Microphone: &microphonev1beta1.Action{}}}}
	settled(t, func() error { return x.Perform(speak) })
	require.ErrorIs(t, x.Sound(1, &microphonev1beta1.Sound{Samples: make([]byte, 1<<20)}), devices.ErrTooLong)

	// It reads no more, so what it is sent waits here.
	for len(k.got) < cap(k.got) {
		k.got <- got{m: &readerapi.ToReader{}}
	}
	defer func() {
		go func() {
			for range k.got { // Its end is waited for.
			}
		}()
	}()
	var err error
	n := 0
	for ; err == nil && n < 32; n++ {
		err = x.Sound(1, &microphonev1beta1.Sound{Samples: make([]byte, 1<<20-100)})
	}
	require.ErrorIs(t, err, devices.ErrBusy)
	typing := func(id uint64) devices.Action {
		a := press(id)
		a.Request.GetKeyboard().Action = &keyboardv1beta1.Action_Type{Type: &keyboardv1beta1.Type{Text: strings.Repeat("a", 1<<20-100)}}
		return a
	}
	for n, err = 0, nil; err == nil && n < 32; n++ {
		err = x.Perform(typing(uint64(n + 2)))
	}
	require.ErrorIs(t, err, devices.ErrBusy)
	assert.Greater(t, n, 4, "there is room for actions besides sound")
	long := typing(100)
	long.Request.GetKeyboard().GetType().Text = strings.Repeat("a", 1<<20)
	require.ErrorIs(t, x.Perform(long), devices.ErrTooLong)
}

// What is told is bounded by its bytes too: a tree of empty nodes is small on the wire alone.
func TestComputer_ReadsNoMoreThanTheListenerTakes(t *testing.T) {
	x, k := started(t, elements)
	goes := make(chan struct{})
	settled(t, func() error {
		_, err := x.WatchElements(func(devices.Tree) { <-goes })
		return err
	})
	tree := &elementsv1beta1.Tree{}
	for id := range 16384 {
		tree.Nodes = append(tree.Nodes, &elementsv1beta1.Node{Id: uint32(id + 1)})
	}
	var sent atomic.Int32
	go func() {
		for n := range uint64(60) {
			e := &driverv1beta1.DriverEvent{Sequence: n + 1, Event: &driverv1beta1.DriverEvent_Tree{Tree: tree}}
			if k.conn.Send(&readerapi.FromReader{Message: &readerapi.FromReader_Event{Event: &readerapi.Event{Device: elements, Event: raw(t, e)}}}) != nil {
				return
			}
			sent.Add(1)
		}
	}()
	require.Eventually(t, func() bool { return sent.Load() >= 2 }, slow, time.Millisecond)
	time.Sleep(500 * time.Millisecond)
	assert.Less(t, sent.Load(), int32(30), "it waits")
	close(goes)
	require.Eventually(t, func() bool { return sent.Load() == 60 }, slow, time.Millisecond)
}

// lost is a guest nobody reaches.
type lost struct{ tried atomic.Int32 }

func (g *lost) Open(context.Context, string) (*computer.Connections, error) {
	g.tried.Add(1)
	return nil, errors.New("nobody is there")
}

func TestComputer_GivesUpUntilAWake(t *testing.T) {
	made := func(l *told, guest computer.Guest, start func() (net.Conn, computer.Process, error)) *computer.Computer {
		return computer.New(computer.Config{Devices: []computer.Device{{Capability: keyboard}}, Guest: guest, Start: start, Listener: l, Log: slog.New(slog.DiscardHandler)})
	}
	t.Run("a driver", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			guest := &lost{}
			c := made(&told{t: t, ch: make(chan any, 16)}, guest, func() (net.Conn, computer.Process, error) {
				ours, theirs := net.Pipe()
				h := &devicestest.Process{Conn: theirs, Over: make(chan struct{})}
				go func() {
					defer close(h.Over)
					_ = wire.NewConn(theirs, wire.MaxMedia).Send(&readerapi.FromReader{Message: &readerapi.FromReader_Hello{Hello: &readerapi.Hello{}}})
					_, _ = io.Copy(io.Discard, theirs)
				}()
				return ours, h, nil
			})
			defer c.Close()
			time.Sleep(time.Hour)
			require.Equal(t, int32(10), guest.tried.Load())
			require.Equal(t, map[string]computer.State{keyboard: {GivenUp: true, Detail: "reach the driver: nobody is there"}}, c.States())
			c.Sleep()
			c.Wake()
			require.False(t, c.States()[keyboard].GivenUp)
			time.Sleep(time.Hour)
			require.Equal(t, int32(20), guest.tried.Load())
		})
	})
	t.Run("the process", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var tried atomic.Int32
			c := made(&told{t: t, ch: make(chan any, 16)}, &lost{}, func() (net.Conn, computer.Process, error) {
				tried.Add(1)
				return nil, nil, errors.New("it does not start")
			})
			defer c.Close()
			time.Sleep(time.Hour)
			require.Equal(t, int32(10), tried.Load())
			require.True(t, c.States()[keyboard].GivenUp)
			c.Wake()
			time.Sleep(time.Hour)
			require.Equal(t, int32(20), tried.Load())
		})
	})
	t.Run("the process, woken before it is given up", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var tried atomic.Int32
			c := made(&told{t: t, ch: make(chan any, 16)}, &lost{}, func() (net.Conn, computer.Process, error) {
				tried.Add(1)
				return nil, nil, errors.New("it does not start")
			})
			defer c.Close()
			time.Sleep(4 * time.Second) // After 0.25, 0.5, 1 and 2 seconds; the next is after 4.
			require.Equal(t, int32(5), tried.Load())
			c.Sleep()
			c.Wake()
			time.Sleep(time.Millisecond)
			require.Equal(t, int32(6), tried.Load(), "a wake does not wait")
			time.Sleep(time.Second)
			require.Equal(t, int32(8), tried.Load(), "it counts anew")
			time.Sleep(time.Hour)
			require.Equal(t, int32(15), tried.Load())
		})
	})
	t.Run("one that says nothing is ended", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var tried atomic.Int32
			c := made(&told{t: t, ch: make(chan any, 16)}, &lost{}, func() (net.Conn, computer.Process, error) {
				tried.Add(1)
				ours, theirs := net.Pipe()
				h := &devicestest.Process{Conn: theirs, Over: make(chan struct{})}
				go func() { defer close(h.Over); _, _ = io.Copy(io.Discard, theirs) }()
				return ours, h, nil
			})
			defer c.Close()
			time.Sleep(11 * time.Second)
			require.Equal(t, int32(2), tried.Load())
		})
	})
}

func TestComputer_GivesNothingToAProcessThatDidNotSayHello(t *testing.T) {
	x, k := broken(t, keyboard)
	k.say(&readerapi.Up{Device: keyboard, Ready: raw(t, ready(keyboard))})
	select {
	case <-k.Over:
	case <-time.After(slow):
		require.Fail(t, "the process goes on")
	}
	assert.Empty(t, k.got)
	assert.Zero(t, x.guest.Opened(), "the guest was reached for it")
}

func TestNeutral_DoesNotWaitForAProcessThatHangs(t *testing.T) {
	x, k := broken(t, keyboard)
	k.say(&readerapi.Hello{})
	asked[*readerapi.ToReader_Attach](k)
	k.say(&readerapi.Up{Device: keyboard, Ready: raw(t, ready(keyboard))})
	x.wait(keyboard)
	require.Eventually(t, func() bool { return x.Perform(press(1)) == nil }, slow, time.Millisecond)

	start := time.Now()
	confirmed, err := x.Neutral(t.Context(), keyboard)
	require.NoError(t, err)
	assert.False(t, confirmed)
	assert.GreaterOrEqual(t, time.Since(start), 1400*time.Millisecond)
	assert.Less(t, time.Since(start), 5*time.Second)
	e := next[devices.End](x.told)
	assert.Equal(t, computerv1beta1.Outcome_OUTCOME_UNCERTAIN, e.Outcome, "it was told before Neutral returned")
	assert.Equal(t, down(keyboard), next[down](x.told))
	<-k.Over
}

// One that says more than any driver does is read no faster than the bound.
func TestComputer_ReadsAProcessNoFasterThanTheBound(t *testing.T) {
	x, k := broken(t, keyboard)
	k.say(&readerapi.Hello{})
	asked[*readerapi.ToReader_Attach](k)
	k.say(&readerapi.Up{Device: keyboard, Ready: raw(t, ready(keyboard))})
	x.wait(keyboard)
	require.Eventually(t, func() bool { return x.Perform(press(1)) == nil }, slow, time.Millisecond)
	start := time.Now()
	progress := raw(t, &driverv1beta1.ActionProgress{Id: 1})
	for range 50_000 {
		k.say(&readerapi.Progress{Device: keyboard, Progress: progress})
	}
	k.say(&readerapi.End{Device: keyboard, End: raw(t, &driverv1beta1.ActionEnd{Id: 1, Outcome: driverv1beta1.Outcome_OUTCOME_DONE})})
	assert.Equal(t, uint64(1), next[devices.End](x.told).ID)
	assert.GreaterOrEqual(t, time.Since(start), 1500*time.Millisecond)
}

// So it is by the bytes of what it says.
func TestComputer_ReadsAProcessNoMoreBytesThanTheBound(t *testing.T) {
	_, k := started(t, speaker)
	start := time.Now()
	for n := range uint64(40) {
		k.say(&readerapi.Event{Device: speaker, Event: raw(t, &driverv1beta1.DriverEvent{Sequence: n + 1, Event: &driverv1beta1.DriverEvent_Sound{Sound: &speakerv1beta1.Sound{Samples: make([]byte, 1<<20)}}})})
	}
	assert.GreaterOrEqual(t, time.Since(start), 800*time.Millisecond)
}

func TestComputer_EndsAProcessWhoseDeviceOffersTooMuch(t *testing.T) {
	x, k := broken(t, speaker)
	k.say(&readerapi.Hello{})
	asked[*readerapi.ToReader_Attach](k)
	r := ready(speaker)
	r.GetSpeaker().Formats = slices.Repeat(r.GetSpeaker().GetFormats(), 33)
	k.say(&readerapi.Up{Device: speaker, Ready: raw(t, r)})
	ended(t, k)
	require.Eventually(t, func() bool { return strings.Contains(x.log.String(), "66 formats, above 64") }, slow, time.Millisecond)
}

func ended(t *testing.T, k *taken) {
	t.Helper()
	select {
	case <-k.Over:
	case <-time.After(slow):
		require.Fail(t, "the process goes on")
	}
}

func TestComputer_CutsWhatAProcessSaysOfAnEnd(t *testing.T) {
	x, k := started(t, keyboard)
	k.say(&readerapi.Down{Device: keyboard, Detail: strings.Repeat("a", 100_000)})
	require.Eventually(t, func() bool { return strings.Contains(x.log.String(), "a device went down") }, slow, time.Millisecond)
	assert.Contains(t, x.log.String(), strings.Repeat("a", 1024))
	assert.NotContains(t, x.log.String(), strings.Repeat("a", 1025))
}

// A descriptor mica-node does not take is closed, or a process could fill its table.
func TestComputer_ClosesADescriptorItDoesNotTake(t *testing.T) {
	defer debug.SetGCPercent(debug.SetGCPercent(-1)) // The collector closes a file too.
	for name, m := range map[string]proto.Message{
		"with a message that has none": &readerapi.WentNeutral{Device: keyboard},
		"with a pool nobody asked for": &readerapi.PoolOpened{Pool: 9},
		"with Hello":                   nil,
	} {
		t.Run(name, func(t *testing.T) {
			var x *fixture
			var k *taken
			first := m == nil
			if first {
				x, k = broken(t, keyboard)
				m = &readerapi.Hello{}
			} else {
				_, k = started(t, keyboard)
			}
			r, w, err := os.Pipe()
			require.NoError(t, err)
			defer r.Close()
			k.say(m, w)
			require.NoError(t, w.Close())
			ended(t, k)
			require.NoError(t, r.SetReadDeadline(time.Now().Add(5*time.Second)))
			_, err = r.Read(make([]byte, 1))
			assert.ErrorIs(t, err, io.EOF, "it is open still")
			if first {
				assert.Zero(t, x.guest.Opened(), "the guest was reached for it")
			}
		})
	}
}

// deaf is a process that goes on after its connection ended, until it is killed.
type deaf struct {
	once sync.Once
	done chan struct{}
}

func (d *deaf) Kill()                 { d.once.Do(func() { close(d.done) }) }
func (d *deaf) Done() <-chan struct{} { return d.done }
func (d *deaf) Err() error            { return nil }

func TestComputer_KillsAProcessThatEnded(t *testing.T) {
	d := &deaf{done: make(chan struct{})}
	x := awake(t, func() (net.Conn, computer.Process, error) {
		ours, theirs := devicestest.Pair(t)
		err := wire.NewConn(theirs, wire.MaxMedia).Send(&readerapi.FromReader{Message: &readerapi.FromReader_Hello{Hello: &readerapi.Hello{}}})
		return ours, d, err
	}, keyboard)
	require.Eventually(t, func() bool { return x.guest.Opened() == 1 }, slow, time.Millisecond)
	x.Sleep()
	select {
	case <-d.done:
	case <-time.After(slow):
		require.Fail(t, "it goes on")
	}
}

func TestClose_TellsNothingAfter(t *testing.T) {
	x := awake(t, devicestest.Start(t), keyboard, monitor)
	x.wait(keyboard, monitor)
	_, err := x.WatchMonitor(options(1), x.frame)
	require.NoError(t, err)
	next[devices.Frame](x.told)
	x.Close()
	for len(x.ch) > 0 {
		<-x.ch
	}
	time.Sleep(50 * time.Millisecond)
	assert.Empty(t, x.ch)
	assert.True(t, errors.Is(x.Perform(press(1)), devices.ErrDown))
}
