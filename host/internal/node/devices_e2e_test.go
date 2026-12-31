//go:build e2e_real

package node

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/host/internal/devices"
	"github.com/garamsh/mica/host/internal/devices/confine"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	"github.com/garamsh/mica/lib/runtimeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// realVMs are VMs of a micad that runs, with the monitor of testdata/entry in each.
type realVMs struct {
	shim      *Shim
	runtime   v1alpha2.RuntimeServiceClient
	computers *Computers
	pictures  map[string]*pictures
}

// pictures are what a watch of one VM's monitor was given.
type pictures struct {
	watch devices.MonitorWatch
	given chan picture
}

type picture struct {
	pool   uint64
	slot   uint32
	whole  bool
	pixels []byte
	err    error
}

func (v *realVMs) add(t *testing.T, machineID string) {
	t.Helper()
	v.shim.mu.Lock()
	v.shim.recs.Containers[machineID] = &container{
		ID: machineID, Kind: kindSandbox, Handler: testHandler, MachineID: machineID,
		Pod: pod{Namespace: "e2e", Name: machineID, UID: machineID}, Proc: &process{Status: statusRunning},
	}
	v.shim.mu.Unlock()
	v.computers.set(t.Context(), v.held(t, machineID), []deviceOn{{
		Declaration: driverv1alpha1.Declaration{Kind: aMonitor, Contract: driverv1alpha1.ContractVersion, Service: "monitor", Port: 5003, SharedMemory: &driverv1alpha1.SlotLayout{Slots: 3, SlotBytes: 2 << 20}},
		settings:    "{}",
	}}, false)
	p := &pictures{given: make(chan picture, 64)}
	pools := map[uint64]*devices.Pool{}
	opts := devices.MonitorOptions{Formats: []monitorv1alpha1.Format{monitorv1alpha1.Format_FORMAT_XRGB8888}, Readers: 1, Caller: "e2e", Session: machineID}
	given := func(f devices.Frame) {
		if f.Pool != nil {
			pools[f.Pool.ID] = f.Pool
		}
		at := f.Message.GetSlot()
		got := picture{pool: at.GetPool(), slot: at.GetSlot(), whole: f.Message.GetWhole(), pixels: make([]byte, at.GetLength())}
		_, got.err = pools[got.pool].File.ReadAt(got.pixels, int64(got.slot)*int64(pools[got.pool].SlotBytes))
		p.given <- got
	}
	// A device is up a moment before it takes a watch: it refuses one until its Listener has been told
	// that it is up.
	v.up(t, machineID)
	var err error
	for end := time.Now().Add(time.Minute); ; time.Sleep(time.Millisecond) {
		p.watch, err = v.computers.held[machineID].WatchMonitor(opts, given)
		if !errors.Is(err, devices.ErrDown) || time.Now().After(end) {
			break
		}
	}
	require.NoError(t, err)
	v.pictures[machineID] = p
}

func (v *realVMs) held(t *testing.T, name string) heldVM {
	t.Helper()
	for sandbox, h := range v.shim.heldVMs() {
		if sandbox.Name == name {
			return h
		}
	}
	t.Fatalf("no VM %s", name)
	return heldVM{}
}

func (v *realVMs) up(t *testing.T, name string) {
	t.Helper()
	for end := time.Now().Add(time.Minute); ; time.Sleep(20 * time.Millisecond) {
		s := v.computers.states(name)[aMonitor]
		if s.Up {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("the monitor of %s is not up: %s", name, s.Detail)
		}
	}
}

// next answers the next picture, checked to be one the driver painted: 320 by 200 pixels, black but for
// green squares of 8 pixels on the rows 8 to 15.
func (v *realVMs) next(t *testing.T, name string) picture {
	t.Helper()
	p := v.pictures[name]
	var got picture
	select {
	case got = <-p.given:
	case <-time.After(30 * time.Second):
		t.Fatalf("no picture of %s within 30s: %+v", name, v.computers.states(name))
	}
	require.NoError(t, got.err)
	p.watch.Release(got.pool, got.slot)
	const row = 320 * 4
	require.Len(t, got.pixels, row*200)
	painted := got.pixels[8*row : 16*row]
	require.Zero(t, bytes.Count(got.pixels[:8*row], []byte{0xff})+bytes.Count(got.pixels[16*row:], []byte{0xff}), "pixels nobody painted")
	green := 0
	for i := 1; i < len(painted); i += 4 {
		if painted[i] == 0xff {
			green++
		}
	}
	require.NotZero(t, green, "a picture with nothing painted")
	require.Zero(t, green%64, "a square that is not whole")
	return got
}

// changes checks that the pictures go on changing.
func (v *realVMs) changes(t *testing.T, name string) {
	t.Helper()
	first := v.next(t, name)
	for range 20 {
		if next := v.next(t, name); !bytes.Equal(first.pixels, next.pixels) {
			return
		}
	}
	t.Fatalf("20 pictures of %s are the same", name)
}

