//go:build plugins_real

package plugins

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
)

// ofWayland are the processes of the wayland plugin's screen and drivers.
const ofWayland = `"sway "* | "Xwayland "* | */mica-device-driver*`

// install writes a program of the test's into the VM.
func (m *machine) install(path, program string) {
	m.t.Helper()
	data, err := os.ReadFile(input(m.t, program))
	require.NoError(m.t, err)
	m.write(path, data)
	_, err = m.run("chmod 0755 " + path)
	require.NoError(m.t, err)
}

// shows starts a program that finds its screen by the plugin's environment, as a user of the VM's own, and
// waits until its window is shown.
func (m *machine) shows(program string) {
	m.t.Helper()
	p, err := m.begin(`. /etc/profile && exec setpriv --reuid 65534 --regid 65534 --clear-groups ` + program)
	require.NoError(m.t, err)
	p.wrote(m.t, "shown\n")
}

func TestTheWaylandPluginServesItsScreenAndItsDrivers(t *testing.T) {
	for _, b := range plugins(t, input(t, "WAYLAND_LAYOUT")) {
		t.Run(b.config.Base.OSID+"-"+b.config.Base.OSVersionID, func(t *testing.T) {
			declared, others, err := driverv1alpha1.ParseDeclarations(b.config.Drivers)
			require.NoError(t, err)
			require.Empty(t, others)
			require.Len(t, declared, 3)
			m := start(t, b.config.Base.Image)
			m.turnOn(b)
			assert.Len(t, m.services(), 4)
			for _, d := range declared {
				m.listens(d)
			}

			rest := m.atRest(ofWayland)
			assert.Equal(t, 6, rest.processes, "sway, one of the monitor, and two of each device that can hold")
			assert.Zero(t, rest.root, "none of them runs as root")

			m.openAll(declared, false)
			// A host that went leaves each driver ready for the next one.
			m.hangUp()

			m.install("/usr/local/bin/window", "WAYLAND_WINDOW")
			m.install("/usr/local/bin/x-window", "DISPLAY_WINDOW")
			const file = "/tmp/window/held"
			_, err = m.run("mkdir -m 1777 /tmp/window")
			require.NoError(t, err)
			screen := seen{
				held: func() (string, error) { return m.run("cat " + file) },
				back: func() {},
			}
			m.shows("/usr/local/bin/window " + file)

			drivers := []string{"mica-wayland-monitor", "mica-wayland-pointer", "mica-wayland-keyboard"}
			// What a process is called in /proc has at most 15 bytes.
			m.comesBack(declared, screen, "mica-device-dri", drivers...)
			// With the screen all that use it end too, the window among them.
			screen.back = func() { m.shows("/usr/local/bin/window " + file) }
			m.comesBack(declared, screen, "sway", append(drivers, "mica-wayland-screen")...)
			sway := m.services()["mica-wayland-screen"]
			assert.Equal(t, uint32(1), sway.GetRestarts())
			assert.Equal(t, int32(9), sway.GetLastEnd().GetTermSignal(), "%v", sway.GetLastEnd())

			// A program of X finds a server of its own there.
			out, err := m.run(diagnose)
			t.Logf("%s\n%v", out, err)
			m.shows("/usr/local/bin/x-window")
			x := m.running(`"Xwayland "*`)
			assert.Equal(t, 1, x.processes)
			assert.Zero(t, x.root)
			with := m.running(ofWayland)
			t.Logf("with a program of X on the screen: %d KiB in %d processes, %d of them of Xwayland", with.kib, with.processes, x.kib)
			out, err = m.run(". /etc/profile && echo $XDG_SESSION_TYPE")
			require.NoError(t, err)
			assert.Equal(t, "wayland", strings.TrimSpace(out))
		})
	}
}

const diagnose = `
exec 2>&1
as() { setpriv --reuid 65534 --regid 65534 --clear-groups "$@"; }
export DISPLAY=:0
w=/usr/local/lib/mica-wayland/xwayland
try() {
  echo "== $1"; as timeout 5 /usr/local/bin/x-window; echo "client $?"; sleep 1
  grep -v "Could not resolve keysym" /tmp/xw.log | tail -60; : >/tmp/xw.log; chmod 666 /tmp/xw.log
}
echo "$(date +%s.%N) up $(cat /proc/uptime)"; ip a 2>/dev/null; cat /proc/net/dev; hostname; cat /etc/hosts
cat >$w <<'X'
#!/bin/sh
echo "START $*" >>/tmp/xw.log
Xwayland "$@" -ac -verbose 10 >>/tmp/xw.log 2>&1
echo "ENDED $?" >>/tmp/xw.log
X
: >/tmp/xw.log; chmod 666 /tmp/xw.log
try "log 1"; try "log 2"; try "log 3"
cat >$w <<'X'
#!/bin/sh
echo "START $*" >>/tmp/xw.log
strace -f -tt -s 80 -o /tmp/xw.strace Xwayland "$@" -ac -verbose 10 >>/tmp/xw.log 2>&1
echo "ENDED $?" >>/tmp/xw.log
X
try "strace 1"; wc -l /tmp/xw.strace; tail -250 /tmp/xw.strace | cut -c1-170
echo "== sway"
(strace -f -tt -s 80 -o /tmp/sway.strace -p $(pidof sway) & sleep 1; as timeout 5 /usr/local/bin/x-window; sleep 1; pkill strace) 2>&1 | tail -3
grep -v "clock_gettime\|xkb" /tmp/sway.strace | tail -80 | cut -c1-170
true
`
