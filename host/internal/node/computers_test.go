package node

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/garamsh/mica/host/internal/devices/computer"
	"github.com/garamsh/mica/host/internal/devices/reader"
	"github.com/garamsh/mica/lib/computerapi"
	"github.com/garamsh/mica/lib/computerapi/driver/v1beta1/driverfake"
	"github.com/garamsh/mica/lib/plugin"
	"github.com/garamsh/mica/lib/runtimeapi/handover"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

const (
	aPointer  = computerapi.CapabilityPointer
	aKeyboard = computerapi.CapabilityKeyboard
	aMonitor  = computerapi.CapabilityMonitor

	fakeOffset = 2 << 20
)

// fakeDrivers are drivers that listen in every fake machine while its guest runs their service, and
// the socket micad gives descriptors on.
type fakeDrivers struct {
	t      *testing.T
	socket string

	mu      sync.Mutex
	at      map[uint32]*fakeDriver
	tickets map[string]*os.File
	// run is that of the next answer, and of every machine; memory is each machine's shared memory.
	run    string
	memory map[string]uint64
}

type fakeDriver struct {
	*driverfake.Driver
	service string
}

func newFakeDrivers(t *testing.T) *fakeDrivers {
	t.Helper()
	dir, err := os.MkdirTemp("", "node") // A Unix socket's path is short.
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	d := &fakeDrivers{t: t, socket: filepath.Join(dir, "r.sock"), at: map[uint32]*fakeDriver{}, tickets: map[string]*os.File{}, run: "run-1", memory: map[string]uint64{}}
	lis, err := net.ListenUnix("unix", &net.UnixAddr{Name: handover.Socket(d.socket), Net: "unix"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = lis.Close() })
	go func() {
		for {
			conn, err := lis.AcceptUnix()
			if err != nil {
				return
			}
			ticket := make([]byte, handover.TicketBytes)
			_, _ = io.ReadFull(conn, ticket)
			d.mu.Lock()
			f := d.tickets[string(ticket)]
			delete(d.tickets, string(ticket))
			d.mu.Unlock()
			if f == nil {
				_ = handover.Refuse(conn)
			} else {
				_ = handover.Give(conn, f)
				_ = f.Close()
			}
			_ = conn.Close()
		}
	}()
	return d
}

func (d *fakeDrivers) listen(port uint32, kind, service string) {
	fake := driverfake.New(driverfake.Options{Kind: kind})
	d.t.Cleanup(fake.Close)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.at[port] = &fakeDriver{fake, service}
}

// ticket answers a ticket for the file. d.mu is held.
func (d *fakeDrivers) ticket(f *os.File) []byte {
	b := make([]byte, handover.TicketBytes)
	copy(b, "ticket "+strconv.Itoa(int(f.Fd()))+" "+strconv.FormatInt(time.Now().UnixNano(), 10))
	d.tickets[string(b)] = f
	return b
}

func failed(message string) error {
	return v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, message)
}

func (f *fakeRuntime) ConnectGuestPort(_ context.Context, req *v1alpha2.ConnectGuestPortRequest) (*v1alpha2.ConnectGuestPortResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.drivers.mu.Lock()
	defer f.drivers.mu.Unlock()
	id := req.GetMachineId()
	d := f.drivers.at[req.GetPort()]
	runs := slices.ContainsFunc(f.merged[id], func(p *v1alpha2.Plugin) bool {
		return slices.ContainsFunc(p.GetServices(), func(s *v1alpha2.PluginService) bool { return d != nil && s.GetName() == d.service })
	})
	if f.machines[id] != v1alpha2.MachineState_MACHINE_STATE_RUNNING || !runs {
		return nil, failed("nothing listens")
	}
	ours, theirs := connected(f.drivers.t)
	go d.Handle(theirs)
	return &v1alpha2.ConnectGuestPortResponse{Ticket: f.drivers.ticket(ours), Run: f.drivers.run}, nil
}

func (f *fakeRuntime) AttachSharedMemory(_ context.Context, req *v1alpha2.AttachSharedMemoryRequest) (*v1alpha2.AttachSharedMemoryResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("AttachSharedMemory " + req.GetMachineId())
	if f.drivers.memory[req.GetMachineId()] != 0 {
		return nil, failed("it has some")
	}
	f.drivers.memory[req.GetMachineId()] = req.GetSizeBytes()
	return &v1alpha2.AttachSharedMemoryResponse{}, nil
}

