//go:build plugins_real

package plugins

import (
	"context"
	"net"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/driver/v1alpha1/drivertest"
	elementsv1alpha1 "github.com/garamsh/mica/lib/computerapi/elements/v1alpha1"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// ofElements are the processes of the elements plugin: each is started with a path of the plugin's, or is
// the registry, which its bus starts by its name.
const ofElements = `*/lib/mica-elements/* | "at-spi2-registryd "*`

// everywhere lets a VM install the base's packages.
var everywhere = []*v1alpha2.NetworkRule{
	{Prefix: "0.0.0.0/0", Protocol: v1alpha2.Protocol_PROTOCOL_ANY},
	{Prefix: "::/0", Protocol: v1alpha2.Protocol_PROTOCOL_ANY},
}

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

			m := start(t, b.config.Base.Image, everywhere...)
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
			processes, _ := m.running(ofElements)
			assert.Zero(t, processes, "nothing runs while the device is off")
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
			show()
			asks := func(what string) func() {
				return func() {
					_, err := m.run("echo " + what + " >/tmp/asks")
					require.NoError(t, err)
				}
			}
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
			require.NoError(t, d.actions.Send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Watch{Watch: &driverv1alpha1.Watch{
				Watch: &driverv1alpha1.Watch_Elements{Elements: &elementsv1alpha1.Watch{}},
			}}}))
			event := d.shows(t, "textbox", "")
			d.does(t, 1, event.GetSequence(), &elementsv1alpha1.Action{Node: node(event, "textbox").GetId(), Action: &elementsv1alpha1.Action_SetValue{SetValue: &elementsv1alpha1.SetValue{Value: "of the host"}}})
			event = d.shows(t, "textbox", "of the host")
			d.does(t, 2, event.GetSequence(), &elementsv1alpha1.Action{Node: node(event, "button").GetId(), Action: &elementsv1alpha1.Action_Invoke{Invoke: &elementsv1alpha1.Invoke{}}})
			shows.wrote(t, "pressed")
			processes, kib := m.running(ofElements)
			assert.GreaterOrEqual(t, processes, 4, "the driver, and its bus with the script that starts it, D-Bus's daemon and the registry")
			t.Logf("with the device on: %d KiB in %d processes; a reading of %d nodes took %v", kib, processes, len(event.GetTree().GetNodes()), time.Duration(event.GetTree().GetReadNs()))
			m.hangUp()

			m.wanted[1].Services = nil
			m.services()
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				processes, _ := m.running(ofElements)
				assert.Zero(c, processes)
			}, ready, 200*time.Millisecond, "nothing is left once the device is off")
		})
	}
}