// slept has the VM sleep, and answers the first picture in a pool after old, that of before the sleep.
func (v *realVMs) slept(t *testing.T, name string, old uint64, toDisk bool) picture {
	t.Helper()
	target := v.held(t, name).vm(v.shim)
	_, err := pauseVM(t.Context(), target, "a test")
	require.NoError(t, err)
	if toDisk {
		_, err := v.shim.sleepToDisk(t.Context(), name, "a test")
		require.NoError(t, err)
	}
	// The pause does not wait until the process that reads the guest is gone.
	assert.Eventually(t, func() bool { return !v.computers.states(name)[aMonitor].Up }, sessionWait, 10*time.Millisecond)
	_, err = wakeVM(t.Context(), target)
	require.NoError(t, err)
	v.up(t, name)
	first := v.next(t, name)
	for first.pool == old {
		first = v.next(t, name)
	}
	v.changes(t, name)
	return first
}

// TestRealVM_FramesCrossAndGoOnAfterASleepAndInACopy is run by TestE2E_FramesOfAGuestReachTheNodeAgent
// of e2e/, which has made the VM.
func TestRealVM_FramesCrossAndGoOnAfterASleepAndInACopy(t *testing.T) {
	socket, reader, cgroup, machineID := os.Getenv("MICA_E2E_SOCKET"), os.Getenv("MICA_E2E_READER"), os.Getenv("MICA_E2E_READER_CGROUP"), os.Getenv("MICA_E2E_MACHINE")
	for _, input := range []string{socket, reader, cgroup, machineID} {
		require.NotEmpty(t, input, "the end-to-end test of e2e/ runs this one")
	}
	log := slog.New(slog.NewTextHandler(t.Output(), nil))
	conn, err := runtimeapi.Dial(t.Context(), socket)
	require.NoError(t, err)
	defer conn.Close()
	runtime := v1alpha2.NewRuntimeServiceClient(conn)
	shim, err := NewShim(filepath.Join(t.TempDir(), "state.json"), Runtimes{testHandler: runtime}, log, 0)
	require.NoError(t, err)
	defer shim.Close()
	starter, err := confine.New(confine.Config{Program: reader, Cgroup: cgroup, MemoryBytes: 1 << 30, Users: confine.Users{First: 200000, Count: 8}})
	require.NoError(t, err)
	defer starter.Close()
	computers := NewComputers(shim, ComputerOptions{Start: Confined(starter), MemoryBytes: 64 << 20, Sockets: map[string]string{testHandler: socket}}, log)
	defer computers.Close()
	v := &realVMs{shim: shim, runtime: runtime, computers: computers, pictures: map[string]*pictures{}}

	v.add(t, machineID)
	first := v.next(t, machineID)
	assert.True(t, first.whole)
	v.changes(t, machineID)

	for name, toDisk := range map[string]bool{"in memory": false, "on the disk": true} {
		first = v.slept(t, machineID, first.pool, toDisk)
		assert.True(t, first.whole, "the first picture after a sleep %s", name)
	}

	v.copy(t, machineID, "copy")
	v.add(t, "copy")
	v.changes(t, "copy")
	v.up(t, machineID)
	v.changes(t, machineID)

	for _, name := range []string{machineID, "copy"} {
		// As the passes do, each trying again what the one before could not wait for.
		for end := time.Now().Add(time.Minute); ; time.Sleep(100 * time.Millisecond) {
			h := v.held(t, name) // A wake from the disk made it another Machine.
			computers.set(t.Context(), h, nil, true)
			m, err := runtime.InspectMachine(t.Context(), &v1alpha2.InspectMachineRequest{MachineId: h.machineID})
			require.NoError(t, err)
			left := m.GetMachine().GetSharedMemoryBytes()
			if left == 0 {
				break
			}
			require.True(t, time.Now().Before(end), "%s has %d bytes of memory of a device that is off", name, left)
		}
	}
	left, err := filepath.Glob(filepath.Join(cgroup, "*", "cgroup.procs"))
	require.NoError(t, err)
	assert.Empty(t, left, "a process of a VM whose devices are off")
}

// copy makes another VM of the state this one has, which goes on.
func (v *realVMs) copy(t *testing.T, name, as string) {
	t.Helper()
	target := v.held(t, name).vm(v.shim)
	_, err := pauseVM(t.Context(), target, "a copy")
	require.NoError(t, err)
	_, err = v.runtime.SnapshotMachine(t.Context(), &v1alpha2.SnapshotMachineRequest{SnapshotId: as, RequestId: "snapshot-" + as, MachineId: target.machineID})
	require.NoError(t, err)
	_, err = wakeVM(t.Context(), target)
	require.NoError(t, err)
	_, err = v.runtime.RestoreMachine(t.Context(), &v1alpha2.RestoreMachineRequest{MachineId: as, RequestId: "restore-" + as, SnapshotId: as, Hostname: as})
	require.NoError(t, err)
}
