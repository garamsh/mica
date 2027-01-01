//go:build plugins_real

package plugins

import (
	"context"
	"fmt"
	"net"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/driver/v1alpha1/drivertest"
	elementsv1alpha1 "github.com/garamsh/mica/lib/computerapi/elements/v1alpha1"
)

// ofElements are the processes of the elements plugin: each is started with a path of the plugin's, or is
// the registry, which its bus starts by its name.
const ofElements = `*/lib/mica-elements/* | "at-spi2-registryd "*`

// ofWindow is the process of the program of e2e/testdata/elements.
const ofWindow = `"python3 /tmp/window.py "*`

// does performs an action on a node of a tree and waits until it is done.
func (d device) does(t *testing.T, id, tree uint64, action *elementsv1alpha1.Action) {
	t.Helper()
	require.NoError(t, d.actions.Send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Perform{Perform: &driverv1alpha1.Perform{
		Id: id, Epoch: 1, ValidFor: durationpb.New(10 * time.Second),
		Action: &driverv1alpha1.Perform_Elements{Elements: &driverv1alpha1.ElementsAction{Tree: tree, Action: action}},
	}}}))
	d.ended(t, id, driverv1alpha1.Outcome_OUTCOME_DONE)
}

// node answers the first node of a role in the tree of an event, or nil.
func node(event *driverv1alpha1.DriverEvent, role string) *elementsv1alpha1.Node {
	nodes := event.GetTree().GetNodes()
	if i := slices.IndexFunc(nodes, func(n *elementsv1alpha1.Node) bool { return n.GetRole() == role }); i >= 0 {
		return nodes[i]
	}
	return nil
}

// shows waits for a tree whose first node of the role has the value.
func (d device) shows(t *testing.T, role, value string) (event *driverv1alpha1.DriverEvent) {
	t.Helper()
	d.until(t, func(said *driverv1alpha1.DriverMessage) bool {
		event = said.GetEvent()
		n := node(event, role)
		return n != nil && n.GetValue() == value
	})
	return event
}

func (d device) watches(t *testing.T, on bool) {
	t.Helper()
	w := &driverv1alpha1.Watch{Watch: &driverv1alpha1.Watch_Elements{Elements: &elementsv1alpha1.Watch{}}}
	if !on {
		w.Watch = &driverv1alpha1.Watch_Off{Off: &driverv1alpha1.Off{}}
	}
	require.NoError(t, d.actions.Send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Watch{Watch: w}}))
}

// whatTheElementsCost says how long the host waits for a tree, and what the driver and its bus take of the
// VM. The event is of a tree with a text field.
func (m *machine) whatTheElementsCost(d device, event *driverv1alpha1.DriverEvent) {
	t := m.t
	t.Helper()
	var changes, reads []time.Duration
	field := node(event, "textbox").GetId()
	for n := range 100 {
		value := fmt.Sprintf("value %d", n)
		begun := time.Now()
		d.does(t, uint64(100+n), event.GetSequence(), setting(field, value))
		shown := d.shows(t, "textbox", value)
		changes = append(changes, time.Since(begun))
		reads = append(reads, time.Duration(shown.GetTree().GetReadNs()))
	}
	t.Logf("from the host's new value until its tree of %d nodes, %d bytes: %s", len(event.GetTree().GetNodes()), proto.Size(event.GetTree()), spread(changes))
	t.Logf("of which the driver read the elements for: %s", spread(reads))

	var firsts []time.Duration
	for range 20 {
		d.watches(t, false)
		// What was under way may still come.
		time.Sleep(200 * time.Millisecond)
		d.watches(t, true)
		begun := time.Now()
		d.until(t, func(said *driverv1alpha1.DriverMessage) bool { return said.GetEvent().GetTree() != nil })
		firsts = append(firsts, time.Since(begun))
	}
	t.Logf("from the watch until its first tree: %s", spread(firsts))

	time.Sleep(time.Second)
	before := m.running(ofElements)
	time.Sleep(5 * time.Second)
	after := m.running(ofElements)
	assert.GreaterOrEqual(t, after.processes, 4, "the driver, and its bus with the script that starts it, D-Bus's daemon and the registry")
	bus := m.running(`"dbus-daemon "*mica-elements* | "at-spi2-registryd "*`)
	assert.Equal(t, 2, bus.processes)
	assert.Zero(t, bus.root, "the bus and its registry are a user's that is not root")
	t.Logf("with the device on and watched: %d KiB in %d processes, and %v of processor time in 5 s in which the cursor of a field blinked", after.kib, after.processes, after.busy-before.busy)
}

