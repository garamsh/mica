//go:build plugins_real

package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/computerapi"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	keyboardv1alpha1 "github.com/garamsh/mica/lib/computerapi/keyboard/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	pointerv1alpha1 "github.com/garamsh/mica/lib/computerapi/pointer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
	"github.com/garamsh/mica/lib/plugin"
	"github.com/garamsh/mica/lib/runtimeapi"
	"github.com/garamsh/mica/lib/runtimeapi/handover"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// ready is how long a service may take from the plugin's start to its first answer.
const ready = time.Minute

func input(t *testing.T, name string) string {
	t.Helper()
	value := os.Getenv(name)
	require.NotEmpty(t, value, "%s is not set: make test-display-plugin says what it is", name)
	return value
}

type descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
}

// built is one plugin of an image layout.
type built struct {
	layout string
	config plugin.Config
	layers []descriptor
}

func (b built) blob(digest string) string {
	return filepath.Join(b.layout, "blobs", "sha256", strings.TrimPrefix(digest, "sha256:"))
}

func readJSON(t *testing.T, path string, to any) {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, to), path)
}

func plugins(t *testing.T, layout string) []built {
	t.Helper()
	var index struct {
		Manifests []descriptor `json:"manifests"`
	}
	readJSON(t, filepath.Join(layout, "index.json"), &index)
	var all []built
	for _, m := range index.Manifests {
		b := built{layout: layout}
		var manifest struct {
			Config descriptor   `json:"config"`
			Layers []descriptor `json:"layers"`
		}
		readJSON(t, b.blob(m.Digest), &manifest)
		readJSON(t, b.blob(manifest.Config.Digest), &b.config)
		b.layers = manifest.Layers
		all = append(all, b)
	}
	require.NotEmpty(t, all, "the layout holds no plugin")
	return all
}

// machine is a running VM.
type machine struct {
	t      *testing.T
	id     string
	socket string
	client v1alpha2.RuntimeServiceClient
	execs  int
	opened []net.Conn
	// wanted is the list of plugins the guest was given.
	wanted []*v1alpha2.Plugin
}

var restarts = map[plugin.RestartPolicy]v1alpha2.RestartPolicy{
	plugin.RestartNo:        v1alpha2.RestartPolicy_RESTART_POLICY_NO,
	plugin.RestartOnFailure: v1alpha2.RestartPolicy_RESTART_POLICY_ON_FAILURE,
	plugin.RestartAlways:    v1alpha2.RestartPolicy_RESTART_POLICY_ALWAYS,
}

func start(t *testing.T, image string) *machine {
	t.Helper()
	m := &machine{t: t, socket: input(t, "MICAD_SOCKET"), id: "display-" + strconv.FormatInt(time.Now().UnixNano(), 36)}
	conn, err := runtimeapi.Dial(t.Context(), m.socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	m.client = v1alpha2.NewRuntimeServiceClient(conn)
	repository, digest, ok := strings.Cut(image, "@")
	require.True(t, ok, "%s names no digest", image)
	_, err = m.client.PullImage(t.Context(), &v1alpha2.PullImageRequest{Image: &v1alpha2.ImageRef{Repository: repository, Digest: digest}})
	require.NoError(t, err)
	_, err = m.client.CreateMachine(t.Context(), &v1alpha2.CreateMachineRequest{
		MachineId: m.id, RequestId: m.id, ImageDigest: digest,
		Resources:     &v1alpha2.Resources{CpuCount: 2, MemoryBytes: 1 << 30},
		RootDiskBytes: 2 << 30,
		Command:       []string{"/bin/sh", "-c", "exec sleep infinity"},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, err := m.client.StopMachine(ctx, &v1alpha2.StopMachineRequest{MachineId: m.id, GracePeriod: durationpb.New(time.Second)})
		assert.NoError(t, err)
		_, err = m.client.DeleteMachine(ctx, &v1alpha2.DeleteMachineRequest{MachineId: m.id})
		assert.NoError(t, err)
	})
	_, err = m.client.StartMachine(t.Context(), &v1alpha2.StartMachineRequest{MachineId: m.id})
	require.NoError(t, err)
	// A Pod's VM has these names from the Guest Agent, and this one, which is no Pod's, has none. x11vnc
	// and a driver whose screen is gone look for localhost, and would wait for a resolver that this VM
	// does not reach: 5 seconds each time.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, err := m.run(`printf '127.0.0.1\tlocalhost\n::1\tlocalhost\n' >/etc/hosts`)
		assert.NoError(c, err)
	}, ready, 200*time.Millisecond)
	return m
}

