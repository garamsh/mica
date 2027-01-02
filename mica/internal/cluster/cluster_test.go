package cluster

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/release"
)

// cluster is a cluster whose every part runs rel and whose nodes' windows
// hold, on the VMMs plan's target ships.
func cluster(rel string) State {
	within := &Window{Status: "True", Reason: "WithinWindow"}
	vmms := NodeVMMs{Handlers: map[string]release.VMM{"mica-light": {Name: "firecracker", Version: "1.17.0"}}}
	gw := Part{Name: "the gateway", Release: rel}
	return State{
		CRDs:       []Part{{Name: "CRD egresspolicies.sandbox.garam.sh", Release: rel}, {Name: "CRD trustpolicies.sandbox.garam.sh", Release: rel}},
		Controller: Part{Name: "mica-controller", Release: rel},
		Gateway:    &gw,
		Nodes: []Node{
			{Name: "a", Agent: Part{Name: "the node agent on a", Release: rel}, Window: within, VMMs: vmms},
			{Name: "b", Agent: Part{Name: "the node agent on b", Release: rel}, Window: within, Talos: true, VMMs: vmms},
		},
	}
}

func plan(t *testing.T, s State, target string) Plan {
	t.Helper()
	p, err := NewPlan(s, Shipped{Release: target, VMMs: map[string][]string{"firecracker": {"1.17.0"}}})
	require.NoError(t, err)
	return p
}

func TestNewPlan_OrdersCRDsControllerGatewayThenEachNode(t *testing.T) {
	p := plan(t, cluster("v0.1.0"), "v0.2.0")
	assert.Empty(t, p.Refusals, "a cluster all of one release upgrades a minor")
	var titles []string
	for _, s := range p.Steps {
		titles = append(titles, s.Title)
		assert.Contains(t, s.Present, "v0.1.0", "each step names the release it runs now")
	}
	assert.Equal(t, []string{"CRDs", "controller and webhook", "gateway", "node a", "node b (rebooting)"}, titles)
	assert.Empty(t, p.Steps[3].Note)
	assert.Contains(t, p.Steps[4].Note, "mica cluster suspend-node b", "a Talos node is suspended before its reboot")

	s := cluster("v0.1.0")
	s.Gateway = nil
	p = plan(t, s, "v0.2.0")
	assert.Len(t, p.Steps, 4, "a chart without the gateway has no gateway step")
	assert.Empty(t, p.Refusals)
}

// Each later step running a newer release than an earlier one is refused;
// the control is the cluster of one release above, refused nothing.
func TestNewPlan_RefusesAPartNewerThanOneUpgradedBeforeIt(t *testing.T) {
	for _, c := range []struct {
		name string
		edit func(*State)
		want string
	}{
		{"the controller before the CRDs", func(s *State) { s.Controller.Release = "v0.2.0" }, "mica-controller of v0.2.0 is newer than CRD egresspolicies.sandbox.garam.sh of v0.1.0"},
		{"the gateway before the controller", func(s *State) { s.Gateway.Release = "v0.1.1" }, "the gateway of v0.1.1 is newer than mica-controller of v0.1.0"},
		{"a node before the gateway", func(s *State) {
			s.Nodes[1].Agent.Release = "v0.1.0-dev.3"
			s.Gateway.Release = "v0.1.0-dev.2"
			s.Controller.Release = "v0.1.0-dev.2"
			s.CRDs[0].Release = "v0.1.0-dev.2"
			s.CRDs[1].Release = "v0.1.0-dev.2"
			s.Nodes[0].Agent.Release = "v0.1.0-dev.2"
		}, "the node agent on b of v0.1.0-dev.3 is newer than the gateway of v0.1.0-dev.2"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := cluster("v0.1.0")
			c.edit(&s)
			assert.Contains(t, plan(t, s, "v0.2.0").Refusals, c.want+", which is upgraded before it")
		})
	}
}

func TestNewPlan_RefusesANodeAgentMoreThanOneMinorBehindTheTarget(t *testing.T) {
	s := cluster("v0.2.0")
	s.Nodes[0].Agent.Release = "v0.1.4"
	assert.Empty(t, plan(t, s, "v0.2.1").Refusals, "the control: one minor behind the target is within the window")

	p := plan(t, s, "v0.3.0")
	require.Len(t, p.Refusals, 1)
	assert.Contains(t, p.Refusals[0], "the node agent on a is more than one minor release behind the target v0.3.0")
}

func TestNewPlan_RefusesANodeOutsideItsWindow(t *testing.T) {
	s := cluster("v0.1.0")
	s.Nodes[0].Window = &Window{Status: "Unknown", Reason: "NotChecked"}
	assert.Empty(t, plan(t, s, "v0.2.0").Refusals, "the control: a window not checked is not one outside")

	s.Nodes[0].Window = &Window{Status: "False", Reason: "ShimOutsideWindow", Message: "node agent v0.1.0, shim v0.3.0, controller v0.1.0"}
	assert.Equal(t, []string{"node a is outside its release window (ShimOutsideWindow): node agent v0.1.0, shim v0.3.0, controller v0.1.0"}, plan(t, s, "v0.2.0").Refusals)
}

func TestNewPlan_RefusesAReleaseItCannotRead(t *testing.T) {
	for _, c := range []struct {
		name string
		edit func(*State)
		want string
	}{
		{"a CRD without its label", func(s *State) { s.CRDs[1] = Part{Name: "CRD trustpolicies.sandbox.garam.sh", Problem: "no label"} }, "the release of CRD trustpolicies.sandbox.garam.sh cannot be read: no label"},
		{"no CRD", func(s *State) { s.CRDs = nil }, "the release of MICA's CRDs cannot be read: the cluster has no CRD of sandbox.garam.sh"},
		{"the controller without its annotation", func(s *State) { s.Controller = Part{Name: "mica-controller", Problem: "no annotation"} }, "the release of mica-controller cannot be read: no annotation"},
		{"a node agent of no release", func(s *State) { s.Nodes[0].Agent.Release = "dev" }, `the release of the node agent on a cannot be read: release "dev" is not v<major>.<minor>.<patch>`},
		{"a node without its window", func(s *State) { s.Nodes[1].Window = nil }, "the release of node b's shim cannot be read: the Node carries no mica.garam.sh/ReleaseWindow condition"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := cluster("v0.1.0")
			c.edit(&s)
			assert.Equal(t, []string{c.want}, plan(t, s, "v0.2.0").Refusals)
		})
	}
}

func TestNewPlan_RefusesATargetOlderThanTheCRDs(t *testing.T) {
	assert.Empty(t, plan(t, cluster("v0.2.0"), "v0.2.0").Refusals, "the control: the CRDs' own release is not older")

	p := plan(t, cluster("v0.2.0"), "v0.1.9")
	assert.Contains(t, p.Refusals, "the target v0.1.9 is older than CRD egresspolicies.sandbox.garam.sh of v0.2.0; a rollback within the window is the previous chart, which this does not check")

	_, err := NewPlan(cluster("v0.2.0"), Shipped{Release: "latest"})
	assert.ErrorContains(t, err, "--to")
}