func (f *fakeRuntime) DetachSharedMemory(ctx context.Context, req *v1alpha2.DetachSharedMemoryRequest) (*v1alpha2.DetachSharedMemoryResponse, error) {
	if hook := current(f, &f.onDetach); hook != nil {
		if err := hook(ctx); err != nil {
			return nil, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("DetachSharedMemory " + req.GetMachineId())
	delete(f.drivers.memory, req.GetMachineId())
	return &v1alpha2.DetachSharedMemoryResponse{}, nil
}

func (f *fakeRuntime) OpenSharedMemory(_ context.Context, req *v1alpha2.OpenSharedMemoryRequest) (*v1alpha2.OpenSharedMemoryResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.drivers.mu.Lock()
	defer f.drivers.mu.Unlock()
	file, err := os.CreateTemp(f.drivers.t.TempDir(), "memory")
	if err == nil {
		err = file.Truncate(fakeOffset + int64(f.drivers.memory[req.GetMachineId()]))
	}
	return &v1alpha2.OpenSharedMemoryResponse{Ticket: f.drivers.ticket(file), OffsetBytes: fakeOffset, Run: f.drivers.run, Memory: file.Name()}, err
}

// connected answers the ends of a connection, the first as a descriptor.
func connected(t *testing.T) (*os.File, net.Conn) {
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Error(err)
		return nil, nil
	}
	file := os.NewFile(uintptr(pair[1]), "theirs")
	defer file.Close()
	conn, err := net.FileConn(file)
	if err != nil {
		t.Error(err)
	}
	return os.NewFile(uintptr(pair[0]), "ours"), conn
}

// inProcess is the program that reads a guest, run by the test.
type inProcess struct {
	conn net.Conn
	done chan struct{}
	err  error
}

func (p *inProcess) Kill()                 { _ = p.conn.Close(); <-p.done }
func (p *inProcess) Done() <-chan struct{} { return p.done }
func (p *inProcess) Err() error            { return p.err }

// devicesFixture is a node that turns on devices of at most 1 MiB of shared memory.
type devicesFixture struct {
	*pluginsFixture
	drivers *fakeDrivers

	mu sync.Mutex
	// started are the limits of the processes that were started, and running how many there are.
	started []uint64
	running int
}

func newDevices(t *testing.T) *devicesFixture {
	t.Helper()
	f := &devicesFixture{pluginsFixture: newPlugins(t, nil, nil), drivers: newFakeDrivers(t)}
	f.rt.mu.Lock()
	f.rt.drivers = f.drivers
	f.rt.mu.Unlock()
	agent := &v1alpha2.GuestAgent{Version: "fake", Features: []string{featurePlugins, featureDrivers, featureSharedMemory}}
	f.rt.setGuest(f.machine(t, ws1), agent)
	f.rt.onRestore = func(id string) { f.rt.setGuest(id, agent) }
	computers := NewComputers(f.plugins.shim, ComputerOptions{Start: f.start, MemoryBytes: 1 << 20, Sockets: map[string]string{testHandler: f.drivers.socket}}, testLog())
	t.Cleanup(computers.Close)
	f.plugins.computers = computers
	return f
}

func (f *devicesFixture) start(_ string, limit uint64) (net.Conn, computer.Process, error) {
	file, theirs := connected(f.drivers.t)
	ours, err := net.FileConn(file)
	if err != nil {
		return nil, nil, err
	}
	_ = file.Close()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started, f.running = append(f.started, limit), f.running+1
	p := &inProcess{conn: theirs, done: make(chan struct{})}
	go func() {
		defer close(p.done)
		p.err = reader.Serve(theirs)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.running--
	}()
	return ours, p, nil
}

func (f *devicesFixture) processes() (started, running int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.started), f.running
}

type wantedDevices map[string]any

// want lists plugins of the fake registry, each with the devices turned on.
func (f *devicesFixture) want(t *testing.T, entries ...map[string]any) {
	t.Helper()
	raw, err := json.Marshal(entries)
	require.NoError(t, err)
	f.sandboxes.objects[ws1].Annotations = map[string]string{AnnotationPlugins: string(raw)}
	f.settle(t)
}

func listed(name string, p testPlugin, devices wantedDevices) map[string]any {
	return map[string]any{"name": name, "ref": "registry.example/" + name + "@" + p.manifest, "devices": devices}
}

// eventually passes until a plugin's message has the text.
func (f *devicesFixture) eventually(t *testing.T, name, text string) pluginStatus {
	t.Helper()
	var s pluginStatus
	require.Eventually(t, func() bool {
		f.plugins.pass(t.Context())
		s = f.state(t, name)
		return strings.Contains(s.Message, text)
	}, 20*time.Second, 10*time.Millisecond, "%s never says %q", name, text)
	return s
}

func withDrivers(t *testing.T, f *devicesFixture, name, drivers string, services ...string) testPlugin {
	t.Helper()
	return addPluginConfig(t, f.reg, plugin.Config{Name: name, Version: "1.0.0", Base: plugin.Base{OSID: "ubuntu", OSVersionID: "24.04", Architecture: "amd64"}, Services: services, Drivers: json.RawMessage(drivers)})
}

const (
	pointerd  = `{"kind":"pointer/v1beta1","contract":"v1beta1","service":"pointerd","port":5001,"settings":{"type":"object","properties":{"speed":{"type":"integer"}}}}`
	keyboardd = `{"kind":"keyboard/v1beta1","contract":"v1beta1","service":"keyboardd","port":5002}`
	monitord  = `{"kind":"monitor/v1beta1","contract":"v1beta1","service":"monitord","port":5003,"sharedMemory":{"slots":3,"slotBytes":262144}}`
	camerad   = `{"kind":"camera/v1alpha1","contract":"v1beta1","service":"camerad","port":"another form"}`
)

// services are those that run in the VM, and whether each is always started again.
func (f *devicesFixture) services(t *testing.T) map[string]bool {
	t.Helper()
	f.rt.mu.Lock()
	defer f.rt.mu.Unlock()
	restart := map[string]bool{}
	for _, p := range f.rt.merged[f.machine(t, ws1)] {
		for _, s := range p.GetServices() {
			restart[s.GetName()] = s.GetRestart() == v1alpha2.RestartPolicy_RESTART_POLICY_ALWAYS
		}
	}
	return restart
}

