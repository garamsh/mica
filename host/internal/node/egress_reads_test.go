package node

import (
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/garamsh/sluice/egressapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1alpha2 "github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// newReadsEgress is a node agent whose Pod team-a/ws-1, under the EgressPolicy web, is owned by
// a Sandbox with the principal p.
func newReadsEgress(t *testing.T) (*Egress, *fakeGateway, *fakeSandboxReader, *fakeRuntime) {
	t.Helper()
	e, gw, _, rt := newEgress(t, "web")
	pods := e.pods.(*fakePods)
	pod := pods.pods["team-a/ws-1"]
	pod.Owners = []metav1.OwnerReference{{APIVersion: "agents.x-k8s.io/v1beta1", Kind: "Sandbox", Name: "ws-1", UID: "sandbox-1"}}
	pods.pods["team-a/ws-1"] = pod
	sandboxes := &fakeSandboxReader{items: map[string]SandboxObject{
		"team-a/ws-1": {UID: "sandbox-1", Annotations: map[string]string{workspaceapi.AnnotationPrincipal: "p"}},
	}}
	e.sandboxes = sandboxes
	return e, gw, sandboxes, rt
}

// startPodOf is startPod for a Pod whose sandbox has spec.
func startPodOf(t *testing.T, shim *Shim, sandbox, id, spec string) {
	t.Helper()
	ctx := t.Context()
	for _, r := range []*v1alpha1.CreateRequest{
		{ContainerId: sandbox, Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX},
		{ContainerId: id, Kind: v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER},
	} {
		r.SandboxId, r.Bundle, r.RuntimeHandler, r.Spec = sandbox, t.TempDir(), testHandler, []byte(spec)
		_, err := shim.Create(ctx, r)
		require.NoError(t, err)
		_, err = shim.Start(ctx, &v1alpha1.StartRequest{ContainerId: r.ContainerId})
		require.NoError(t, err)
	}
}

// readFailure makes one of the reads a workspace's part of the table comes from fail, or work
// again when err is nil.
var readFailures = map[string]func(*Egress, *fakeSandboxReader, *fakeRuntime, error){
	"the Pod":     func(e *Egress, _ *fakeSandboxReader, _ *fakeRuntime, err error) { e.pods.(*fakePods).err = err },
	"the Sandbox": func(_ *Egress, s *fakeSandboxReader, _ *fakeRuntime, err error) { s.err = err },
	"the Machine": func(_ *Egress, _ *fakeSandboxReader, rt *fakeRuntime, err error) {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		rt.inspectErr = err
	},
}

// A read that fails takes nothing from a workspace that runs: the gateway closes the open
// connections of one it is no longer given. What was read last stands until readKept after it
// was read, and then the workspace stays with no right.
func TestEgress_KeepsWhatItReadLastWhileReadsFailAndNoLonger(t *testing.T) {
	for name, fail := range readFailures {
		t.Run(name, func(t *testing.T) {
			e, gw, sandboxes, rt := newReadsEgress(t)
			clock := newTestClock()
			e.now = clock.now
			require.NoError(t, e.sync(t.Context()))
			read := gw.table(t).Workspaces
			require.Len(t, read, 1)
			require.NotEmpty(t, read[0].Hosts, "control")
			require.Equal(t, "p", read[0].Principal, "control")

			fail(e, sandboxes, rt, errors.New("connection refused"))
			clock.advance(readKept - time.Second)
			require.NoError(t, e.sync(t.Context()))
			assert.Equal(t, read, gw.table(t).Workspaces, "as it was read last")

			clock.advance(time.Second)
			require.NoError(t, e.sync(t.Context()))
			assert.Equal(t, []egressapi.Workspace{{ID: "uid-1", Source: vmAddress, Hosts: []string{}}}, gw.table(t).Workspaces, "with no right")

			fail(e, sandboxes, rt, nil)
			require.NoError(t, e.sync(t.Context()))
			assert.Equal(t, read, gw.table(t).Workspaces, "read again")
		})
	}
}

// What is taken back is taken from the gateway within 30 seconds of it, whether the reads work
// or fail (ADR 0231): readKept and the table's interval together stay within them.
func TestEgress_ReadKeptStaysWithinTheRevocationBound(t *testing.T) {
	assert.LessOrEqual(t, readKept+DefaultEgressInterval, 30*time.Second)
	assert.Less(t, factsResync, readKept, "a failed read is tried again before what was read last lapses")
}

// A workspace whose Pod or Machine is gone is taken out of the table, though one was read before.
func TestEgress_LeavesOutAWorkspaceWhosePodOrMachineIsGone(t *testing.T) {
	for name, gone := range map[string]func(*Egress, *fakeRuntime){
		"the Pod": func(e *Egress, _ *fakeRuntime) { delete(e.pods.(*fakePods).pods, "team-a/ws-1") },
		"another Pod of the name": func(e *Egress, _ *fakeRuntime) {
			pods := e.pods.(*fakePods)
			pod := pods.pods["team-a/ws-1"]
			pod.UID = "uid-other"
			pods.pods["team-a/ws-1"] = pod
		},
		"the Machine": func(_ *Egress, rt *fakeRuntime) {
			rt.mu.Lock()
			defer rt.mu.Unlock()
			rt.inspectErr = v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "machine pod-1")
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, gw, _, rt := newReadsEgress(t)
			clock := newTestClock()
			e.now = clock.now
			require.NoError(t, e.sync(t.Context()))
			require.Len(t, gw.table(t).Workspaces, 1, "control")

			gone(e, rt)
			clock.advance(factsResync)
			require.NoError(t, e.sync(t.Context()))
			assert.Empty(t, gw.table(t).Workspaces)
		})
	}
}

