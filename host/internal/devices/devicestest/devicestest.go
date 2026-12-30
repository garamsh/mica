// Package devicestest gives the tests of who uses a computer's devices a guest with fake drivers, and
// the process that reads it in the process of the test.
package devicestest

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/host/internal/devices/computer"
	"github.com/garamsh/mica/host/internal/devices/reader"
	"github.com/garamsh/mica/lib/computerapi"
	"github.com/garamsh/mica/lib/computerapi/computer/v1alpha1/computertest"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/driver/v1alpha1/driverfake"
	pointerv1alpha1 "github.com/garamsh/mica/lib/computerapi/pointer/v1alpha1"
)

const (
	// SlotBytes is what each slot of a monitor's shared memory has.
	SlotBytes = 1 << 20
	slots     = 3
)

// Process is a computer's process whose part this process plays, for as long as Conn, its end of the
// connection, is open. Who plays it sets Ended before it closes Over.
type Process struct {
	Conn  net.Conn
	Over  chan struct{}
	Ended error
}

// Kill implements computer.Process.
func (p *Process) Kill() { _ = p.Conn.Close(); <-p.Over }

// Done implements computer.Process.
func (p *Process) Done() <-chan struct{} { return p.Over }

// Err implements computer.Process.
func (p *Process) Err() error { return p.Ended }

// Start starts the reader of a computer in this process, as computer.Config has it.
func Start(t *testing.T) func() (net.Conn, computer.Process, error) {
	return func() (net.Conn, computer.Process, error) {
		ours, theirs := Pair(t)
		p := &Process{Conn: theirs, Over: make(chan struct{})}
		go func() { defer close(p.Over); p.Ended = reader.Serve(theirs) }()
		return ours, p, nil
	}
}

// Pair answers both ends of a connection.
func Pair(t *testing.T) (ours, theirs net.Conn) {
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

// Guest runs a fake driver for each device, a new one each time it is opened. It is made before the
// computer and closed after it.
type Guest struct {
	t   *testing.T
	dir string
	// acted is told of each action a driver did.
	acted func(capability string, action *driverv1alpha1.Perform)

	mu     sync.Mutex
	fakes  map[string]*driverfake.Driver
	opened int
}

// NewGuest makes a guest. acted, which may be nil, is told of each action a driver did, and waits for
// nothing.
func NewGuest(t *testing.T, acted func(capability string, action *driverv1alpha1.Perform)) *Guest {
	t.Helper()
	return &Guest{t: t, dir: t.TempDir(), acted: acted, fakes: map[string]*driverfake.Driver{}}
}

// redraw is how long the program of a desk takes to show what an action did.
const redraw = 10 * time.Millisecond

// NewDesk makes a guest whose screen shows what its pointer and its keyboard do.
func NewDesk(t *testing.T) *Guest {
	t.Helper()
	var g *Guest
	g = NewGuest(t, func(_ string, action *driverv1alpha1.Perform) {
		at := action.GetPointer().GetClick().GetAt()
		if at == nil && action.GetKeyboard() == nil {
			return
		}
		time.AfterFunc(redraw, func() {
			switch screen := g.Fake(computerapi.CapabilityMonitor); {
			case screen == nil:
			case at != nil:
				screen.Paint(at.GetX(), at.GetY())
			default:
				screen.Change()
			}
		})
	})
	return g
}

// Give sets what the conformance suite of the Computer contract does to the devices of a desk.
func (g *Guest) Give(cfg *computertest.Config) {
	cfg.ClickAt, cfg.KnowsCauses = &pointerv1alpha1.Position{X: 20, Y: 40}, true
	cfg.EndDevice = func(capability string) { g.Fake(capability).Close() }
	cfg.StallDevice = func(capability string) { g.Fake(capability).Stall() }
}

// Open implements computer.Guest.
func (g *Guest) Open(_ context.Context, capability string) (*computer.Connections, error) {
	options := driverfake.Options{Kind: capability}
	if g.acted != nil {
		options.Acted = func(action *driverv1alpha1.Perform) { g.acted(capability, action) }
	}
	fake := driverfake.New(options)
	g.mu.Lock()
	defer g.mu.Unlock()
	if old := g.fakes[capability]; old != nil {
		old.Close()
	}
	g.fakes[capability] = fake
	g.opened++
	c := &computer.Connections{}
	for _, f := range []**os.File{&c.Actions, &c.Stop} {
		ours, theirs := Pair(g.t)
		go fake.Handle(theirs)
		file, err := ours.(*net.UnixConn).File()
		if err != nil {
			return nil, err
		}
		_ = ours.Close()
		*f = file
	}
	if capability == computerapi.CapabilityMonitor {
		path := filepath.Join(g.dir, fmt.Sprint("memory", g.opened))
		file, err := os.Create(path)
		if err == nil {
			err = file.Truncate(slots * SlotBytes)
		}
		if err != nil {
			return nil, err
		}
		c.Memory = &computer.Memory{File: file, Path: path, Slots: slots, SlotBytes: SlotBytes}
	}
	return c, nil
}

// Fake answers the driver of a device that was opened last, or nil.
func (g *Guest) Fake(capability string) *driverfake.Driver {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.fakes[capability]
}

// Opened answers how often a device was opened.
func (g *Guest) Opened() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.opened
}

// Close ends every driver.
func (g *Guest) Close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, f := range g.fakes {
		f.Close()
	}
}
