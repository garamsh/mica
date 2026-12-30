package reader_test

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/host/internal/devices/confine"
	"github.com/garamsh/mica/host/internal/devices/confine/confinetest"
	"github.com/garamsh/mica/host/internal/devices/reader"
	"github.com/garamsh/mica/host/internal/devices/readerapi"
	"github.com/garamsh/mica/lib/computerapi"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/driver/v1alpha1/driverfake"
	elementsv1alpha1 "github.com/garamsh/mica/lib/computerapi/elements/v1alpha1"
	keyboardv1alpha1 "github.com/garamsh/mica/lib/computerapi/keyboard/v1alpha1"
	microphonev1alpha1 "github.com/garamsh/mica/lib/computerapi/microphone/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	speakerv1alpha1 "github.com/garamsh/mica/lib/computerapi/speaker/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

const (
	monitor    = computerapi.CapabilityMonitor
	keyboard   = computerapi.CapabilityKeyboard
	microphone = computerapi.CapabilityMicrophone
	elements   = computerapi.CapabilityElements
	speaker    = computerapi.CapabilitySpeaker
	// slow is more than a busy host takes.
	slow = 20 * time.Second

	slotBytes = 1 << 20
	slots     = 3
)

// The tests run against Serve in this process, and against the program as mica-node starts it.
func TestMain(m *testing.M) {
	confinetest.Main(m, map[string]string{"mica-device-reader": "../../../cmd/mica-device-reader"})
}

// node is mica-node's end.
type node struct {
	t    *testing.T
	conn *wire.Conn
	got  chan got
	// ended answers how Serve or the program ended.
	ended func() error
	// memory is the file a monitor's pictures are in.
	memory string
	// reads is held to have mica-node read nothing.
	reads sync.Mutex
}

type got struct {
	m     *readerapi.FromReader
	files []*os.File
}

// each runs the test against both.
func each(t *testing.T, test func(t *testing.T, n *node)) {
	t.Run("here", func(t *testing.T) {
		ours, theirs := pair(t)
		done := make(chan error, 1)
		go func() { done <- reader.Serve(theirs) }()
		test(t, newNode(t, ours, func() error { return <-done }))
	})
	t.Run("confined", func(t *testing.T) {
		s, err := confine.New(confine.Config{Program: confinetest.Program(t, "mica-device-reader", "mica-device-reader"), Cgroup: confinetest.Cgroup(), MemoryBytes: confinetest.MemoryBytes, Users: confinetest.Users})
		require.NoError(t, err)
		t.Cleanup(s.Close)
		p, err := s.Start("reader", 256<<20)
		require.NoError(t, err)
		conn, err := net.FileConn(p.Conn)
		require.NoError(t, err)
		require.NoError(t, p.Conn.Close())
		test(t, newNode(t, conn, func() error { <-p.Done(); return p.Err() }))
	})
}

func newNode(t *testing.T, conn net.Conn, ended func() error) *node {
	n := &node{t: t, conn: wire.NewConn(conn, wire.MaxMedia), got: make(chan got, 4096), memory: filepath.Join(t.TempDir(), "memory")}
	n.conn.TakeFiles()
	n.ended = func() error {
		end := make(chan error, 1)
		go func() { end <- ended() }()
		select {
		case err := <-end:
			return err
		case <-time.After(slow):
			require.Fail(t, "the reader did not end")
			return nil
		}
	}
	go func() {
		defer close(n.got)
		for {
			m := &readerapi.FromReader{}
			files, err := n.conn.Receive(m)
			if err != nil {
				return
			}
			n.reads.Lock()
			n.reads.Unlock() //nolint:staticcheck // It waits for the test.
			n.got <- got{m, files}
		}
	}()
	t.Cleanup(func() { _ = n.conn.Close() })
	return n
}

// pair answers both ends of a connection.
func pair(t *testing.T) (ours, theirs net.Conn) {
	t.Helper()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	var conns [2]net.Conn
	for i, fd := range fds {
		f := os.NewFile(uintptr(fd), "pair")
		conns[i], err = net.FileConn(f)
		require.NoError(t, err)
		require.NoError(t, f.Close())
		t.Cleanup(func() { _ = conns[i].Close() })
	}
	return conns[0], conns[1]
}

func (n *node) say(m any, files ...*os.File) {
	n.t.Helper()
	to := &readerapi.ToReader{}
	switch m := m.(type) {
	case *readerapi.Attach:
		to.Message = &readerapi.ToReader_Attach{Attach: m}
	case *readerapi.Observe:
		to.Message = &readerapi.ToReader_Observe{Observe: m}
	case *readerapi.SendWhole:
		to.Message = &readerapi.ToReader_SendWhole{SendWhole: m}
	case *readerapi.Perform:
		to.Message = &readerapi.ToReader_Perform{Perform: m}
	case *readerapi.MicrophoneSound:
		to.Message = &readerapi.ToReader_MicrophoneSound{MicrophoneSound: m}
	case *readerapi.Neutral:
		to.Message = &readerapi.ToReader_Neutral{Neutral: m}
	case *readerapi.Hold:
		to.Message = &readerapi.ToReader_Hold{Hold: m}
	case *readerapi.OpenPool:
		to.Message = &readerapi.ToReader_OpenPool{OpenPool: m}
	case *readerapi.ClosePool:
		to.Message = &readerapi.ToReader_ClosePool{ClosePool: m}
	case *readerapi.ReleaseSlots:
		to.Message = &readerapi.ToReader_ReleaseSlots{ReleaseSlots: m}
	case *readerapi.SendPicture:
		to.Message = &readerapi.ToReader_SendPicture{SendPicture: m}
	case *readerapi.Encode:
		to.Message = &readerapi.ToReader_Encode{Encode: m}
	default:
		require.Fail(n.t, "not a message", "%T", m)
	}
	require.NoError(n.t, n.conn.Send(to, files...))
}