// turnOn merges the plugin as the node agent does.
func (m *machine) turnOn(b built) {
	m.t.Helper()
	p := &v1alpha2.Plugin{
		Name: b.config.Name,
		Base: &v1alpha2.PluginBase{OsId: b.config.Base.OSID, OsVersionId: b.config.Base.OSVersionID, Architecture: b.config.Base.Architecture},
	}
	for _, l := range b.layers {
		data, err := os.ReadFile(b.blob(l.Digest))
		require.NoError(m.t, err)
		require.NoError(m.t, os.WriteFile(filepath.Join(input(m.t, "MICAD_LAYERS"), strings.TrimPrefix(l.Digest, "sha256:")), data, 0o444))
		_, err = m.client.AttachLayer(m.t.Context(), &v1alpha2.AttachLayerRequest{MachineId: m.id, Digest: l.Digest})
		require.NoError(m.t, err)
		if l.MediaType == plugin.MediaTypeEtcLayer {
			p.EtcLayer = l.Digest
		} else {
			p.UsrLayer = l.Digest
		}
	}
	services, unknown := b.config.GuestServices()
	require.Empty(m.t, unknown)
	for _, s := range services {
		p.Services = append(p.Services, &v1alpha2.PluginService{Name: s.Name, Argv: s.Argv, Restart: restarts[s.Restart]})
	}
	m.wanted = []*v1alpha2.Plugin{p}
}

// services gives the guest its list, which starts what does not run yet, and answers how each service is.
func (m *machine) services() map[string]*v1alpha2.PluginServiceExec {
	m.t.Helper()
	applied, err := m.client.ApplyPlugins(m.t.Context(), &v1alpha2.ApplyPluginsRequest{MachineId: m.id, Plugins: m.wanted})
	require.NoError(m.t, err)
	all := map[string]*v1alpha2.PluginServiceExec{}
	for _, s := range applied.GetServices() {
		all[s.GetService()] = s
	}
	return all
}

// run runs a shell script in the VM and answers what it wrote.
func (m *machine) run(script string) (string, error) {
	m.execs++
	id := fmt.Sprintf("%s-%d", m.id, m.execs)
	if _, err := m.client.Exec(m.t.Context(), &v1alpha2.ExecRequest{
		ExecId: id, RequestId: id, MachineId: m.id, Command: []string{"/bin/bash", "-c", script}, TimeoutSeconds: 60,
	}); err != nil {
		return "", err
	}
	stream, err := m.client.ReadExecOutput(m.t.Context(), &v1alpha2.ReadExecOutputRequest{MachineId: m.id, ExecId: id})
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	for {
		part, err := stream.Recv()
		if err != nil {
			return out.String(), errors.Join(err, errors.New("the output ended before the command"))
		}
		if c := part.GetChunk(); c != nil {
			out.Write(c.GetData())
			continue
		}
		if r := part.GetRecord(); r.GetStatus() != v1alpha2.ExecStatus_EXEC_STATUS_EXITED || r.GetExitCode() != 0 {
			return out.String(), fmt.Errorf("the command ended %s with %d: %s", r.GetStatus(), r.GetExitCode(), out.String())
		}
		return out.String(), nil
	}
}

// connect opens a connection to a driver's port, as the driver's host does.
func (m *machine) connect(port uint32) (*wire.Conn, net.Conn, error) {
	answer, err := m.client.ConnectGuestPort(m.t.Context(), &v1alpha2.ConnectGuestPortRequest{MachineId: m.id, Port: port})
	if err != nil {
		return nil, nil, err
	}
	file, err := handover.Receive(m.t.Context(), handover.Socket(m.socket), answer.GetTicket())
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	raw, err := net.FileConn(file)
	if err != nil {
		return nil, nil, err
	}
	m.t.Cleanup(func() { _ = raw.Close() })
	m.opened = append(m.opened, raw)
	return wire.NewConn(raw, wire.MaxDriver), raw, raw.SetDeadline(time.Now().Add(ready))
}

// hangUp closes every connection to the drivers, as a host that ends does.
func (m *machine) hangUp() {
	for _, raw := range m.opened {
		_ = raw.Close()
	}
	m.opened = nil
}