// whatAChangeCosts says what processor time the elements, and the program that shows them, take while the
// program changes its text `times` times, at most once a second, with a host that watches and with none.
func (m *machine) whatAChangeCosts(declared driverv1alpha1.Declaration, asks func(string) func(), nodes, times int) {
	t := m.t
	t.Helper()
	for _, watched := range []bool{false, true} {
		m.hangUp()
		d := m.open(declared)
		if watched {
			d.watches(t, true)
			d.until(t, tree)
		}
		driver, window := m.running(ofElements).busy, m.running(ofWindow).busy
		begun := time.Now()
		for n := range times {
			asks("change")()
			if watched {
				d.until(t, tree)
			}
			time.Sleep(time.Until(begun.Add(time.Duration(n+1) * time.Second)))
		}
		t.Logf("with %d nodes, watched %t, %d changes in %v: %v of processor time of the driver and its bus, %v of the program", nodes, watched, times,
			time.Since(begun).Round(time.Second), m.running(ofElements).busy-driver, m.running(ofWindow).busy-window)
	}
}

// whatAFullTreeCosts says what a window with more elements than one tree holds costs.
func (m *machine) whatAFullTreeCosts(declared driverv1alpha1.Declaration, asks func(string) func()) {
	t := m.t
	t.Helper()
	asks("fill")()
	time.Sleep(5 * time.Second)
	var firsts, reads []time.Duration
	var last *elementsv1alpha1.Tree
	// Each reading has a connection of its own, which ends a minute after its start.
	for range 10 {
		m.hangUp()
		d := m.open(declared)
		begun := time.Now()
		d.watches(t, true)
		d.until(t, func(said *driverv1alpha1.DriverMessage) bool {
			last = said.GetEvent().GetTree()
			return last != nil
		})
		firsts = append(firsts, time.Since(begun))
		reads = append(reads, time.Duration(last.GetReadNs()))
	}
	t.Logf("from the watch until its first tree of %d nodes, %d bytes, cut %t: %s", len(last.GetNodes()), proto.Size(last), last.GetCut(), spread(firsts))
	t.Logf("of which the driver read the elements for: %s", spread(reads))
	// The driver leaves the programs four times as long as a reading took before it reads again, so ten
	// changes of this tree would outlast the connection.
	m.whatAChangeCosts(declared, asks, len(last.GetNodes()), 3)
}

func tree(said *driverv1alpha1.DriverMessage) bool { return said.GetEvent().GetTree() != nil }

func setting(node uint32, value string) *elementsv1alpha1.Action {
	return &elementsv1alpha1.Action{Node: node, Action: &elementsv1alpha1.Action_SetValue{SetValue: &elementsv1alpha1.SetValue{Value: value}}}
}