// next waits for the next message that holds a T, and passes over the others.
func next[T any](n *node) (T, []*os.File) {
	n.t.Helper()
	for late := time.After(slow); ; {
		select {
		case g, ok := <-n.got:
			require.True(n.t, ok, "the reader ended before it said %T", *new(T))
			if m, ok := g.m.GetMessage().(T); ok {
				return m, g.files
			}
		case <-late:
			require.Fail(n.t, "nothing came", "%T", *new(T))
		}
	}
}

func bytesOf(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(m)
	require.NoError(t, err)
	return b
}

func decoded[T proto.Message](t *testing.T, b []byte, m T) T {
	t.Helper()
	require.NoError(t, proto.Unmarshal(b, m))
	return m
}

// attach gives the reader a device and answers the guest's ends of its connections. The guest's slots
// begin at an offset in the host's file.
func (n *node) attach(device string, offset uint64) []net.Conn {
	n.t.Helper()
	return n.attachWith(&readerapi.Attach{Device: device, Settings: "{}"}, offset)
}

func (n *node) attachWith(a *readerapi.Attach, offset uint64) []net.Conn {
	n.t.Helper()
	var files []*os.File
	var guest []net.Conn
	for range 2 {
		ours, theirs := pair(n.t)
		f, err := ours.(*net.UnixConn).File()
		require.NoError(n.t, err)
		require.NoError(n.t, ours.Close())
		files, guest = append(files, f), append(guest, theirs)
	}
	if a.GetDevice() == monitor {
		host, err := os.Create(n.memory)
		require.NoError(n.t, err)
		require.NoError(n.t, host.Truncate(int64(offset)+slots*slotBytes))
		files = append(files, host)
		a.Memory = &readerapi.Memory{Pool: 7, Path: n.memory, Slots: slots, SlotBytes: slotBytes, Offset: offset}
	}
	n.say(a, files...)
	for _, f := range files {
		require.NoError(n.t, f.Close())
	}
	return guest
}

// up attaches a fake driver of the device.
func (n *node) up(device string) *driverfake.Driver {
	n.t.Helper()
	fake := driverfake.New(driverfake.Options{Kind: device})
	n.t.Cleanup(fake.Close)
	for _, c := range n.attach(device, 0) {
		go fake.Handle(c)
	}
	for late := time.After(slow); ; {
		select {
		case g, ok := <-n.got:
			require.True(n.t, ok, "the reader ended")
			require.Empty(n.t, g.m.GetDown().GetDetail(), "the device did not come up")
			if up := g.m.GetUp(); up != nil {
				require.Equal(n.t, device, up.GetDevice())
				require.NotNil(n.t, decoded(n.t, up.GetReady(), &driverv1alpha1.Ready{}).GetDescription())
				return fake
			}
		case <-late:
			require.Fail(n.t, "the device did not come up")
		}
	}
}

func (n *node) watchMonitor() {
	n.t.Helper()
	n.say(&readerapi.Observe{Device: monitor, Watch: bytesOf(n.t, &driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Monitor{Monitor: &monitorv1alpha1.Watch{}}})})
}

// openPool answers the map a client makes of a new pool.
func (n *node) openPool(id uint64, count uint32) (file *os.File, mem []byte) {
	n.t.Helper()
	n.say(&readerapi.OpenPool{Pool: id, Slots: count, SlotBytes: slotBytes})
	m, files := next[*readerapi.FromReader_PoolOpened](n)
	require.Equal(n.t, id, m.PoolOpened.GetPool())
	require.Len(n.t, files, 1)
	n.t.Cleanup(func() { _ = files[0].Close() })
	mem, err := unix.Mmap(int(files[0].Fd()), 0, int(count)*slotBytes, unix.PROT_READ, unix.MAP_SHARED)
	require.NoError(n.t, err)
	n.t.Cleanup(func() { _ = unix.Munmap(mem) })
	return files[0], mem
}

// picture waits for a picture in the pool and answers its slot, its frame, and its pixels.
func (n *node) picture(pool uint64, mem []byte) (slot uint32, e *driverv1alpha1.DriverEvent, pixels []byte) {
	n.t.Helper()
	for late := time.After(slow); ; {
		select {
		case g, ok := <-n.got:
			require.True(n.t, ok, "the reader ended")
			if ev := g.m.GetEvent(); ev != nil {
				e = decoded(n.t, ev.GetEvent(), &driverv1alpha1.DriverEvent{})
			}
			if f := g.m.GetPoolFrame(); f != nil && f.GetPool() == pool {
				at := int(f.GetSlot()) * slotBytes
				if e == nil {
					return f.GetSlot(), nil, mem[at : at+slotBytes]
				}
				size := e.GetFrame().GetSize()
				return f.GetSlot(), e, mem[at : at+int(size.GetWidth()*size.GetHeight()*4)]
			}
		case <-late:
			require.Fail(n.t, "no picture came")
		}
	}
}

func perform(t *testing.T, id uint64, p *driverv1alpha1.Perform) []byte {
	p.Id, p.ValidFor = id, durationpb.New(time.Minute)
	return bytesOf(t, p)
}

func press() *driverv1alpha1.Perform {
	return &driverv1alpha1.Perform{Action: &driverv1alpha1.Perform_Keyboard{Keyboard: &keyboardv1alpha1.Action{Action: &keyboardv1alpha1.Action_Press{Press: &keyboardv1alpha1.Press{Key: &keyboardv1alpha1.Key{Code: 30}}}}}}
}

func speak() *driverv1alpha1.Perform {
	return &driverv1alpha1.Perform{Action: &driverv1alpha1.Perform_Microphone{Microphone: &microphonev1alpha1.Action{Action: &microphonev1alpha1.Action_Speak{Speak: &microphonev1alpha1.Speak{Format: &microphonev1alpha1.Format{Rate: 48000, Channels: 1}}}}}}
}