// listens waits until the driver takes connections.
func (m *machine) listens(d driverv1alpha1.Declaration) {
	m.t.Helper()
	require.EventuallyWithT(m.t, func(c *assert.CollectT) {
		_, raw, err := m.connect(d.Port)
		if assert.NoError(c, err, d.Kind) {
			_ = raw.Close()
		}
	}, ready, 200*time.Millisecond)
}

// open opens the device and answers its actions connection and what it says it is.
func (m *machine) open(d driverv1alpha1.Declaration) (*wire.Conn, *driverv1alpha1.Ready) {
	t := m.t
	t.Helper()
	pair := uint64(time.Now().UnixNano())
	channel := func(which driverv1alpha1.Channel) *wire.Conn {
		conn, _, err := m.connect(d.Port)
		require.NoError(t, err)
		require.NoError(t, conn.Send(&driverv1alpha1.Preamble{Kind: d.Kind, Channel: which, Pair: pair}))
		return conn
	}
	actions := channel(driverv1alpha1.Channel_CHANNEL_ACTIONS)
	channel(driverv1alpha1.Channel_CHANNEL_STOP)
	open := &driverv1alpha1.Open{Settings: "{}", Epoch: 1}
	if d.SharedMemory != nil {
		// A file of the guest's stands in for the memory the host will give.
		const path = "/tmp/frames"
		_, err := m.run(fmt.Sprintf("truncate -s %d %s", (uint64(d.SharedMemory.Slots)*d.SharedMemory.SlotBytes+2<<20)>>21<<21, path))
		require.NoError(t, err)
		open.Memory = &driverv1alpha1.SharedMemory{Pool: 1, Path: path, Slots: d.SharedMemory.Slots, SlotBytes: d.SharedMemory.SlotBytes}
	}
	require.NoError(t, actions.Send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Open{Open: open}}))
	said := &driverv1alpha1.DriverMessage{}
	_, err := actions.Receive(said)
	require.NoError(t, err)
	require.NotNil(t, said.GetReady(), "%s: %v", d.Kind, said)
	// A driver lets go of what is held once its host is silent. This ends with the connection.
	go func() {
		for actions.Send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_KeepAlive{KeepAlive: &driverv1alpha1.KeepAlive{}}}) == nil {
			time.Sleep(200 * time.Millisecond)
		}
	}()
	return actions, said.GetReady()
}

// press performs the first action of a connection, a press, and waits until it is done.
func (m *machine) press(actions *wire.Conn, p *driverv1alpha1.Perform) {
	m.t.Helper()
	p.Id, p.Epoch, p.ValidFor = 1, 1, durationpb.New(10*time.Second)
	require.NoError(m.t, actions.Send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Perform{Perform: p}}))
	for {
		said := &driverv1alpha1.DriverMessage{}
		_, err := actions.Receive(said)
		require.NoError(m.t, err)
		if e := said.GetActionEnd(); e != nil {
			require.Equal(m.t, driverv1alpha1.Outcome_OUTCOME_DONE.String(), e.GetOutcome().String(), "%s", e.GetDetail())
			return
		}
	}
}

// openAll opens every driver, sees a picture of the screen, and with hold presses a key and a button.
func (m *machine) openAll(declared []driverv1alpha1.Declaration, hold bool) {
	t := m.t
	t.Helper()
	for _, d := range declared {
		actions, is := m.open(d)
		switch d.Kind {
		case computerapi.CapabilityMonitor:
			size := is.GetMonitor().GetSize()
			assert.Equal(t, [2]uint32{1280, 800}, [2]uint32{size.GetWidth(), size.GetHeight()})
			require.NoError(t, actions.Send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Watch{Watch: &driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Monitor{Monitor: &monitorv1alpha1.Watch{}}}}}))
			said := &driverv1alpha1.DriverMessage{}
			_, err := actions.Receive(said)
			require.NoError(t, err)
			assert.True(t, said.GetEvent().GetFrame().GetWhole(), "%v", said)
		case computerapi.CapabilityPointer:
			assert.NotEmpty(t, is.GetPointer().GetButtons())
			if hold {
				const left = 272
				m.press(actions, &driverv1alpha1.Perform{Action: &driverv1alpha1.Perform_Pointer{Pointer: &pointerv1alpha1.Action{Action: &pointerv1alpha1.Action_Press{Press: &pointerv1alpha1.Press{Button: left}}}}})
			}
		case computerapi.CapabilityKeyboard:
			assert.NotZero(t, is.GetKeyboard().GetMaxTextBytes())
			if hold {
				const keyA = 30
				m.press(actions, &driverv1alpha1.Perform{Action: &driverv1alpha1.Perform_Keyboard{Keyboard: &keyboardv1alpha1.Action{Action: &keyboardv1alpha1.Action_Press{Press: &keyboardv1alpha1.Press{Key: &keyboardv1alpha1.Key{Code: keyA}}}}}})
			}
		}
	}
}