func TestDevices_ADriverRunsOnlyWhileItsDeviceIsOn(t *testing.T) {
	f := newDevices(t)
	f.drivers.listen(5001, aPointer, "pointerd")
	f.drivers.listen(5002, aKeyboard, "keyboardd")
	p := withDrivers(t, f, "input", "["+pointerd+","+keyboardd+","+camerad+"]", "/bin/pointerd", "/bin/keyboardd", "/bin/camerad", "/bin/sshd")

	f.want(t, listed("input", p, nil))
	s := f.state(t, "input")
	assert.Equal(t, []any{PluginApplied, ReasonPluginApplied}, []any{s.State, s.Reason})
	assert.Contains(t, s.Message, `"camera/v1alpha1" of the contract "v1beta1" is left out`)
	assert.Equal(t, map[string]bool{"sshd": false}, f.services(t))
	started, _ := f.processes()
	assert.Zero(t, started, "a process for a VM with no device on")

	f.want(t, listed("input", p, wantedDevices{aPointer: map[string]any{"speed": 3}}))
	assert.Equal(t, map[string]bool{"sshd": false, "pointerd": true}, f.services(t))
	s = f.eventually(t, "input", aPointer+" is up")
	assert.Equal(t, PluginApplied, s.State)
	started, running := f.processes()
	assert.Equal(t, []int{1, 1}, []int{started, running})
	assert.NotContains(t, strings.Join(f.rt.callsMade(), "\n"), "SharedMemory", "no monitor is on")

	f.want(t, listed("input", p, wantedDevices{aPointer: map[string]any{"speed": 3}, aKeyboard: map[string]any{}}))
	f.eventually(t, "input", aKeyboard+" is up")
	_, running = f.processes()
	assert.Equal(t, 1, running, "a VM has one process")

	f.want(t, listed("input", p, nil))
	assert.Equal(t, map[string]bool{"sshd": false}, f.services(t))
	_, running = f.processes()
	assert.Zero(t, running)
}

// A plugin made before the contract had its beta name is merged without its devices, and its state says
// by name what it asks for. To turn a device of it on is refused.
func TestDevices_RefusesAPluginOfTheAlphaContract(t *testing.T) {
	const old = `{"kind":"pointer/v1alpha1","contract":"v1alpha1","service":"pointerd","port":5001}`
	const left = `"pointer/v1alpha1" of the contract "v1alpha1" is left out, which this node does not know`
	f := newDevices(t)
	f.drivers.listen(5001, aPointer, "pointerd")
	p := withDrivers(t, f, "input", "["+old+"]", "/bin/pointerd", "/bin/sshd")

	f.want(t, listed("input", p, nil))
	s := f.state(t, "input")
	assert.Equal(t, []any{PluginApplied, ReasonPluginApplied}, []any{s.State, s.Reason})
	assert.Contains(t, s.Message, left)

	for _, kind := range []string{"pointer/v1alpha1", aPointer} {
		f.want(t, listed("input", p, wantedDevices{kind: map[string]any{}}))
		s := f.state(t, "input")
		assert.Equal(t, []any{PluginFailed, ReasonDeviceRefused}, []any{s.State, s.Reason}, kind)
		assert.Contains(t, s.Message, fmt.Sprintf("%q is not turned on: the plugin declares no such device", kind))
		assert.Contains(t, s.Message, left, kind)
	}
	assert.Equal(t, map[string]bool{"sshd": false}, f.services(t), "its driver does not run")
	started, _ := f.processes()
	assert.Zero(t, started)
}

func TestDevices_SaysWhyADriverIsNotUp(t *testing.T) {
	f := newDevices(t)
	f.drivers.listen(5001, aPointer, "pointerd")
	p := withDrivers(t, f, "input", "["+pointerd+"]", "/bin/pointerd")
	f.want(t, listed("input", p, wantedDevices{aPointer: map[string]any{"speed": "fast"}}))
	f.eventually(t, "input", "do not fit the declaration")
}

func TestDevices_RefusesADeviceAndMergesItsPlugin(t *testing.T) {
	const wide = `{"kind":"monitor/v1beta1","contract":"v1beta1","service":"monitord","port":5003,"sharedMemory":{"slots":5,"slotBytes":262144}}`
	for name, c := range map[string]struct {
		first, second string
		on            string
		change        func(f *devicesFixture)
		state         PluginState
		reason, why   string
	}{
		"nothing wrong":                    {pointerd, keyboardd, aKeyboard, nil, PluginApplied, ReasonPluginApplied, aKeyboard + " is up"},
		"the device of an earlier plugin":  {pointerd, strings.Replace(pointerd, "5001", "5009", 1), aPointer, nil, PluginFailed, ReasonDeviceRefused, "the plugins first and second both have a driver of the pointer"},
		"the port of an earlier plugin":    {pointerd, strings.Replace(keyboardd, "5002", "5001", 1), aKeyboard, nil, PluginFailed, ReasonDeviceRefused, "the plugins first and second both have a driver on the port 5001"},
		"more memory than the node allows": {pointerd, wide, aMonitor, nil, PluginFailed, ReasonDeviceRefused, "its shared memory is 1310720 bytes, above the 1048576"},
		"one it does not declare":          {pointerd, keyboardd, aMonitor, nil, PluginFailed, ReasonDeviceRefused, "declares no such device"},
		"one the node does not know":       {pointerd, camerad, "camera/v1alpha1", nil, PluginFailed, ReasonDeviceRefused, "declares no such device"},
		"one of a list that is refused":    {pointerd, keyboardd + "," + strings.Replace(monitord, "262144", "1", 1), aKeyboard, nil, PluginFailed, ReasonDeviceRefused, "none of its devices can be turned on"},
		"a node that turns on none":        {pointerd, keyboardd, aKeyboard, func(f *devicesFixture) { f.plugins.computers = nil }, PluginFailed, ReasonDeviceRefused, "this node turns on no devices"},
		"an older Guest Agent": {pointerd, keyboardd, aKeyboard, func(f *devicesFixture) {
			f.rt.setGuest(f.machine(f.drivers.t, ws1), &v1alpha2.GuestAgent{Version: "old", Features: []string{featurePlugins}})
		}, PluginRestartRequired, ReasonAgentLacksDrivers, "needs a newer Guest Agent"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDevices(t)
			f.drivers.listen(5001, aPointer, "pointerd")
			f.drivers.listen(5002, aKeyboard, "keyboardd")
			first := withDrivers(t, f, "first", "["+c.first+"]", "/bin/pointerd")
			second := withDrivers(t, f, "second", "["+c.second+"]", "/bin/pointerd", "/bin/keyboardd", "/bin/monitord", "/bin/camerad", "/bin/sshd")
			if c.change != nil {
				c.change(f)
			}
			f.want(t, listed("first", first, wantedDevices{aPointer: map[string]any{}}), listed("second", second, wantedDevices{c.on: map[string]any{}}))
			s := f.state(t, "second")
			if c.state == PluginApplied {
				s = f.eventually(t, "second", c.why)
			}
			assert.Equal(t, []any{c.state, c.reason}, []any{s.State, s.Reason}, s.Message)
			assert.Contains(t, s.Message, c.why)
			assert.Contains(t, s.Message, "second 1.0.0 merged")
			services := f.services(t)
			assert.Contains(t, services, "sshd", "the plugin itself works")
			assert.Equal(t, c.state == PluginApplied, services["keyboardd"])
			if c.change == nil {
				f.eventually(t, "first", aPointer+" is up")
			}
		})
	}
}