func (n *node) end() *driverv1alpha1.ActionEnd {
	n.t.Helper()
	m, _ := next[*readerapi.FromReader_End](n)
	return decoded(n.t, m.End.GetEnd(), &driverv1alpha1.ActionEnd{})
}

func TestReader_PicturesOfTheGuestComeInAPoolNobodyElseWrites(t *testing.T) {
	each(t, func(t *testing.T, n *node) {
		fake := n.up(monitor)
		file, mem := n.openPool(1, 3)
		n.watchMonitor()

		_, e, pixels := n.picture(1, mem)
		require.NotNil(t, e)
		assert.Zero(t, len(bytes.Trim(pixels, "\x00")), "the fake's first picture is black")
		fake.Change()
		slot, e, pixels := n.picture(1, mem)
		require.Len(t, e.GetFrame().GetDamage(), 1, "the change is in one square of the screen")
		assert.Contains(t, pixels, byte(0xff), "the change is in the pool")
		n.say(&readerapi.ReleaseSlots{Pool: 1, Slots: []uint32{slot}})

		// What a client could do with the descriptor.
		info, err := file.Stat()
		require.NoError(t, err)
		assert.Equal(t, int64(3*slotBytes), info.Size())
		assert.Error(t, unix.Ftruncate(int(file.Fd()), 0))
		assert.Error(t, unix.Ftruncate(int(file.Fd()), 4*slotBytes))
		_, err = file.WriteAt([]byte("x"), 0)
		assert.Error(t, err)
		_, err = unix.Mmap(int(file.Fd()), 0, slotBytes, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
		assert.Error(t, err)
		_, err = unix.FcntlInt(file.Fd(), unix.F_ADD_SEALS, unix.F_SEAL_WRITE)
		assert.ErrorIs(t, err, unix.EPERM, "the seals are final")
		assert.Error(t, unix.Fallocate(int(file.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, 0, slotBytes))
		if again, err := os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", file.Fd()), os.O_RDWR, 0); err == nil {
			defer again.Close()
			_, err = unix.Mmap(int(again.Fd()), 0, slotBytes, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
			assert.Error(t, err, "nor one opened from it")
		}
	})
}

func TestReader_AHeldSlotIsNotWrittenAndTheNewestPictureWaitsForOne(t *testing.T) {
	each(t, func(t *testing.T, n *node) {
		fake := n.up(monitor)
		n.watchMonitor()
		_, full := n.openPool(1, 1)
		held, _, pixels := n.picture(1, full)
		before := bytes.Clone(pixels)
		_, other := n.openPool(2, 8)
		_, _, _ = n.picture(2, other)

		var last *driverv1alpha1.DriverEvent
		for range 5 {
			fake.Change()
			var s uint32
			s, last, _ = n.picture(2, other)
			n.say(&readerapi.ReleaseSlots{Pool: 2, Slots: []uint32{s}})
		}
		assert.Equal(t, before, pixels, "the slot a client holds was written")
		assert.Equal(t, uint64(6), last.GetSequence())

		n.say(&readerapi.ReleaseSlots{Pool: 1, Slots: []uint32{held}})
		_, _, _ = n.picture(1, full)
		assert.NotEqual(t, before, pixels, "the newest picture came once the slot was free")

		n.say(&readerapi.ReleaseSlots{Pool: 1, Slots: []uint32{held}})
		n.say(&readerapi.SendPicture{Pool: 1})
		_, _, _ = n.picture(1, full)

		n.say(&readerapi.ClosePool{Pool: 1})
		fake.Change()
		s, _, _ := n.picture(2, other)
		assert.Less(t, s, uint32(8), "the other pool goes on")
	})
}

func TestReader_EachDeviceDoesWhatItIsAsked(t *testing.T) {
	each(t, func(t *testing.T, n *node) {
		n.up(keyboard)
		n.up(microphone)
		n.up(speaker)
		n.up(elements)

		n.say(&readerapi.Hold{Device: keyboard, Held: true})
		n.say(&readerapi.Perform{Device: keyboard, Perform: perform(t, 1, press())})
		e := n.end()
		assert.Equal(t, []any{uint64(1), driverv1alpha1.Outcome_OUTCOME_DONE}, []any{e.GetId(), e.GetOutcome()})

		n.say(&readerapi.Neutral{Device: keyboard, Number: 9})
		is, _ := next[*readerapi.FromReader_IsNeutral](n)
		assert.Equal(t, []any{keyboard, uint64(9), true}, []any{is.IsNeutral.GetDevice(), is.IsNeutral.GetNumber(), is.IsNeutral.GetConfirmed()})
		n.say(&readerapi.Perform{Device: keyboard, Perform: perform(t, 2, press())})
		assert.Equal(t, driverv1alpha1.Outcome_OUTCOME_DONE, n.end().GetOutcome(), "after a stop it takes actions")

		n.say(&readerapi.Perform{Device: microphone, Perform: perform(t, 3, speak())})
		n.say(&readerapi.MicrophoneSound{Device: microphone, Id: 3, Sound: bytesOf(t, &microphonev1alpha1.Sound{Samples: make([]byte, 960), Last: true})})
		assert.Equal(t, driverv1alpha1.Outcome_OUTCOME_DONE, n.end().GetOutcome())

		n.say(&readerapi.Observe{Device: speaker, Watch: bytesOf(t, &driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Speaker{Speaker: &speakerv1alpha1.Watch{}}})})
		ev, _ := next[*readerapi.FromReader_Event](n)
		assert.NotNil(t, decoded(t, ev.Event.GetEvent(), &driverv1alpha1.DriverEvent{}).GetSound())
		n.say(&readerapi.Observe{Device: speaker, Watch: bytesOf(t, &driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Off{Off: &driverv1alpha1.Off{}}})})

		n.say(&readerapi.Observe{Device: elements, Watch: bytesOf(t, &driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Elements{Elements: &elementsv1alpha1.Watch{}}})})
		n.say(&readerapi.SendWhole{Device: elements})
		for {
			ev, _ := next[*readerapi.FromReader_Event](n)
			if e := decoded(t, ev.Event.GetEvent(), &driverv1alpha1.DriverEvent{}); e.GetTree() != nil && e.GetAnswers() == 1 {
				break
			}
		}
	})
}

