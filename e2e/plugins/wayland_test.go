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
own() { /usr/local/lib/mica-wayland/as-user env XDG_RUNTIME_DIR=/run/mica-wayland/screen.d WAYLAND_DISPLAY=wayland-1 "$@"; }
quiet() { grep -v "Could not resolve keysym"; }
w=/usr/local/lib/mica-wayland/xwayland l=/run/mica-wayland/xw; mkdir -p $l; chown 61101 $l
sysctl -a 2>/dev/null | grep protected
echo "== by hand"
own timeout 4 Xwayland :5 -rootless -ac -verbose 10 2>&1 | quiet | tail -50 &
sleep 2; DISPLAY=:5 as timeout 1 /usr/local/bin/x-window; echo "client $?"; wait
echo "== by hand, traced"
own timeout 5 strace -f -s 80 -o $l/hand Xwayland :6 -rootless -ac -verbose 10 >/dev/null 2>&1; wc -l $l/hand; tail -90 $l/hand | cut -c1-170
cat >$w <<X
#!/bin/sh
echo "START \$*" >>$l/log
Xwayland "\$@" -ac -verbose 10 >>$l/log 2>&1
echo "ENDED \$?" >>$l/log
X
pkill -9 -x sway; sleep 3
echo "== from sway"
strace -f -tt -s 80 -o $l/sway -p $(pidof sway) >/dev/null 2>&1 &
sleep 0.5; DISPLAY=:0 as timeout 5 /usr/local/bin/x-window; echo "client $?"; sleep 1; pkill -x strace
quiet <$l/log | tail -60
grep -v "timerfd\|xkb/\|epoll_wait.*EPOLLIN" $l/sway | grep -n "clone\|fork\|exec\|exit\|killed\|SIG\|accept\|connect\|close(\|write(2\|= -1" | grep -v ENOENT | tail -150 | cut -c1-180
true
`