func TestDevices_AreDownWhileTheVMSleeps(t *testing.T) {
	f := newDevices(t)
	f.drivers.listen(5001, aPointer, "pointerd")
	p := withDrivers(t, f, "input", "["+pointerd+"]", "/bin/pointerd")
	on := listed("input", p, wantedDevices{aPointer: map[string]any{}})
	f.want(t, on)
	f.eventually(t, "input", "is up")

	target, _ := f.plugins.shim.vmOf(ws1)
	_, err := pauseVM(t.Context(), target, "a test")
	require.NoError(t, err)
	require.Eventually(t, func() bool { _, running := f.processes(); return running == 0 }, 10*time.Second, time.Millisecond)
	f.settle(t)
	time.Sleep(400 * time.Millisecond)
	started, running := f.processes()
	assert.Equal(t, []int{1, 0}, []int{started, running}, "a process for a VM that sleeps")

	_, err = wakeVM(t.Context(), target)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return f.plugins.computers.states(target.key)[aPointer].Up }, 10*time.Second, time.Millisecond, "it is up again without a pass")
	started, _ = f.processes()
	assert.Equal(t, 2, started)
}

func TestDevices_ComeAgainWhenTheVMWakesFromTheDisk(t *testing.T) {
	f := newDevices(t)
	f.drivers.listen(5001, aPointer, "pointerd")
	p := withDrivers(t, f, "input", "["+pointerd+"]", "/bin/pointerd")
	f.want(t, listed("input", p, wantedDevices{aPointer: map[string]any{}}))
	f.eventually(t, "input", "is up")

	target, _ := f.plugins.shim.vmOf(ws1)
	_, err := pauseVM(t.Context(), target, "a test")
	require.NoError(t, err)
	d := NewDiskSleeper(f.plugins.shim, DiskSleeperOptions{After: time.Nanosecond, Interval: time.Hour}, testLog())
	d.pass(t.Context())
	_, onDisk := f.plugins.shim.onDisk(target)
	require.True(t, onDisk)
	f.settle(t)
	started, running := f.processes()
	assert.Equal(t, []int{1, 0}, []int{started, running}, "a process for a VM on the disk")

	_, err = wakeVM(t.Context(), target)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return f.plugins.computers.states(target.key)[aPointer].Up }, 10*time.Second, time.Millisecond, "it is up again without a pass")
}

func TestDevices_AreNotTurnedOnInAVMThatSleeps(t *testing.T) {
	f := newDevices(t)
	h := f.plugins.shim.heldVMs()[ws1]
	declared, _, err := declarations(plugin.Config{Drivers: json.RawMessage("[" + pointerd + "]")})
	require.NoError(t, err)
	target, _ := f.plugins.shim.vmOf(ws1)
	_, err = pauseVM(t.Context(), target, "a test")
	require.NoError(t, err)
	// As a pass does that read the VM before it was paused.
	on := []deviceOn{{Declaration: declared[0], settings: "{}"}}
	f.plugins.computers.set(t.Context(), h, on, false)
	assert.Empty(t, f.plugins.computers.states(h.key))

	NewDiskSleeper(f.plugins.shim, DiskSleeperOptions{After: time.Nanosecond, Interval: time.Hour}, testLog()).pass(t.Context())
	// A node agent that was started again knows from its records alone that the VM is on the disk.
	f.plugins.shim.sleep.woke(h.key)
	f.plugins.computers.set(t.Context(), h, on, false)
	assert.Empty(t, f.plugins.computers.states(h.key))
}

func TestDevices_ATemplateSnapshotHasNoDriver(t *testing.T) {
	c := plugin.Config{Services: []string{"/bin/pointerd", "/bin/camerad", "/bin/sshd"}, Drivers: json.RawMessage("[" + pointerd + "," + camerad + "]")}
	baked := guestPlugins([]readyPlugin{{pulled: pulledPlugin{config: c}}})
	require.Len(t, baked, 1)
	require.Len(t, baked[0].GetServices(), 1, "nobody turned a device on when a template is baked")
	assert.Equal(t, "sshd", baked[0].GetServices()[0].GetName())
}

func TestDevices_ComeAgainAfterARestartOfTheVM(t *testing.T) {
	f := newDevices(t)
	f.drivers.listen(5001, aPointer, "pointerd")
	p := withDrivers(t, f, "input", "["+pointerd+"]", "/bin/pointerd")
	f.want(t, listed("input", p, wantedDevices{aPointer: map[string]any{}}))
	f.eventually(t, "input", "is up")
	f.sandboxes.objects[ws1].Annotations[AnnotationRestartRequested] = "1"
	f.plugins.pass(t.Context())
	f.eventually(t, "input", "is up")
	started, running := f.processes()
	assert.Equal(t, []int{2, 1}, []int{started, running})
}