func TestReader_SaysHelloFirst(t *testing.T) {
	each(t, func(t *testing.T, n *node) {
		select {
		case g := <-n.got:
			assert.NotNil(t, g.m.GetHello(), "it said %v", g.m)
		case <-time.After(slow):
			require.Fail(t, "it said nothing")
		}
	})
}

func TestReader_SaysWhyAnActionIsNotDone(t *testing.T) {
	each(t, func(t *testing.T, n *node) {
		n.up(microphone)
		// Held, or the driver would cancel the Speak by itself.
		n.say(&readerapi.Hold{Device: microphone, Held: true})
		n.say(&readerapi.Perform{Device: microphone, Perform: perform(t, 1, speak())})
		n.say(&readerapi.MicrophoneSound{Device: microphone, Id: 1, Sound: bytesOf(t, &microphonev1alpha1.Sound{Samples: make([]byte, wire.MaxDriver)})})
		assert.Equal(t, driverv1alpha1.Outcome_OUTCOME_CANCELLED, n.end().GetOutcome(), "a Speak ends whose sound the driver cannot be given")

		n.up(keyboard)
		n.say(&readerapi.Perform{Device: keyboard, Perform: perform(t, 2, press())})
		require.Equal(t, driverv1alpha1.Outcome_OUTCOME_DONE, n.end().GetOutcome())
		// Nobody holds the device, so the driver is told nothing and lets the key go.
		next[*readerapi.FromReader_WentNeutral](n)
		n.say(&readerapi.Perform{Device: keyboard, Perform: perform(t, 3, press())})
		assert.Equal(t, driverv1alpha1.Outcome_OUTCOME_OLD_EPOCH, n.end().GetOutcome())
	})
}

// A driver may be the user's of the computer, who is root in it.
func TestReader_ADriverThatBreaksTheContractEndsAloneAndCanComeAgain(t *testing.T) {
	each(t, func(t *testing.T, n *node) {
		n.up(keyboard)
		for _, first := range [][]byte{{0xff, 0xff, 0xff, 0xff}, {0, 0, 0, 3, 0xff, 0xff, 0xff}, {0, 0, 0, 0}} {
			guest := n.attach(monitor, 0)
			_, err := guest[0].Write(first)
			require.NoError(t, err)
			down, _ := next[*readerapi.FromReader_Down](n)
			assert.Equal(t, monitor, down.Down.GetDevice())
			assert.NotEmpty(t, down.Down.GetDetail())
		}

		fake := n.up(monitor)
		n.watchMonitor()
		_, mem := n.openPool(1, 3)
		n.picture(1, mem)
		n.say(&readerapi.Perform{Device: keyboard, Perform: perform(t, 1, press())})
		assert.Equal(t, uint64(1), n.end().GetId(), "the keyboard was not hit")

		fake.Close()
		down, _ := next[*readerapi.FromReader_Down](n)
		assert.Equal(t, monitor, down.Down.GetDevice())
		n.say(&readerapi.SendPicture{Pool: 1})
		n.say(&readerapi.Perform{Device: monitor, Perform: perform(t, 2, press())})
		n.say(&readerapi.Neutral{Device: monitor, Number: 1})
		for g := range n.got {
			require.Nil(t, g.m.GetPoolFrame(), "a picture of the driver that ended")
			require.Nil(t, g.m.GetEnd(), "its Down said it")
			if is := g.m.GetIsNeutral(); is != nil {
				require.False(t, is.GetConfirmed())
				break
			}
		}
		n.up(monitor)
	})
}

// doubling is a schema of levels that each refer to the next twice, below the keyword when one is given, so
// that it has two to their number of parts and an error for each.
func doubling(levels int, keyword string) string {
	next := func(n int) string {
		ref := fmt.Sprintf(`{"$ref":"#/$defs/%d"}`, n)
		if keyword == "" {
			return ref
		}
		return "{" + strings.ReplaceAll(keyword, "?", ref) + "}"
	}
	b := &strings.Builder{}
	b.WriteString(`{"$ref":"#/$defs/0","$defs":{`)
	for n := range levels {
		fmt.Fprintf(b, `"%d":{"allOf":[%s,%s]},`, n, next(n+1), next(n+1))
	}
	fmt.Fprintf(b, `"%d":{"type":"string"}}}`, levels)
	return b.String()
}

// fifty is a schema that refers fifty times to one with keywords.
func fifty(keywords string) string {
	return `{"allOf":[` + strings.Repeat(`{"$ref":"#/$defs/a"},`, 49) + `{"$ref":"#/$defs/a"}],"$defs":{"a":{` + keywords + `}}}`
}

// names are n strings of a JSON list.
func names(n int) string {
	b := &strings.Builder{}
	for i := range n {
		fmt.Fprintf(b, `"n%d",`, i)
	}
	return strings.TrimSuffix(b.String(), ",")
}