// held is a script that writes how many keys and how many buttons are down on the screen, asked of the
// X server itself: QueryKeymap, and the mask of QueryPointer.
const held = `python3 - <<'END'
import socket, struct
s = socket.socket(socket.AF_UNIX)
s.connect("/tmp/.X11-unix/X1")
def read(n):
    data = b""
    while len(data) < n:
        part = s.recv(n - len(data))
        assert part, "the X server closed the connection"
        data += part
    return data
s.sendall(struct.pack("<BxHHHHxx", ord("l"), 11, 0, 0, 0))
head = read(8)
assert head[0] == 1, head
setup = read(4 * struct.unpack("<H", head[6:8])[0])
vendor = struct.unpack("<H", setup[16:18])[0]
at = 32 + (vendor + 3) // 4 * 4 + 8 * setup[21]
s.sendall(struct.pack("<BxH", 44, 1))
keys = sum(bin(b).count("1") for b in read(40)[8:])
s.sendall(struct.pack("<BxH", 38, 2) + setup[at:at + 4])
mask = struct.unpack("<H", read(32)[24:26])[0]
print(keys, bin(mask >> 8 & 31).count("1"))
END
`

// picture is a script that takes a whole picture of the screen from the VNC server and writes its size.
const picture = `python3 - <<'END'
import socket, struct
s = socket.create_connection(("127.0.0.1", 5900), 5)
def read(n):
    data = b""
    while len(data) < n:
        part = s.recv(n - len(data))
        assert part, "the VNC server closed the connection"
        data += part
    return data
read(12)
s.sendall(b"RFB 003.008\n")
assert 1 in read(read(1)[0]), "the VNC server asks for a password"
s.sendall(b"\x01")
assert read(4) == bytes(4)
s.sendall(b"\x01")
width, height, bits = struct.unpack(">HHB", read(5))
read(15)
read(struct.unpack(">I", read(4))[0])
s.sendall(struct.pack(">BxHi", 2, 1, 0) + struct.pack(">BBHHHH", 3, 0, 0, 0, width, height))
got = 0
while got < width * height:
    assert read(1) == b"\0"
    for _ in range(struct.unpack(">xH", read(3))[0]):
        _, _, w, h, encoding = struct.unpack(">HHHHi", read(12))
        assert encoding == 0, encoding
        read(w * h * bits // 8)
        got += w * h
print(width, height)
END
`

// killed ends every process of a program by SIGKILL, and fails when it ended none. A process that
// is gone by the time of its kill, as one that ends with another of the program may be, is passed over.
func killed(program string) string {
	return fmt.Sprintf(`ended=0
for p in /proc/[0-9]*; do
  if [ "$(cat $p/comm 2>/dev/null)" = %[1]s ]; then
    if error=$(kill -9 ${p#/proc/} 2>&1); then ended=$((ended + 1)); elif [ -e $p ]; then echo "$error"; fi
  fi
done
[ $ended -gt 0 ] || { echo "no %[1]s was killed" >&2; exit 1; }`, program)
}

// comesBack kills a program while a key and a button are held, waits until each of its services was
// started again and serves, and finds nothing held.
func (m *machine) comesBack(declared []driverv1alpha1.Declaration, program string, services ...string) {
	t := m.t
	t.Helper()
	m.openAll(declared, true)
	before := m.services()
	out, err := m.run(held + killed(program))
	require.NoError(t, err)
	ended := time.Now()
	require.Equal(t, "1 1", strings.TrimSpace(out), "the control: a key and a button are held when %s ends", program)
	m.hangUp()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		now := m.services()
		for _, s := range services {
			assert.Greater(c, now[s].GetRestarts(), before[s].GetRestarts(), s)
			assert.NotEmpty(c, now[s].GetLastEnd().GetExecId(), s)
		}
	}, ready, 200*time.Millisecond)
	for _, d := range declared {
		m.listens(d)
	}
	t.Logf("the drivers serve at most %d ms after %s ended", time.Since(ended).Milliseconds(), program)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		out, err := m.run(picture)
		assert.NoError(c, err)
		assert.Equal(c, "1280 800", strings.TrimSpace(out))
	}, ready, 200*time.Millisecond, "display/v1 shows the screen")
	t.Logf("VNC shows the screen at most %d ms after %s ended", time.Since(ended).Milliseconds(), program)
	m.openAll(declared, false)
	out, err = m.run(held)
	require.NoError(t, err)
	assert.Equal(t, "0 0", strings.TrimSpace(out), "nothing stays held after %s ended", program)
	m.hangUp()
}