func TestDevices_GoWithTheirVM(t *testing.T) {
	f := newDevices(t)
	f.drivers.listen(5001, aPointer, "pointerd")
	p := withDrivers(t, f, "input", "["+pointerd+"]", "/bin/pointerd")
	f.want(t, listed("input", p, wantedDevices{aPointer: map[string]any{}}))
	f.eventually(t, "input", "is up")
	deletePod(t, f.client, "pod-1", "ctr-1")
	f.plugins.pass(t.Context())
	_, running := f.processes()
	assert.Zero(t, running)
}

// The sessions of the run that ended are gone, and new ones number their actions from one again, which
// devices that outlived the run would refuse.
func TestDevices_AVMStartedAgainHasItsDevicesAnew(t *testing.T) {
	f := newDevices(t)
	f.drivers.listen(5001, aPointer, "pointerd")
	p := withDrivers(t, f, "input", "["+pointerd+"]", "/bin/pointerd")
	f.want(t, listed("input", p, wantedDevices{aPointer: map[string]any{}}))
	f.eventually(t, "input", "is up")
	h := f.plugins.shim.heldVMs()[ws1]
	before := f.plugins.computers.held[h.key].Computer

	f.rt.setState(h.machineID, v1alpha2.MachineState_MACHINE_STATE_STOPPED)
	reaches(t, f.plugins.shim, h.key, PhaseEnded)
	require.NoError(t, f.plugins.shim.StartAgain(t.Context(), h.key))
	_, running := f.processes()
	assert.Zero(t, running, "the devices outlive their VM")
	require.NoError(t, f.plugins.shim.StartAgain(t.Context(), "ctr-1"))
	f.eventually(t, "input", "is up")
	assert.NotSame(t, before, f.plugins.computers.held[h.key].Computer)
	started, running := f.processes()
	assert.Equal(t, []int{2, 1}, []int{started, running})
}

func TestDevices_AMonitorIsGivenNewMemoryEachTime(t *testing.T) {
	f := newDevices(t)
	f.drivers.listen(5003, aMonitor, "monitord")
	p := withDrivers(t, f, "screen", "["+monitord+"]", "/bin/monitord")
	f.want(t, listed("screen", p, wantedDevices{aMonitor: map[string]any{}}))
	require.Eventually(t, func() bool { started, _ := f.processes(); return started == 1 }, 10*time.Second, time.Millisecond)
	assert.Equal(t, computer.MemoryLimit(262144), f.started[0])
	// The fake cannot map the guest's path, so the test opens the monitor itself.
	h := f.plugins.shim.heldVMs()[ws1]
	f.plugins.computers.sleep(h.key)
	declared, _, err := declarations(plugin.Config{Drivers: json.RawMessage("[" + monitord + "]")})
	require.NoError(t, err)
	guest := &deviceGuest{of: f.plugins.computers, key: h.key, on: []deviceOn{{Declaration: declared[0]}}}
	for range 2 {
		conns, err := guest.Open(t.Context(), aMonitor)
		require.NoError(t, err)
		m := conns.Memory
		assert.Equal(t, computer.Memory{File: m.File, Path: "/dev/mica/memory", Slots: 3, SlotBytes: 262144, Offset: fakeOffset}, *m)
		info, err := m.File.Stat()
		require.NoError(t, err)
		assert.Equal(t, int64(fakeOffset+3*262144), info.Size())
		for _, file := range []*os.File{conns.Actions, conns.Stop, m.File} {
			require.NoError(t, file.Close())
		}
	}
	calls := slices.DeleteFunc(f.rt.callsMade(), func(c string) bool { return !strings.Contains(c, "SharedMemory") })
	require.GreaterOrEqual(t, len(calls), 4)
	assert.Equal(t, []string{"DetachSharedMemory " + h.machineID, "AttachSharedMemory " + h.machineID}, calls[len(calls)-2:])
}

func TestDevices_ADriverOfAnotherRunOfTheVMIsNotTaken(t *testing.T) {
	f := newDevices(t)
	m := &reached{runtime: f.plugins.shim.runtimes[testHandler], id: f.machine(t, ws1), socket: handover.Socket(f.drivers.socket)}
	f.drivers.listen(5001, aPointer, "pointerd")
	f.rt.mu.Lock()
	f.rt.merged[m.id] = []*v1alpha2.Plugin{{Services: []*v1alpha2.PluginService{{Name: "pointerd"}}}}
	f.rt.mu.Unlock()
	file, err := m.connect(t.Context(), 5001)
	require.NoError(t, err)
	require.NoError(t, file.Close())
	file, err = m.connect(t.Context(), 5001)
	require.NoError(t, err)
	require.NoError(t, file.Close())
	f.drivers.mu.Lock()
	f.drivers.run = "run-2"
	f.drivers.mu.Unlock()
	_, err = m.connect(t.Context(), 5001)
	assert.ErrorContains(t, err, "started again meanwhile")
}

func (f *devicesFixture) memoryOf(id string) uint64 {
	f.rt.mu.Lock()
	defer f.rt.mu.Unlock()
	return f.drivers.memory[id]
}