func TestReader_OpensADeviceWithSettingsItsDeclarationTakes(t *testing.T) {
	const schema = `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","properties":{"dpi":{"$ref":"#/$defs/dpi"}},"additionalProperties":false,"$defs":{"dpi":{"type":"integer","minimum":72,"pattern":"^a"}}}`
	each(t, func(t *testing.T, n *node) {
		for _, c := range []struct{ name, schema, settings, why string }{
			{"another type", schema, `{"dpi":"96"}`, "do not fit"},
			{"below the least", schema, `{"dpi":71}`, "do not fit"},
			{"one that is not declared", schema, `{"size":1}`, "do not fit"},
			{"some for a device that has none", "", `{"dpi":96}`, "declares no settings"},
			{"no object", schema, `[]`, "not a JSON object"},
			{"no JSON", schema, `{`, "not JSON"},
			{"a schema on the network", `{"$ref":"http://127.0.0.1/a"}`, `{}`, "outside the declaration"},
			{"a schema in a file", `{"$ref":"file:///etc/passwd"}`, `{}`, "outside the declaration"},
			{"no schema", `{"type":3}`, `{}`, "are no schema"},
			{"which does not fit", schema, `{"dpi":"96"}`, "at '/dpi': got string, want integer"},
			{"a long value", `{"properties":{"dpi":{"pattern":"^b"}}}`, `{"dpi":"` + strings.Repeat("a", 100_000) + `"}`, "at '/dpi': 'aaa"},
			{"a schema of itself", `{"properties":{"a":{"$ref":"#"}}}`, `{}`, "refer to themselves"},
			{"a deep schema", strings.Repeat(`{"not":`, 70) + "{}" + strings.Repeat("}", 70), `{}`, "nested more than 64 deep"},
			{"a dynamic schema", `{"$dynamicAnchor":"a","properties":{"a":{"$dynamicRef":"#a"}}}`, `{}`, "$dynamicRef"},
			{"a schema that grows as it is followed", doubling(20, ""), `{"a":1}`, "too much to check"},
			{"nearly 10000 parts", doubling(11, ""), `{}`, "do not fit"}, // 8190 parts.
			{"above 10000 parts", doubling(12, ""), `{}`, "too much to check"},
			{"many required names", fifty(`"required":[` + names(300) + `]`), `{}`, "too much to check"},
			{"many required names with another", fifty(`"dependentRequired":{"a":[` + names(300) + `]}`), `{"a":1}`, "too much to check"},
			{"many required names as a dependency", fifty(`"dependencies":{"a":[` + names(300) + `]}`), `{"a":1}`, "too much to check"},
			{"many values", fifty(`"enum":[` + names(300) + `]`), `{}`, "too much to check"},
			{"a value of many", fifty(`"const":{"a":[` + names(300) + `]}`), `{}`, "too much to check"},
			{"a pattern often", fifty(`"properties":{"a":{"pattern":"b{300}"}}`), `{"a":"a"}`, "too much to check"},
			{"a pattern of names often", fifty(`"patternProperties":{"b{300}":false}`), `{"b":"a"}`, "too much to check"},
			{"a pattern and a long value", `{"properties":{"a":{"pattern":"b{1000}"}}}`, `{"a":"` + strings.Repeat("a", 1100) + `"}`, "too much to check"},
			{"a long pattern", `{"properties":{"a":{"pattern":"` + strings.Repeat("b", 1025) + `"}}}`, `{"a":"a"}`, "more than 1024 bytes"},
			{"a pattern as long as one may be", `{"properties":{"a":{"pattern":"` + strings.Repeat("b", 1024) + `"}}}`, `{"a":"a"}`, "do not fit"},
			{"a pattern that repeats much", `{"properties":{"a":{"pattern":"` + strings.Repeat("b{1000}", 11) + `"}}}`, `{"a":"a"}`, "written out"},
			{"a pattern that repeats a group", `{"properties":{"a":{"pattern":"(` + strings.Repeat("b", 900) + `){12,}"}}}`, `{"a":"a"}`, "written out"},
			{"a pattern that repeats nearly as much as one may", `{"properties":{"a":{"pattern":"` + strings.Repeat("b{1000}", 9) + `"}}}`, `{"a":"a"}`, "do not fit"},
			{"a pattern that is none", `{"properties":{"a":{"pattern":"("}}}`, `{"a":"a"}`, "are no schema"},
			{"patterns that repeat much together", `{"properties":{"a":{"pattern":"` + strings.Repeat("b{1000}", 6) + `"},"b":{"pattern":"` + strings.Repeat("c{1000}", 6) + `"}}}`, `{"a":"a"}`, "written out"},
			{"a setting with a high exponent", `{"properties":{"a":{"minimum":1}}}`, `{"a":1e2000000}`, "exponent"},
			{"a setting with a low exponent", `{"properties":{"a":{"minimum":1}}}`, `{"a":[1E-1001]}`, "exponent"},
			{"a setting with an exponent past any number", `{"properties":{"a":{"minimum":1}}}`, `{"a":1e99999999999999999999}`, "exponent"},
			{"a setting of many digits", `{"properties":{"a":{"minimum":1}}}`, `{"a":0.` + strings.Repeat("1", 100) + `}`, "more than 100 digits"},
			{"a schema with a high exponent", `{"properties":{"a":{"multipleOf":1e2000000}}}`, `{"a":1}`, "exponent"},
			{"an exponent as high as one may be", `{"properties":{"a":{"maximum":1}}}`, `{"a":1e1000}`, "do not fit"},
			{"a recursive schema", `{"$schema":"https://json-schema.org/draft/2019-09/schema","properties":{"a":{"$recursiveRef":"#"}}}`, `{}`, "$recursiveRef"},
			{"nearly 1 MiB of parts by bytes", doubling(8, ""), `{"a":"` + strings.Repeat("a", 900) + `"}`, "do not fit"}, // 1022 parts.
			{"above 1 MiB of parts by bytes", doubling(8, ""), `{"a":"` + strings.Repeat("a", 1100) + `"}`, "too much to check"},
		} {
			guest := n.attachWith(&readerapi.Attach{Device: keyboard, Settings: c.settings, SettingsSchema: []byte(c.schema)}, 0)
			down, _ := next[*readerapi.FromReader_Down](n)
			assert.Contains(t, down.Down.GetDetail(), c.why, c.name)
			assert.LessOrEqual(t, len(down.Down.GetDetail()), 1024, c.name)
			assert.LessOrEqual(t, strings.Count(down.Down.GetDetail(), "want "), 1, "%s: it says more than the first", c.name)
			_, err := guest[0].Read(make([]byte, 1))
			assert.ErrorIs(t, err, io.EOF, "%s: the driver was told something", c.name)
		}
		// Whatever keyword a schema is under, it counts.
		for _, keyword := range []string{
			`"not":?`, `"anyOf":[?]`, `"oneOf":[?]`, `"if":?`, `"if":true,"then":?`, `"if":false,"else":?`, `"properties":{"a":?}`, `"patternProperties":{"a":?}`,
			`"additionalProperties":?`, `"propertyNames":?`, `"unevaluatedProperties":?`, `"dependentSchemas":{"a":?}`, `"prefixItems":[?]`, `"items":?`, `"contains":?`, `"unevaluatedItems":?`,
		} {
			n.attachWith(&readerapi.Attach{Device: keyboard, Settings: `{}`, SettingsSchema: []byte(doubling(14, keyword))}, 0)
			down, _ := next[*readerapi.FromReader_Down](n)
			assert.Contains(t, down.Down.GetDetail(), "too much to check", keyword)
		}
		fake := driverfake.New(driverfake.Options{Kind: keyboard})
		t.Cleanup(fake.Close)
		for _, conn := range n.attachWith(&readerapi.Attach{Device: keyboard, Settings: `{"dpi":96}`, SettingsSchema: []byte(schema)}, 0) {
			go fake.Handle(conn)
		}
		up, _ := next[*readerapi.FromReader_Up](n)
		assert.Equal(t, keyboard, up.Up.GetDevice())
	})
}