// used is the processor time and the memory of the drivers' processes: ticks of 10 ms, KiB of their own
// and their share of what they have in common.
const used = `ticks=0 kib=0 processes=0
for p in /proc/[0-9]*; do
  [ "$(cat $p/comm 2>/dev/null)" = mica-device-dri ] || continue
  read -r _ _ _ _ _ _ _ _ _ _ _ _ _ user system _ <$p/stat
  pss=$(sed -n 's/^Pss: *\([0-9]*\) kB/\1/p' $p/smaps_rollup)
  ticks=$((ticks + user + system)) kib=$((kib + pss)) processes=$((processes + 1))
done
echo $ticks $kib $processes`

func (m *machine) used() (ticks, kib, processes int) {
	m.t.Helper()
	out, err := m.run(used)
	require.NoError(m.t, err)
	_, err = fmt.Sscan(out, &ticks, &kib, &processes)
	require.NoError(m.t, err, "%q", out)
	return ticks, kib, processes
}

func TestTheDisplayPluginServesItsScreenAndItsDrivers(t *testing.T) {
	for _, b := range plugins(t, input(t, "DISPLAY_LAYOUT")) {
		t.Run(b.config.Base.OSID+"-"+b.config.Base.OSVersionID, func(t *testing.T) {
			declared, others, err := driverv1alpha1.ParseDeclarations(b.config.Drivers)
			require.NoError(t, err)
			require.Empty(t, others)
			require.Len(t, declared, 3)
			m := start(t, b.config.Base.Image)
			m.turnOn(b)
			assert.Len(t, m.services(), 7)

			// The driver answers its port once the screen is there.
			for _, d := range declared {
				m.listens(d)
			}
			// display/v1 is served as before: the VNC server says its version, and websockify listens.
			const vnc = `exec 3<>/dev/tcp/127.0.0.1/5900 && head -c 7 <&3 && exec 4<>/dev/tcp/127.0.0.1/6080`
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				out, err := m.run(vnc)
				assert.NoError(c, err)
				assert.Equal(c, "RFB 003", out)
			}, ready, 500*time.Millisecond)

			// With no host the drivers do nothing.
			before, _, _ := m.used()
			time.Sleep(10 * time.Second)
			after, kib, processes := m.used()
			t.Logf("with no host: %d ms of processor time in 10 s, %d KiB in %d processes", 10*(after-before), kib, processes)
			assert.LessOrEqual(t, after-before, 1)
			assert.Equal(t, 5, processes, "one of the monitor, and two of each device that can hold")

			m.openAll(declared, false)
			out, err := m.run(vnc)
			require.NoError(t, err, "display/v1 goes on beside the drivers")
			assert.Equal(t, "RFB 003", out)

			// A process may end between the listing and its read, which cat fails for.
			running, err := m.run("cat /proc/[0-9]*/comm 2>/dev/null || true")
			require.NoError(t, err)
			for _, program := range []string{"Xvfb", "openbox", "x11vnc", "websockify"} {
				assert.Contains(t, strings.Fields(running), program)
			}

			// A host that went leaves each driver ready for the next one.
			m.hangUp()
			m.openAll(declared, false)
			m.hangUp()

			drivers := []string{"mica-display-monitor", "mica-display-pointer", "mica-display-keyboard"}
			// What a process is called in /proc has at most 15 bytes.
			m.comesBack(declared, "mica-device-dri", drivers...)
			// With the screen all that use it end too, and come back on the new one.
			m.comesBack(declared, "Xvfb", append(drivers, "mica-display-screen", "mica-display-wm", "mica-display-vnc")...)
			running, err = m.run("cat /proc/[0-9]*/comm 2>/dev/null || true")
			require.NoError(t, err)
			for _, program := range []string{"Xvfb", "openbox", "x11vnc", "websockify"} {
				assert.Contains(t, strings.Fields(running), program)
			}
			screen := m.services()["mica-display-screen"]
			assert.Equal(t, uint32(1), screen.GetRestarts())
			assert.Equal(t, int32(9), screen.GetLastEnd().GetTermSignal(), "%v", screen.GetLastEnd())
		})
	}
}
