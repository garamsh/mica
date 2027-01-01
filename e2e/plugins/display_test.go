//go:build plugins_real

package plugins

import (
	"fmt"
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
)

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
		opened := m.open(d)
		actions, is := opened.actions, opened.ready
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

// seen is what the test of a plugin with a screen sees of it beside its drivers.
type seen struct {
	// held answers how many keys and how many buttons are down, as the screen says.
	held func() (string, error)
	// back waits until the screen is there again for its programs.
	back func()
}

// comesBack kills a program while a key and a button are held, waits until each of its services was
// started again and serves, and finds nothing held.
func (m *machine) comesBack(declared []driverv1alpha1.Declaration, screen seen, program string, services ...string) {
	t := m.t
	t.Helper()
	m.openAll(declared, true)
	holds := func(want, why string) {
		t.Helper()
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			got, err := screen.held()
			assert.NoError(c, err)
			assert.Equal(c, want, strings.TrimSpace(got))
		}, 10*time.Second, 50*time.Millisecond, why)
	}
	holds("1 1", "the control: a key and a button are held when "+program+" ends")
	before := m.services()
	_, err := m.run(killed(program))
	require.NoError(t, err)
	ended := time.Now()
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
	screen.back()
	t.Logf("the screen is there at most %d ms after %s ended", time.Since(ended).Milliseconds(), program)
	m.openAll(declared, false)
	holds("0 0", "nothing stays held after "+program+" ended")
	m.hangUp()
}

// atRest finds that the plugin's processes, whose command lines the patterns name, take no more processor time
// than most in 10 s while no host is there, and says what they take. The screen and its drivers are the first
// of the patterns.
func (m *machine) atRest(most time.Duration, screen string, rest ...string) load {
	t := m.t
	t.Helper()
	before := m.running(screen)
	// A driver listens while the first start of a program from a cold disk still has work to do.
	require.Eventually(t, func() bool {
		last := before
		before = m.running(screen)
		return before.busy == last.busy
	}, ready, time.Second)
	time.Sleep(10 * time.Second)
	after := m.running(screen)
	t.Logf("with no host: %v of processor time in 10 s and %d KiB in %d processes of the screen and its drivers", after.busy-before.busy, after.kib, after.processes)
	assert.LessOrEqual(t, after.busy-before.busy, most)
	for _, r := range rest {
		l := m.running(r)
		t.Logf("beside them: %d KiB in %d processes of %s", l.kib, l.processes, r)
	}
	return after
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

			rest := m.atRest(10*time.Millisecond, `"Xvfb "* | "openbox"* | */mica-device-driver*`, `"x11vnc "* | *websockify*`)
			assert.Equal(t, 7, rest.processes, "Xvfb, Openbox, one of the monitor, and two of each device that can hold")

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

			screen := seen{
				held: func() (string, error) { return m.run(held) },
				back: func() {
					require.EventuallyWithT(t, func(c *assert.CollectT) {
						out, err := m.run(picture)
						assert.NoError(c, err)
						assert.Equal(c, "1280 800", strings.TrimSpace(out))
					}, ready, 200*time.Millisecond, "display/v1 shows the screen")
				},
			}
			drivers := []string{"mica-display-monitor", "mica-display-pointer", "mica-display-keyboard"}
			// What a process is called in /proc has at most 15 bytes.
			m.comesBack(declared, screen, "mica-device-dri", drivers...)
			// With the screen all that use it end too, and come back on the new one.
			m.comesBack(declared, screen, "Xvfb", append(drivers, "mica-display-screen", "mica-display-wm", "mica-display-vnc")...)
			running, err = m.run("cat /proc/[0-9]*/comm 2>/dev/null || true")
			require.NoError(t, err)
			for _, program := range []string{"Xvfb", "openbox", "x11vnc", "websockify"} {
				assert.Contains(t, strings.Fields(running), program)
			}
			xvfb := m.services()["mica-display-screen"]
			assert.Equal(t, uint32(1), xvfb.GetRestarts())
			assert.Equal(t, int32(9), xvfb.GetLastEnd().GetTermSignal(), "%v", xvfb.GetLastEnd())
		})
	}
}