// raw is a driver the test speaks for.
type raw struct{ actions, stop *wire.Conn }

// raw attaches a device whose driver said that it is ready and nothing since.
func (n *node) raw(ready *driverv1alpha1.Ready, device string) raw {
	n.t.Helper()
	guest := n.attach(device, 0)
	d := raw{wire.NewConn(guest[0], wire.MaxDriver), wire.NewConn(guest[1], wire.MaxDriver)}
	for _, c := range []*wire.Conn{d.actions, d.stop} {
		_, err := c.Receive(&driverv1alpha1.Preamble{})
		require.NoError(n.t, err)
	}
	_, err := d.actions.Receive(&driverv1alpha1.HostMessage{})
	require.NoError(n.t, err)
	ready.MaxSilence = durationpb.New(time.Second)
	require.NoError(n.t, d.actions.Send(&driverv1alpha1.DriverMessage{Message: &driverv1alpha1.DriverMessage_Ready{Ready: ready}}))
	up, _ := next[*readerapi.FromReader_Up](n)
	require.Equal(n.t, device, up.Up.GetDevice())
	return d
}

func readyElements() *driverv1alpha1.Ready {
	return &driverv1alpha1.Ready{Description: &driverv1alpha1.Ready_Elements{Elements: &elementsv1alpha1.Description{MaxNodes: 2}}}
}

func (n *node) watchElements() {
	n.t.Helper()
	n.say(&readerapi.Observe{Device: elements, Watch: bytesOf(n.t, &driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Elements{Elements: &elementsv1alpha1.Watch{}}})})
}

func (d raw) tree(sequence uint64, bytes int) error {
	t := &elementsv1alpha1.Tree{Nodes: []*elementsv1alpha1.Node{{Id: 1, Name: string(make([]byte, bytes))}}}
	return d.actions.Send(&driverv1alpha1.DriverMessage{Message: &driverv1alpha1.DriverMessage_Event{Event: &driverv1alpha1.DriverEvent{Sequence: sequence, Event: &driverv1alpha1.DriverEvent_Tree{Tree: t}}}})
}

func TestReader_ADriverThatReadsNothingEndsAlone(t *testing.T) {
	each(t, func(t *testing.T, n *node) {
		n.up(keyboard)
		n.raw(readyElements(), elements)
		long := &elementsv1alpha1.Action{Action: &elementsv1alpha1.Action_SetValue{SetValue: &elementsv1alpha1.SetValue{Value: string(make([]byte, 1<<20-200))}}}
		// Each fills the most that waits by a sixth.
		for id := uint64(1); id <= 8; id++ {
			n.say(&readerapi.Perform{Device: elements, Perform: perform(t, id, &driverv1alpha1.Perform{Action: &driverv1alpha1.Perform_Elements{Elements: &driverv1alpha1.ElementsAction{Tree: 1, Action: long}}})})
		}
		require.Equal(t, driverv1alpha1.Outcome_OUTCOME_FAILED, n.end().GetOutcome(), "there is no room for the last")
		// What is small still fits, until it does not either.
		start := time.Now()
		for range 10_000 {
			n.watchElements()
		}
		down, _ := next[*readerapi.FromReader_Down](n)
		assert.Equal(t, elements, down.Down.GetDevice())
		assert.Less(t, time.Since(start), 4*time.Second, "before the driver is ended for what it did not read")
		n.say(&readerapi.Perform{Device: keyboard, Perform: perform(t, 9, press())})
		e := n.end()
		for e.GetId() != 9 {
			e = n.end()
		}
		assert.Equal(t, driverv1alpha1.Outcome_OUTCOME_DONE, e.GetOutcome(), "the keyboard was not hit")
	})
}

