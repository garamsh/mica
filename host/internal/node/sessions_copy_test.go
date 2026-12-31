package node

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
	"github.com/garamsh/mica/lib/nodeapi"
)

// A computer copied from a snapshot has none of what the sessions of the first one hold: its session, its
// lease, its processes and its halt are not the copy's. The first computer, which they are of, is the
// control.
func TestNothingOfTheFirstComputersSessionsOpensACopy(t *testing.T) {
	s := newSuspendable(t, true)
	at := s.listen(t, false)
	agent := openSession(t, at, suiteAgent)
	agent.start("goes-on", countsLines, byItself)
	leased := agent.lease
	agent.media()

	f := &snapshotFixture{
		rt: s.rt.fakeRuntime, shim: s.shim, client: s.suspends.client, cluster: s.suspends.cluster,
		snapshots: newFakeSnapshots(sandboxSnapshot("team-a", "snap", "ws-1", "u1")), sandboxes: s.suspends.api.fakeSandboxes,
	}
	f.sn = NewSnapshotter(f.shim, f.snapshots, f.sandboxes, f.cluster, testNode, 0, testLog())
	openSession(t, at, suitePerson).halt(ofComputer, rolePerson)
	require.NoError(t, f.sn.pass(t.Context()))
	require.True(t, f.snapshots.get(t, "team-a", "snap").Ready())
	f.sandboxFrom("ws-2", "snap")
	f.cluster.mu.Lock()
	f.cluster.pods["team-a/ws-2"] = podWithMemory("uid-2", "1Gi")
	f.cluster.mu.Unlock()
	require.NoError(t, f.createPodFromSpec(t, "pod-2", "ctr-2", []byte(strings.NewReplacer(`"ws-1"`, `"ws-2"`, `"uid-1"`, `"uid-2"`).Replace(testSpec))))
	copied := serveComputer(t, s.api, nodeapi.Sandbox{Namespace: "team-a", Name: "ws-2"}, false)

	const echo = `{"command":["echo","ran"]}`
	assert.Equal(t, http.StatusConflict, callComputer(t, at, suiteAgent, http.MethodPost, "exec", echo).StatusCode)
	assert.Equal(t, http.StatusOK, callComputer(t, copied, suiteAgent, http.MethodPost, "exec", echo).StatusCode, "nobody halted the copy")

	ctx, cancel := context.WithTimeout(t.Context(), sessionWait)
	defer cancel()
	media, err := copied.Dial(ctx, computerapi.PathMedia, bearer(suiteAgent), wire.MaxMedia)
	require.NoError(t, err)
	defer media.Close()
	require.NoError(t, media.Send(&computerv1alpha1.MediaRequest{Id: 1, Request: &computerv1alpha1.MediaRequest_OpenMedia{
		OpenMedia: &computerv1alpha1.OpenMedia{Session: agent.welcome.GetSession(), MediaToken: agent.welcome.GetMediaToken()},
	}}))
	answered := &computerv1alpha1.MediaMessage{}
	_, err = media.Receive(answered)
	require.NoError(t, err)
	assert.NotNil(t, answered.GetMediaRefused(), "the first computer's session is not the copy's: %v", answered)

	other := openSession(t, copied, suiteAgent)
	list := func(lease string) *computerv1alpha1.Answer {
		return other.ask(&computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_ListProcesses{ListProcesses: &computerv1alpha1.ListProcesses{Lease: lease}}})
	}
	assert.NotNil(t, list(leased).GetRefusal(), "nor is its lease")
	require.Nil(t, other.acquire().GetRefusal())
	assert.Empty(t, list(other.lease).GetProcesses().GetProcesses(), "nor its process, though the program runs in both")
}