func TestDevices_AMonitorThatIsTurnedOffLeavesNoMemory(t *testing.T) {
	f := newDevices(t)
	f.drivers.listen(5003, aMonitor, "monitord")
	f.drivers.listen(5001, aPointer, "pointerd")
	p := withDrivers(t, f, "screen", "["+monitord+","+pointerd+"]", "/bin/monitord", "/bin/pointerd")
	id := f.machine(t, ws1)
	on := func() {
		t.Helper()
		f.want(t, listed("screen", p, wantedDevices{aMonitor: map[string]any{}, aPointer: map[string]any{}}))
		require.Eventually(t, func() bool { return f.memoryOf(id) == 3*262144 }, 10*time.Second, time.Millisecond)
	}
	// A pass that comes while micad still answers the opening leaves the memory to the next.
	taken := func(when string) {
		t.Helper()
		require.Eventually(t, func() bool { f.plugins.pass(t.Context()); return f.memoryOf(id) == 0 }, 10*time.Second, 10*time.Millisecond, when)
	}
	on()
	f.want(t, listed("screen", p, wantedDevices{aPointer: map[string]any{}}))
	taken("another device is on")
	on()
	f.want(t, listed("screen", p, nil))
	taken("none is on")

	// What a node agent before this one gave.
	f.rt.mu.Lock()
	f.drivers.memory[id] = 4096
	f.rt.mu.Unlock()
	f.plugins.pass(t.Context())
	assert.Zero(t, f.memoryOf(id))
}

func TestDevices_MemoryThatCannotBeTakenOutIsTriedAgain(t *testing.T) {
	for name, off := range map[string]func(f *devicesFixture, p testPlugin) map[string]string{
		"the device is off": func(_ *devicesFixture, p testPlugin) map[string]string {
			raw, err := json.Marshal(listed("screen", p, nil))
			require.NoError(t, err)
			return listOf(string(raw))
		},
		"the list is taken off": func(*devicesFixture, testPlugin) map[string]string { return nil },
	} {
		t.Run(name, func(t *testing.T) {
			f := newDevices(t)
			f.drivers.listen(5001, aPointer, "pointerd")
			p := withDrivers(t, f, "screen", "["+pointerd+"]", "/bin/pointerd")
			id := f.machine(t, ws1)
			f.want(t, listed("screen", p, wantedDevices{aPointer: map[string]any{}}))
			f.eventually(t, "screen", "is up")
			// A monitor, which this is not, takes it out by itself too.
			f.rt.mu.Lock()
			f.drivers.memory[id] = 4096
			f.rt.mu.Unlock()

			tried := 0
			f.rt.mu.Lock()
			f.rt.onDetach = func(context.Context) error {
				tried++
				if tried <= 4 {
					return failed("the guest does not let go")
				}
				return nil
			}
			f.rt.mu.Unlock()
			f.sandboxes.objects[ws1].Annotations = off(f, p)
			for range 8 {
				f.plugins.pass(t.Context())
			}
			assert.Zero(t, f.memoryOf(id))
			assert.Equal(t, 5, tried, "it is taken out once")
			f.plugins.computers.mu.Lock()
			assert.Empty(t, f.plugins.computers.gave)
			f.plugins.computers.mu.Unlock()
		})
	}
}

// micad goes on with a detach whose client gave up, and a stop takes its turn after it.
func TestDevices_ASilentGuestHoldsUpNeitherThePassNorAStop(t *testing.T) {
	const answers = 4 * time.Second // What micad waits for the guest.
	f := newDevices(t)
	f.drivers.listen(5001, aPointer, "pointerd")
	p := withDrivers(t, f, "screen", "["+pointerd+"]", "/bin/pointerd")
	id := f.machine(t, ws1)
	f.want(t, listed("screen", p, wantedDevices{aPointer: map[string]any{}}))
	f.eventually(t, "screen", "is up")

	var turn sync.Mutex
	var asked atomic.Int32
	letsGo := make(chan struct{})
	f.rt.mu.Lock()
	f.drivers.memory[id] = 4096
	f.rt.onDetach = func(context.Context) error {
		asked.Add(1)
		turn.Lock()
		defer turn.Unlock()
		select {
		case <-letsGo:
			return nil
		case <-time.After(answers):
			return failed("the guest does not answer")
		}
	}
	f.rt.mu.Unlock()
	f.sandboxes.objects[ws1].Annotations = nil
	for range 6 {
		start := time.Now()
		f.plugins.pass(t.Context())
		require.Less(t, time.Since(start), answers-time.Second, "one VM holds up the pass")
		if asked.Load() > 1 {
			break
		}
	}
	assert.Equal(t, int32(1), asked.Load(), "another waits behind the first")
	start := time.Now()
	turn.Lock()
	assert.Less(t, time.Since(start), answers+time.Second, "a stop waits for more than one answer")
	turn.Unlock()

	close(letsGo)
	require.Eventually(t, func() bool { f.plugins.pass(t.Context()); return f.memoryOf(id) == 0 }, 10*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool { f.plugins.pass(t.Context()); return !f.plugins.computers.gaveMemory(id) }, 10*time.Second, 10*time.Millisecond)
}

// An opening that was given up may still have micad asked when the next one comes.
func TestDevices_AnOpeningWaitsForWhatMicadWasAskedBefore(t *testing.T) {
	f := newDevices(t)
	f.drivers.listen(5003, aMonitor, "monitord")
	withDrivers(t, f, "screen", "["+monitord+"]", "/bin/monitord")
	id := f.machine(t, ws1)
	c := f.plugins.computers
	declared, _, err := declarations(plugin.Config{Drivers: json.RawMessage("[" + monitord + "]")})
	require.NoError(t, err)
	d := deviceOn{Declaration: declared[0]}
	guest := &deviceGuest{of: c, key: id, on: []deviceOn{d}}
	m, err := c.reach(id)
	require.NoError(t, err)

	var asked atomic.Int32
	answers := make(chan struct{})
	f.rt.mu.Lock()
	f.rt.onDetach = func(context.Context) error {
		asked.Add(1)
		<-answers
		return nil
	}
	f.rt.mu.Unlock()
	givenUp, cancel := context.WithCancel(t.Context())
	first := make(chan error, 1)
	go func() { _, err := guest.memory(givenUp, m, d); first <- err }()
	require.Eventually(t, func() bool { return asked.Load() == 1 }, 10*time.Second, time.Millisecond)
	cancel()
	require.ErrorIs(t, <-first, context.Canceled)

	short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err = guest.memory(short, m, d)
	require.ErrorIs(t, err, errAsking, "it waits no longer than its own time")

	second := make(chan error, 1)
	go func() {
		memory, err := guest.memory(t.Context(), m, d)
		if err == nil {
			err = memory.File.Close()
		}
		second <- err
	}()
	select {
	case err := <-second:
		require.Fail(t, "the opening did not wait", "%v", err)
	case <-time.After(50 * time.Millisecond):
	}
	assert.Equal(t, int32(1), asked.Load(), "one call at a time")
	close(answers)
	select {
	case err := <-second:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		require.Fail(t, "the opening still waits")
	}
	assert.Equal(t, int32(2), asked.Load())
}

