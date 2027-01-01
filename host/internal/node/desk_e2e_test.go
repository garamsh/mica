//go:build e2e_real && plugins_real

package node

import (
	"context"
	"net/netip"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/garamsh/sluice/egressapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/computer/v1alpha1/computertest"
	elementsv1alpha1 "github.com/garamsh/mica/lib/computerapi/elements/v1alpha1"
	pointerv1alpha1 "github.com/garamsh/mica/lib/computerapi/pointer/v1alpha1"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// showsAWindow has the guest show the window of e2e/testdata/elements, of the GTK its base has.
func (r *realDesk) showsAWindow(t *testing.T) {
	t.Helper()
	gtk := map[string]string{"debian": "3", "ubuntu": "4"}[r.base.OSID]
	require.NotEmpty(t, gtk, "a base of %q", r.base.OSID)
	program, err := os.ReadFile(input(t, "ELEMENTS_WINDOW"))
	require.NoError(t, err)
	r.write(t, "/tmp/window.py", program)
	r.reachInternet(t)
	shows := startInGuest(t, r.guest, `export DEBIAN_FRONTEND=noninteractive
{ apt-get update && apt-get install -y --no-install-recommends python3-gi gir1.2-gtk-`+gtk+`.0; } >/tmp/installed 2>&1 || { tail -n 20 /tmp/installed >&2; exit 1; }
mkfifo /tmp/asks && . /etc/profile && exec python3 /tmp/window.py `+gtk+` 100 100 <>/tmp/asks`)
	require.Equal(t, "shown\n", shows.stdout(1))
}

// reachInternet gives the VM to the egress gateway that plugins/release.sh node-start runs beside the
// micad, for the base's packages, which come from its archive, and takes it back at the test's end.
func (r *realDesk) reachInternet(t *testing.T) {
	t.Helper()
	info, err := r.client.GetRuntimeInfo(t.Context(), &v1alpha2.GetRuntimeInfoRequest{})
	require.NoError(t, err)
	got, err := r.client.InspectMachine(t.Context(), &v1alpha2.InspectMachineRequest{MachineId: r.vm})
	require.NoError(t, err)
	// The address is release.sh's, and the chart's default.
	table := egressapi.Table{Listen: netip.MustParseAddr("10.77.255.1"), Forbidden: []netip.Prefix{}, Workspaces: []egressapi.Workspace{}}
	for _, p := range info.GetMachinePrefixes() {
		table.WorkspacePrefixes = append(table.WorkspacePrefixes, netip.MustParsePrefix(p))
	}
	empty := table
	for _, a := range got.GetMachine().GetAddresses() {
		if source := netip.MustParseAddr(a); source.Is4() {
			table.Workspaces = []egressapi.Workspace{{ID: r.vm, Source: source, Hosts: []string{}, Internet: true}}
		}
	}
	gateway := egressapi.NewClient(input(t, "EGRESS_CONTROL"))
	require.NoError(t, gateway.SetTable(t.Context(), table))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		assert.NoError(t, gateway.SetTable(ctx, empty))
	})
}

// checkbox answers the middle of the window's checkbox, which looks different after each click.
func (r *realDesk) checkbox(t *testing.T) *pointerv1alpha1.Position {
	t.Helper()
	c := openSession(t, r.guest, suiteAgent)
	m := c.media()
	c.must(&computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Acquire{Acquire: &computerv1alpha1.Acquire{
		Capability: computerapi.CapabilityElements, Role: roleAgent, Mode: computerv1alpha1.Mode_MODE_WATCH, Ttl: durationpb.New(time.Minute),
		Watch: &computerv1alpha1.Acquire_Elements{Elements: &elementsv1alpha1.Watch{}},
	}}})
	over := time.AfterFunc(sessionWait, func() { _ = m.conn.Close() })
	defer over.Stop()
	for {
		tree := m.receive().GetEvent().GetTree()
		i := slices.IndexFunc(tree.GetNodes(), func(n *elementsv1alpha1.Node) bool { return n.GetRole() == "checkbox" })
		if i >= 0 {
			at := tree.GetNodes()[i].GetBounds()
			// The box itself is at the left of what is shown of it, before its text.
			return &pointerv1alpha1.Position{X: at.GetX() + min(at.GetWidth(), at.GetHeight())/2, Y: at.GetY() + at.GetHeight()/2}
		}
	}
}

// The three plugins together give a session every device there is, and their drivers pass, in a VM, what the
// contract's suite asks of the speaker, the microphone and the elements. The scenarios take their turns on
// one computer, since each installs the window's packages.
func TestDesk_PassesTheComputerContractWithEveryDevice(t *testing.T) {
	desks := newRealDesks(t, "display", "sound", "elements")
	theOthers := slices.Concat(pluginDevices["sound"], pluginDevices["elements"])
	for name, onSocket := range map[string]bool{"unix": true, "websocket": false} {
		t.Run(name, func(t *testing.T) {
			r := desks.desk(t)
			r.showsAWindow(t)
			box := r.checkbox(t)
			ran := 0
			for _, scenario := range computertest.Scenarios(computertest.PartSession) {
				if !slices.ContainsFunc(scenario.Needs, func(need string) bool { return slices.Contains(theOthers, need) }) {
					continue
				}
				cfg := r.policy.config(r.listen(t, onSocket))
				r.give(&cfg)
				cfg.ClickAt = box
				r.up(t)
				require.True(t, scenario.Applies(cfg, append([]string{computerapi.CapabilitySession, computerapi.CapabilityProcess}, desks.devices()...)), scenario.Name)
				t.Run(scenario.Name, func(t *testing.T) { scenario.Check(t, cfg) })
				ran++
			}
			require.Greater(t, ran, 8)
		})
	}
}