func TestTheElementsPluginReadsAndPressesWhatTheScreenShows(t *testing.T) {
	screens := plugins(t, input(t, "DISPLAY_LAYOUT"))
	window, err := os.ReadFile("../testdata/elements/window.py")
	require.NoError(t, err)
	for _, b := range plugins(t, input(t, "ELEMENTS_LAYOUT")) {
		t.Run(b.config.Base.OSID+"-"+b.config.Base.OSVersionID, func(t *testing.T) {
			declared, others, err := driverv1alpha1.ParseDeclarations(b.config.Drivers)
			require.NoError(t, err)
			require.Empty(t, others)
			require.Len(t, declared, 1)
			i := slices.IndexFunc(screens, func(s built) bool { return s.config.Base == b.config.Base })
			require.GreaterOrEqual(t, i, 0, "no display plugin was built for this base")
			gtk := map[string]string{"debian": "3", "ubuntu": "4"}[b.config.Base.OSID]
			require.NotEmpty(t, gtk)

			m := start(t, b.config.Base.Image)
			m.reachInternet()
			_, err = m.run(`exec 2>&1; export DEBIAN_FRONTEND=noninteractive
apt-get update && apt-get install -y --no-install-recommends python3-gi gir1.2-gtk-` + gtk + `.0`)
			require.NoError(t, err)
			m.write("/tmp/window.py", window)
			m.turnOn(screens[i])
			m.turnOn(b)

			// With the device off, the node agent gives the guest the plugin without its driver's service.
			services := m.wanted[1].GetServices()
			require.Len(t, services, 1)
			m.wanted[1].Services = nil
			m.services()
			assert.Zero(t, m.running(ofElements).processes, "nothing runs while the device is off")
			m.wanted[1].Services = services
			m.services()
			m.listens(declared[0])

			// A program of a user, who is not the one the bus runs as.
			_, err = m.run("mkfifo -m 0666 /tmp/asks")
			require.NoError(t, err)
			show := func() *program {
				shows, err := m.begin(`exec su -s /bin/bash nobody -c '. /etc/profile && export HOME=/tmp && exec python3 /tmp/window.py ` + gtk + ` 100 100 <>/tmp/asks 2>&1'`)
				require.NoError(t, err)
				shows.wrote(t, "shown")
				return shows
			}
			asks := func(what string) func() {
				return func() {
					_, err := m.run("echo " + what + " >/tmp/asks")
					require.NoError(t, err)
				}
			}
			if b.config.Base.OSID != "debian" {
				return
			}
			for n := range 100 {
				m.hangUp()
				_, _ = m.run("rm -f /tmp/when; " + killed("python3"))
				show()
				for _, scenario := range drivertest.Scenarios() {
					if !slices.Contains([]string{"SetValue", "ManyActions", "Tree"}, scenario.Name) {
						continue
					}
					t.Run(fmt.Sprint(scenario.Name, "-", n), func(t *testing.T) {
						scenario.Check(t, drivertest.Config{
							Kind: declared[0].Kind, Change: asks("change"), Fill: asks("fill"),
							Dial: func(context.Context) (net.Conn, error) {
								_, raw, err := m.connect(declared[0].Port)
								return raw, err
							},
						})
					})
				}
				said, _ := m.run("cat /tmp/when")
				fmt.Printf("MEASURE %s %d program:\n%s\n", b.config.Base.OSID, n, said)
			}
			return
			t.Run("elements-v1alpha1", func(t *testing.T) {
				drivertest.Run(t, drivertest.Config{
					Kind: declared[0].Kind, Change: asks("change"), Fill: asks("fill"),
					Dial: func(context.Context) (net.Conn, error) {
						_, raw, err := m.connect(declared[0].Port)
						return raw, err
					},
				})
			})
			m.hangUp()
			_, err = m.run(killed("python3"))
			require.NoError(t, err)

			shows := show()
			d := m.open(declared[0])
			d.watches(t, true)
			event := d.shows(t, "textbox", "")
			d.does(t, 1, event.GetSequence(), setting(node(event, "textbox").GetId(), "of the host"))
			event = d.shows(t, "textbox", "of the host")
			d.does(t, 2, event.GetSequence(), &elementsv1alpha1.Action{Node: node(event, "button").GetId(), Action: &elementsv1alpha1.Action_Invoke{Invoke: &elementsv1alpha1.Invoke{}}})
			shows.wrote(t, "pressed")
			m.whatTheElementsCost(d, event)
			m.whatAChangeCosts(declared[0], asks, len(event.GetTree().GetNodes()), 10)
			m.whatAFullTreeCosts(declared[0], asks)
			m.hangUp()

			m.wanted[1].Services = nil
			m.services()
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				assert.Zero(c, m.running(ofElements).processes)
			}, ready, 200*time.Millisecond, "nothing is left once the device is off")
		})
	}
}