// The memory came after the pass looked at the VM.
func TestDevices_MemoryADeviceWasGivenLateIsTakenOut(t *testing.T) {
	f := newDevices(t)
	id := f.machine(t, ws1)
	c := f.plugins.computers
	f.rt.mu.Lock()
	f.drivers.memory[id] = 4096
	f.rt.mu.Unlock()
	c.mu.Lock()
	c.gave[id] = true
	c.mu.Unlock()
	c.set(t.Context(), f.plugins.shim.heldVMs()[ws1], nil, false)
	assert.Zero(t, f.memoryOf(id))
	assert.False(t, c.gaveMemory(id))
}

// blocking is a log that holds up who says that a device went down.
type blocking struct {
	slog.Handler
	said, goes chan struct{}
}

func (blocking) Enabled(context.Context, slog.Level) bool { return true }
func (b blocking) WithAttrs([]slog.Attr) slog.Handler     { return b }
func (b blocking) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "a device went down" {
		b.said <- struct{}{}
		<-b.goes
	}
	return nil
}

func TestDevices_OneVMsComputerHoldsUpNoOther(t *testing.T) {
	f := newDevices(t)
	log := blocking{slog.DiscardHandler, make(chan struct{}, 64), make(chan struct{})}
	f.plugins.computers.log = slog.New(log)
	f.drivers.listen(5001, aPointer, "pointerd")
	p := withDrivers(t, f, "input", "["+pointerd+"]", "/bin/pointerd")
	f.want(t, listed("input", p, wantedDevices{aPointer: map[string]any{}}))
	c, key := f.plugins.computers, f.plugins.shim.heldVMs()[ws1].key
	require.Eventually(t, func() bool { return c.states(key)[aPointer].Up }, 10*time.Second, time.Millisecond)
	f.drivers.at[5001].Close()
	<-log.said

	for name, ask := range map[string]func(key string){"states": func(key string) { c.states(key) }, "sleep": c.sleep, "wake": c.wake} {
		if name == "wake" {
			c.mu.Lock()
			c.held[key].asleep = true
			c.mu.Unlock()
		}
		go ask(key)
		time.Sleep(20 * time.Millisecond)
		other := make(chan struct{})
		go func() { defer close(other); ask("another VM") }()
		select {
		case <-other:
		case <-time.After(5 * time.Second):
			assert.Fail(t, "it waits for the computer of another VM", name)
		}
	}
	close(log.goes)
}

func TestDevices_AreTurnedOnWithNoPauseMeanwhile(t *testing.T) {
	f := newDevices(t)
	h := f.plugins.shim.heldVMs()[ws1]
	declared, _, err := declarations(plugin.Config{Drivers: json.RawMessage("[" + pointerd + "]")})
	require.NoError(t, err)
	turned := f.plugins.shim.sleep.turning(h.key)
	set := make(chan struct{})
	go func() {
		defer close(set)
		f.plugins.computers.set(t.Context(), h, []deviceOn{{Declaration: declared[0], settings: "{}"}}, false)
	}()
	time.Sleep(100 * time.Millisecond)
	assert.Empty(t, f.plugins.computers.states(h.key), "the VM is being paused or woken")
	turned()
	<-set
	assert.NotEmpty(t, f.plugins.computers.states(h.key))
}

func TestDevices_ArePutDownBeforeAPauseAndComeAgainWhenItFails(t *testing.T) {
	f := newDevices(t)
	f.drivers.listen(5001, aPointer, "pointerd")
	p := withDrivers(t, f, "input", "["+pointerd+"]", "/bin/pointerd")
	f.want(t, listed("input", p, wantedDevices{aPointer: map[string]any{}}))
	f.eventually(t, "input", "is up")
	target, _ := f.plugins.shim.vmOf(ws1)
	asleep := func() bool {
		f.plugins.computers.mu.Lock()
		defer f.plugins.computers.mu.Unlock()
		return f.plugins.computers.held[target.key].asleep
	}
	var before []bool
	f.rt.mu.Lock()
	f.rt.onPause = func(string) error { before = append(before, asleep()); return failed("it does not pause") }
	f.rt.mu.Unlock()
	_, err := pauseVM(t.Context(), target, "a test")
	require.Error(t, err)
	assert.False(t, asleep(), "the VM runs on")

	f.plugins.shim.mu.Lock()
	f.plugins.shim.recs.Containers[target.key].Claims = []heldClaim{{}}
	f.plugins.shim.mu.Unlock()
	require.Error(t, f.plugins.shim.pauseForSnapshot(t.Context(), target))
	assert.Equal(t, []bool{true, true}, before)
}

