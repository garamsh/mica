package node

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/host/internal/devices"
	"github.com/garamsh/mica/host/internal/devices/computer"
	"github.com/garamsh/mica/host/internal/devices/devicestest"
	"github.com/garamsh/mica/lib/computerapi"
	"github.com/garamsh/mica/lib/computerapi/computer/v1alpha1/computertest"
	pointerv1alpha1 "github.com/garamsh/mica/lib/computerapi/pointer/v1alpha1"
)

// Not for a merge: the real drivers on an Xvfb of this machine, without a VM. It needs Xvfb, LOCAL_WINDOW, the
// program of e2e/testdata/window, and LOCAL_DRIVER, the program mica-device-driver-unix of drivers/:
//
//	go test -run 'TestXLocal|TestXSays' -v ./host/internal/node
type xguest struct {
	t       *testing.T
	display string
	dir     string
	n       int
	mu      sync.Mutex
	pids    map[string]*exec.Cmd
}

func newX(t *testing.T) *xguest {
	ready, says, err := os.Pipe()
	require.NoError(t, err)
	x := exec.Command("Xvfb", "-displayfd", "3", "-screen", "0", "1280x800x24", "-nolisten", "tcp", "-noreset")
	x.ExtraFiles = []*os.File{says}
	require.NoError(t, x.Start())
	t.Cleanup(func() { _ = x.Process.Kill(); _ = x.Wait() })
	_ = says.Close()
	number, err := bufio.NewReader(ready).ReadString('\n')
	require.NoError(t, err)
	dir, _ := os.MkdirTemp("", "x")
	g := &xguest{t: t, display: ":" + strings.TrimSpace(number), dir: dir, pids: map[string]*exec.Cmd{}}
	w := exec.Command(os.Getenv("LOCAL_WINDOW"))
	w.Env = append(os.Environ(), "DISPLAY="+g.display)
	out, _ := w.StdoutPipe()
	require.NoError(t, w.Start())
	t.Cleanup(func() { _ = w.Process.Kill(); _ = w.Wait() })
	_, err = bufio.NewReader(out).ReadString('\n')
	require.NoError(t, err)
	return g
}

func (g *xguest) Close() {
	for _, c := range g.pids {
		_ = c.Process.Kill()
	}
}

func (g *xguest) Give(cfg *computertest.Config) {
	cfg.ClickAt, cfg.KnowsCauses = &pointerv1alpha1.Position{X: 20, Y: 40}, true
	cfg.EndDevice = func(c string) { g.mu.Lock(); defer g.mu.Unlock(); _ = g.pids[c].Process.Kill() }
}

func (g *xguest) Open(_ context.Context, capability string) (*computer.Connections, error) {
	kind, _, _ := strings.Cut(capability, "/")
	g.mu.Lock()
	defer g.mu.Unlock()
	g.n++
	path := filepath.Join(g.dir, fmt.Sprint(kind, g.n))
	if old := g.pids[capability]; old != nil {
		_ = old.Process.Kill()
	}
	d := exec.Command(os.Getenv("LOCAL_DRIVER"), kind, path)
	d.Env = append(os.Environ(), "DISPLAY="+g.display)
	d.Stderr = os.Stderr
	if err := d.Start(); err != nil {
		return nil, err
	}
	go func() { _ = d.Wait() }()
	g.pids[capability] = d
	c := &computer.Connections{}
	for _, f := range []**os.File{&c.Actions, &c.Stop} {
		var conn net.Conn
		var err error
		for range 500 {
			if conn, err = net.Dial("unix", path); err == nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if err != nil {
			return nil, err
		}
		*f, _ = conn.(*net.UnixConn).File()
		_ = conn.Close()
	}
	if capability == computerapi.CapabilityMonitor {
		const slots, bytes = 3, 8294400
		mem := filepath.Join(g.dir, fmt.Sprint("mem", g.n))
		file, err := os.Create(mem)
		if err != nil {
			return nil, err
		}
		_ = file.Truncate((slots*bytes + 2<<20) >> 21 << 21)
		c.Memory = &computer.Memory{File: file, Path: mem, Slots: slots, SlotBytes: bytes}
	}
	return c, nil
}

var xlocalAt func(*testing.T) *servedComputer

func init() {
	_ = syscall.SIGKILL
	xlocalAt = func(t *testing.T) *servedComputer {
		s, shim := newComputer(t)
		g := newX(t)
		computers := NewComputers(shim, ComputerOptions{}, testLog())
		t.Cleanup(g.Close)
		t.Cleanup(computers.Close)
		for key := range shim.running() {
			made := &heldComputer{relay: &devices.Relay{}}
			cfg := computer.Config{Guest: g, Start: devicestest.Start(t), Listener: made.relay, Log: testLog()}
			for _, name := range deskDevices {
				cfg.Devices = append(cfg.Devices, computer.Device{Capability: name, Settings: "{}"})
			}
			made.Computer = computer.New(cfg)
			computers.held[key] = made
			require.Eventually(t, func() bool {
				for _, name := range deskDevices {
					if !made.States()[name].Up {
						return false
					}
				}
				return true
			}, 10*time.Second, time.Millisecond, "%v", made.States())
		}
		s.serve(t, shim, true)
		s.give = g.Give
		return s
	}
}
func TestXLocal(t *testing.T) {
	t.Run("unix", func(t *testing.T) { checkSessions(t, true, xlocalAt, deskDevices...) })
	t.Run("websocket", func(t *testing.T) { checkSessions(t, false, xlocalAt, deskDevices...) })
}