func TestReader_OneDevicesFloodDoesNotDelayAnothersStop(t *testing.T) {
	each(t, func(t *testing.T, n *node) {
		n.up(keyboard)
		d := n.raw(readyElements(), elements)
		n.watchElements()
		go func() {
			for sequence := uint64(1); d.tree(sequence, 1) == nil; sequence++ {
			}
		}()
		next[*readerapi.FromReader_Event](n)
		var longest time.Duration
		// Through what the elements may say at once, and through what is read late.
		for number, start := uint64(0), time.Now(); time.Since(start) < 1500*time.Millisecond; number++ {
			at := time.Now()
			n.say(&readerapi.Neutral{Device: keyboard, Number: number})
			is, _ := next[*readerapi.FromReader_IsNeutral](n)
			require.True(t, is.IsNeutral.GetConfirmed())
			longest = max(longest, time.Since(at))
		}
		t.Logf("the longest stop took %v", longest)
		assert.Less(t, longest, 200*time.Millisecond)
	})
}

// The process keeps nothing for a mica-node that does not read: the guest waits.
func TestReader_KeepsNothingForMicaNodeThatDoesNotRead(t *testing.T) {
	each(t, func(t *testing.T, n *node) {
		d := n.raw(readyElements(), elements)
		n.watchElements()
		full := make(chan int, 1)
		go func() {
			for sent := 1; ; sent++ {
				wrote := make(chan error, 1)
				go func() { wrote <- d.tree(uint64(sent), 900_000) }()
				select {
				case err := <-wrote:
					if err != nil {
						full <- -1
						return
					}
				case <-time.After(2 * time.Second): // The pace alone takes a quarter of one.
					full <- sent
					return
				}
			}
		}()
		n.reads.Lock()
		sent := <-full
		n.reads.Unlock()
		assert.Positive(t, sent, "the connection ended")
		assert.LessOrEqual(t, sent, 8, "what the connections and one message on its way hold")
	})
}

// A pool that is opened once the watch is off gets no picture of it.
func TestReader_NoPictureIsLeftOfAWatchThatIsOff(t *testing.T) {
	each(t, func(t *testing.T, n *node) {
		fake := n.up(monitor)
		over := make(chan struct{})
		var left atomic.Int64 // The fake keeps each change until a picture of it goes out.
		go func() {
			for {
				select {
				case <-over:
					return
				default:
				}
				if left.Add(-1) < 0 {
					time.Sleep(10 * time.Microsecond)
					continue
				}
				fake.Change()
			}
		}()
		defer close(over)
		for id := range uint64(100) {
			left.Store(20_000)
			n.watchMonitor()
			next[*readerapi.FromReader_Event](n)
			n.say(&readerapi.Observe{Device: monitor, Watch: bytesOf(t, &driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Off{Off: &driverv1alpha1.Off{}}})})
			n.say(&readerapi.OpenPool{Pool: id + 1, Slots: 1, SlotBytes: slotBytes})
			n.say(&readerapi.Neutral{Device: monitor, Number: id})
			for told := false; !told; {
				g, open := <-n.got
				require.True(t, open)
				require.Nil(t, g.m.GetPoolFrame())
				for _, f := range g.files {
					require.NoError(t, f.Close())
				}
				told = g.m.GetIsNeutral() != nil
			}
			n.say(&readerapi.ClosePool{Pool: id + 1})
		}
	})
}

// The first slot does not begin where the file does, and the picture is not as wide as its rows.
func TestReader_ReadsTheSlotWhereItIs(t *testing.T) {
	each(t, func(t *testing.T, n *node) {
		const offset, stride = 2 << 20, 256
		guest := n.attach(monitor, offset)
		says := wire.NewConn(guest[0], wire.MaxDriver)
		size := &monitorv1alpha1.Size{Width: 16, Height: 16}
		require.NoError(t, says.Send(&driverv1alpha1.DriverMessage{Message: &driverv1alpha1.DriverMessage_Ready{Ready: &driverv1alpha1.Ready{
			MaxSilence: durationpb.New(time.Second), Description: &driverv1alpha1.Ready_Monitor{Monitor: &monitorv1alpha1.Description{Size: size}},
		}}}))
		next[*readerapi.FromReader_Up](n)
		n.watchMonitor()
		_, mem := n.openPool(1, 2)
		_, err := says.Receive(&driverv1alpha1.Preamble{})
		require.NoError(t, err)
		for m := (&driverv1alpha1.HostMessage{}); m.GetWatch() == nil; {
			_, err := says.Receive(m)
			require.NoError(t, err)
		}

		host, err := os.OpenFile(n.memory, os.O_RDWR, 0)
		require.NoError(t, err)
		defer host.Close()
		var want []byte
		for y := range int64(16) {
			row := bytes.Repeat([]byte{byte(y + 1)}, 64)
			want = append(want, row...)
			_, err = host.WriteAt(row, offset+slotBytes+y*stride)
			require.NoError(t, err)
		}
		require.NoError(t, says.Send(&driverv1alpha1.DriverMessage{Message: &driverv1alpha1.DriverMessage_Event{Event: &driverv1alpha1.DriverEvent{Sequence: 1, Event: &driverv1alpha1.DriverEvent_Frame{Frame: &monitorv1alpha1.Frame{
			Size: size, Format: monitorv1alpha1.Format_FORMAT_XRGB8888, Stride: stride, Whole: true,
			Pixels: &monitorv1alpha1.Frame_Slot{Slot: &monitorv1alpha1.Slot{Pool: 7, Slot: 1, Length: 15*stride + 64}},
		}}}}}))
		_, _, pixels := n.picture(1, mem)
		assert.Equal(t, want, pixels)

		// The same pixels again, which the driver says have changed.
		again := func(sequence uint64) {
			require.NoError(t, says.Send(&driverv1alpha1.DriverMessage{Message: &driverv1alpha1.DriverMessage_Event{Event: &driverv1alpha1.DriverEvent{Sequence: sequence, Event: &driverv1alpha1.DriverEvent_Frame{Frame: &monitorv1alpha1.Frame{
				Size: size, Format: monitorv1alpha1.Format_FORMAT_XRGB8888, Stride: stride, Whole: true, Damage: []*monitorv1alpha1.Rect{{Width: 1, Height: 1}},
				Pixels: &monitorv1alpha1.Frame_Slot{Slot: &monitorv1alpha1.Slot{Pool: 7, Slot: 1, Length: 15*stride + 64}},
			}}}}}))
		}
		for m := (&driverv1alpha1.HostMessage{}); m.GetReleaseSlot() == nil; {
			_, err := says.Receive(m)
			require.NoError(t, err)
		}
		again(2)
		same, _ := next[*readerapi.FromReader_Event](n)
		assert.True(t, same.Event.GetSame(), "what changed is told by the pixels")

		// A file that is cut short ends the device and not the program.
		require.NoError(t, host.Truncate(offset))
		for m := (&driverv1alpha1.HostMessage{}); m.GetReleaseSlot() == nil; {
			_, err := says.Receive(m)
			require.NoError(t, err)
		}
		again(3)
		down, _ := next[*readerapi.FromReader_Down](n)
		assert.Equal(t, monitor, down.Down.GetDevice())
		n.up(keyboard)
	})
}