// The gateway refuses a table whole, so what it would refuse of one workspace costs that one its
// rights and nothing of the others'.
func TestEgress_GivesAWorkspaceTheGatewayWouldRefuseNoRightAndSetsTheOthers(t *testing.T) {
	for name, principal := range map[string]string{
		"a principal past the bound":    strings.Repeat("p", egressapi.MaxPrincipal+1),
		"a principal with a line's end": "p\nq",
	} {
		t.Run(name, func(t *testing.T) {
			e, gw, sandboxes, rt := newReadsEgress(t)
			startPodOf(t, e.shim, "pod-2", "ctr-2", strings.NewReplacer("ws-1", "ws-2", "uid-1", "uid-2").Replace(testSpec))
			rt.mu.Lock()
			rt.inspect["pod-2"] = &v1alpha2.Machine{Addresses: []string{"10.77.0.6/24"}}
			rt.mu.Unlock()
			pods := e.pods.(*fakePods)
			pods.pods["team-a/ws-2"] = Pod{UID: "uid-2", Annotations: map[string]string{workspaceapi.AnnotationEgressPolicy: "web"}}
			sandboxes.items["team-a/ws-1"].Annotations[workspaceapi.AnnotationPrincipal] = principal

			require.NoError(t, e.sync(t.Context()))

			table := gw.table(t)
			require.Len(t, table.Workspaces, 2)
			assert.Equal(t, egressapi.Workspace{ID: "uid-1", Source: vmAddress, Hosts: []string{}}, table.Workspaces[0])
			assert.Equal(t, netip.MustParseAddr("10.77.0.6"), table.Workspaces[1].Source)
			assert.NotEmpty(t, table.Workspaces[1].Hosts, "the other workspace's rights")
		})
	}
}

// The address kept for a VM micad does not answer about may be another's by now. The gateway
// refuses a table that gives one address to two, so the one whose address was not read is left out.
func TestEgress_LeavesOutAWorkspaceWhoseKeptAddressIsAnothers(t *testing.T) {
	e, gw, _, rt := newReadsEgress(t)
	startPodOf(t, e.shim, "pod-2", "ctr-2", strings.NewReplacer("ws-1", "ws-2", "uid-1", "uid-2").Replace(testSpec))
	rt.mu.Lock()
	rt.inspect["pod-2"] = &v1alpha2.Machine{Addresses: []string{"10.77.0.6/24"}}
	rt.mu.Unlock()
	e.pods.(*fakePods).pods["team-a/ws-2"] = Pod{UID: "uid-2"}
	require.NoError(t, e.sync(t.Context()))
	require.Len(t, gw.table(t).Workspaces, 2, "control")

	rt.mu.Lock()
	rt.inspectFails = map[string]error{"pod-1": errors.New("connection refused")}
	rt.inspect["pod-2"] = &v1alpha2.Machine{Addresses: []string{vmAddress.String() + "/24"}}
	rt.mu.Unlock()
	require.NoError(t, e.sync(t.Context()))

	table := gw.table(t)
	require.Len(t, table.Workspaces, 1)
	assert.Equal(t, "uid-2", table.Workspaces[0].ID)
	assert.Equal(t, vmAddress, table.Workspaces[0].Source)

	// The address is forgotten with the workspace left out, so it does not come back to it when
	// micad answers for neither.
	rt.mu.Lock()
	rt.inspectFails["pod-2"] = errors.New("connection refused")
	rt.mu.Unlock()
	require.NoError(t, e.sync(t.Context()))

	table = gw.table(t)
	require.Len(t, table.Workspaces, 1)
	assert.Equal(t, "uid-2", table.Workspaces[0].ID)
}