func TestDevices_MemoryOfAnotherRunOfTheVMIsNotTaken(t *testing.T) {
	f := newDevices(t)
	declared, _, err := declarations(plugin.Config{Drivers: json.RawMessage("[" + monitord + "]")})
	require.NoError(t, err)
	m := &reached{runtime: f.plugins.shim.runtimes[testHandler], id: f.machine(t, ws1), socket: handover.Socket(f.drivers.socket), run: "run-0"}
	_, err = (&deviceGuest{of: f.plugins.computers, key: m.id}).memory(t.Context(), m, deviceOn{Declaration: declared[0]})
	assert.ErrorContains(t, err, "started again meanwhile")
}

// What others wrote is in a plugin's status, which has to fit an annotation.
func TestDevices_WhatIsSaidOfAPluginIsBounded(t *testing.T) {
	f := newDevices(t)
	var many []string
	for n := range 3000 {
		many = append(many, fmt.Sprintf(`{"kind":"d%d/v1","contract":"v1beta1","service":"a","port":5001}`, n))
	}
	p := withDrivers(t, f, "input", "["+strings.Join(many, ",")+"]", "/bin/a")
	f.want(t, listed("input", p, nil))
	s := f.state(t, "input")
	assert.Contains(t, s.Message, "2984 more devices are left out")
	assert.LessOrEqual(t, len(s.Message), maxMessage+3)
	f.want(t, map[string]any{"name": "input", "ref": strings.Repeat("a", 100_000)})
	assert.LessOrEqual(t, len(f.state(t, "input").Message), maxMessage+3)
}

func TestDevices_AreThoseOfTheVMsSessions(t *testing.T) {
	f := newDevices(t)
	f.drivers.listen(5001, aPointer, "pointerd")
	f.drivers.listen(5002, aKeyboard, "keyboardd")
	p := withDrivers(t, f, "input", "["+pointerd+","+keyboardd+"]", "/bin/pointerd", "/bin/keyboardd")
	shim := f.plugins.shim
	policy := &suitePolicy{}
	sessions, err := NewSessions(shim, SessionOptions{Credentials: policy, Authz: policy, Pods: cleanPods(), Dir: t.TempDir()}, testLog())
	require.NoError(t, err)
	t.Cleanup(sessions.Close)
	target, _ := shim.vmOf(ws1)
	devices := func() (names []string) {
		c, err := sessions.computer(t.Context(), target.key, Resource{Sandbox: ws1})
		require.NoError(t, err)
		for _, capability := range c.Description("c", nil, true).GetCapabilities() {
			if name := capability.GetName(); name != computerapi.CapabilitySession && name != computerapi.CapabilityProcess {
				names = append(names, name)
			}
		}
		return names
	}
	f.want(t, listed("input", p, wantedDevices{aPointer: map[string]any{}}))
	assert.Equal(t, []string{aPointer}, devices(), "one that was on before the sessions")
	f.want(t, listed("input", p, wantedDevices{aPointer: map[string]any{}, aKeyboard: map[string]any{}}))
	assert.Equal(t, []string{aPointer, aKeyboard}, devices())
	f.want(t, listed("input", p, nil))
	assert.Empty(t, devices())
}

// Who waits for the condition uses the devices next, at the address the Sandbox names.
func TestDevices_TheConditionIsTrueOnceTheyAreUp(t *testing.T) {
	f := newDevices(t)
	p := withDrivers(t, f, "input", "["+pointerd+"]", "/bin/pointerd")
	f.want(t, listed("input", p, wantedDevices{aPointer: map[string]any{}}))
	starting := f.condition(t, ws1)
	assert.Equal(t, metav1.ConditionUnknown, starting.Status)
	assert.Equal(t, ReasonDeviceStarting, starting.Reason)
	assert.Contains(t, starting.Message, aPointer+" is ")
	assert.Equal(t, PluginApplied, f.state(t, "input").State, "it is merged")
	assert.NotContains(t, f.sandboxes.objects[ws1].Annotations, AnnotationNodeEndpoint)

	f.drivers.listen(5001, aPointer, "pointerd")
	f.eventually(t, "input", "is up")
	assert.Equal(t, metav1.ConditionTrue, f.condition(t, ws1).Status)
	assert.Equal(t, "https://10.0.0.5:7443", f.sandboxes.objects[ws1].Annotations[AnnotationNodeEndpoint])
}

// A Sandbox suspended and resumed between two passes has the status of the VM before, which none of them took off.
func TestDevices_TheConditionOfAVMBeforeIsNotThatOfTheNext(t *testing.T) {
	f := newDevices(t)
	f.drivers.listen(5001, aPointer, "pointerd")
	p := withDrivers(t, f, "input", "["+pointerd+"]", "/bin/pointerd")
	f.want(t, listed("input", p, wantedDevices{aPointer: map[string]any{}}))
	f.eventually(t, "input", "is up")
	require.Equal(t, metav1.ConditionTrue, f.condition(t, ws1).Status)
	agent := &v1alpha2.GuestAgent{Version: "fake", Features: []string{featurePlugins, featureDrivers, featureSharedMemory}}

	deletePod(t, f.client, "pod-1", "ctr-1")
	startPod(t, f.client, "pod-1b", "ctr-1b")

	assert.Nil(t, meta.FindStatusCondition(f.sandboxes.objects[ws1].Conditions, ConditionPlugins), "as the Pod is ready")
	assert.NotContains(t, f.sandboxes.objects[ws1].Annotations, AnnotationPluginsStatus)
	assert.NotNil(t, meta.FindStatusCondition(f.sandboxes.objects[ws1].Conditions, "Ready"), "the others stay")
	f.rt.setGuest(f.machine(t, ws1), agent)
	f.plugins.pass(t.Context())
	assert.Equal(t, metav1.ConditionUnknown, f.condition(t, ws1).Status, "its own devices start")
	f.eventually(t, "input", "is up")
	assert.Equal(t, metav1.ConditionTrue, f.condition(t, ws1).Status)
}