// A picture that does not fit a pool is not cut to it.
func TestReader_APictureAboveAPoolsSlotsEndsTheMonitor(t *testing.T) {
	each(t, func(t *testing.T, n *node) {
		n.up(monitor)
		n.say(&readerapi.OpenPool{Pool: 1, Slots: 2, SlotBytes: 4096})
		n.watchMonitor()
		for late := time.After(slow); ; {
			select {
			case g, ok := <-n.got:
				require.True(t, ok, "the reader ended")
				require.Nil(t, g.m.GetPoolFrame())
				if g.m.GetDown() != nil {
					return
				}
			case <-late:
				require.Fail(t, "the monitor goes on")
			}
		}
	})
}

// A device takes what it is asked from the moment it is told of. It is asked at once each time, since
// what comes too early for it is lost without a word.
func TestReader_ADeviceThatIsUpTakesAnAction(t *testing.T) {
	each(t, func(t *testing.T, n *node) {
		for id := range uint64(200) {
			fake := n.up(keyboard)
			n.say(&readerapi.Perform{Device: keyboard, Perform: perform(t, id+1, press())})
			require.Equal(t, driverv1alpha1.Outcome_OUTCOME_DONE, n.end().GetOutcome())
			fake.Close()
			next[*readerapi.FromReader_Down](n)
		}
	})
}

func TestReader_EndsWithItsConnection(t *testing.T) {
	each(t, func(t *testing.T, n *node) {
		n.up(keyboard)
		guest := n.attach(monitor, 0) // One that says nothing.
		n.say(&readerapi.OpenPool{Pool: 1, Slots: 3, SlotBytes: slotBytes})
		require.NoError(t, n.conn.Close())
		require.NoError(t, n.ended())
		require.NoError(t, guest[0].SetReadDeadline(time.Now().Add(slow)))
		for b := make([]byte, 4096); ; {
			if _, err := guest[0].Read(b); err != nil {
				require.NotErrorIs(t, err, os.ErrDeadlineExceeded, "the guest still has its connection")
				break
			}
		}
	})
}

func TestReader_EndsWithoutAFailureWhenMicaNodeLeftMessagesUnread(t *testing.T) {
	ours, theirs := pair(t)
	done := make(chan error, 1)
	go func() { done <- reader.Serve(theirs) }()
	_, err := ours.Read(make([]byte, 1)) // Hello has more.
	require.NoError(t, err)
	require.NoError(t, ours.Close())
	require.NoError(t, <-done)
}

// mica-node is trusted, so what does not fit is a defect, and the process ends instead of guessing.
func TestReader_EndsOnWhatDoesNotFit(t *testing.T) {
	for name, m := range map[string]any{
		"a pool of nothing":            &readerapi.OpenPool{Pool: 1},
		"a pool of slots of nothing":   &readerapi.OpenPool{Pool: 1, Slots: 1},
		"a pool of too many slots":     &readerapi.OpenPool{Pool: 1, Slots: 1<<10 + 1, SlotBytes: slotBytes},
		"a pool of too large slots":    &readerapi.OpenPool{Pool: 1, Slots: 1, SlotBytes: 1<<30 + 1},
		"a pool above every bound":     &readerapi.OpenPool{Pool: 1, Slots: 1 << 31, SlotBytes: 1 << 62},
		"a pool that is not there":     &readerapi.ClosePool{Pool: 5},
		"slots of none":                &readerapi.ReleaseSlots{Pool: 5, Slots: []uint32{0}},
		"a picture in none":            &readerapi.SendPicture{Pool: 5},
		"a device without connections": &readerapi.Attach{Device: keyboard},
		"no watch":                     &readerapi.Observe{Device: keyboard, Watch: []byte{0xff}},
		"no action":                    &readerapi.Perform{Device: keyboard, Perform: []byte{0xff}},
		"no sound":                     &readerapi.MicrophoneSound{Device: keyboard, Sound: []byte{0xff}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, n *node) {
				n.say(m)
				assert.Error(t, n.ended())
			})
		})
	}
	each(t, func(t *testing.T, n *node) {
		n.openPool(1, 2)
		n.say(&readerapi.ReleaseSlots{Pool: 1, Slots: []uint32{2}})
		assert.Error(t, n.ended())
	})
	each(t, func(t *testing.T, n *node) {
		n.openPool(1, 2)
		n.say(&readerapi.OpenPool{Pool: 1, Slots: 2, SlotBytes: slotBytes})
		assert.Error(t, n.ended())
	})
}
