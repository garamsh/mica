package node

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mica/host/internal/devices/devicestest"
	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	keyboardv1alpha1 "github.com/garamsh/mica/lib/computerapi/keyboard/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
)

const (
	roleAgent   = computerv1alpha1.Role_ROLE_AGENT
	rolePerson  = computerv1alpha1.Role_ROLE_PERSON
	ofComputer  = computerv1alpha1.Scope_SCOPE_COMPUTER
	ofSession   = computerv1alpha1.Scope_SCOPE_SESSION
	withLease   = computerv1alpha1.EndOfLife_END_OF_LIFE_LEASE
	byItself    = computerv1alpha1.EndOfLife_END_OF_LIFE_ITSELF
	sessionWait = 30 * time.Second
)

// sessionClient is one session of a computer.
type sessionClient struct {
	t       *testing.T
	at      wire.Endpoint
	token   string
	conn    *wire.Conn
	welcome *computerv1alpha1.Welcome
	last    uint64
	lease   string
}

func bearer(token string) http.Header { return http.Header{"Authorization": {"Bearer " + token}} }

func openSession(t *testing.T, at wire.Endpoint, token string) *sessionClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), sessionWait)
	defer cancel()
	conn, err := at.Dial(ctx, computerapi.PathControl, bearer(token), wire.MaxControl)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	first := &computerv1alpha1.ControlMessage{}
	_, err = conn.Receive(first)
	require.NoError(t, err)
	require.NotNil(t, first.GetWelcome())
	return &sessionClient{t: t, at: at, token: token, conn: conn, welcome: first.GetWelcome()}
}

// ask answers what the computer answers r, past the events before it.
func (c *sessionClient) ask(r *computerv1alpha1.ControlRequest) *computerv1alpha1.Answer {
	c.t.Helper()
	c.last++
	r.Id = c.last
	require.NoError(c.t, c.conn.Send(r))
	for {
		m := &computerv1alpha1.ControlMessage{}
		_, err := c.conn.Receive(m)
		require.NoError(c.t, err)
		if m.GetAnswer().GetId() == r.GetId() {
			return m.GetAnswer()
		}
	}
}

func (c *sessionClient) must(r *computerv1alpha1.ControlRequest) *computerv1alpha1.Answer {
	c.t.Helper()
	a := c.ask(r)
	require.Nil(c.t, a.GetRefusal())
	return a
}

func (c *sessionClient) halt(scope computerv1alpha1.Scope, role computerv1alpha1.Role) {
	c.t.Helper()
	c.must(&computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Halt{Halt: &computerv1alpha1.Halt{Scope: scope, Role: role}}})
}

func (c *sessionClient) resume(scope computerv1alpha1.Scope, role computerv1alpha1.Role) {
	c.t.Helper()
	c.must(&computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Resume{Resume: &computerv1alpha1.Resume{Scope: scope, Role: role}}})
}

func (c *sessionClient) acquire() *computerv1alpha1.Answer {
	c.t.Helper()
	a := c.ask(&computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Acquire{Acquire: &computerv1alpha1.Acquire{Capability: computerapi.CapabilityProcess, Role: roleAgent}}})
	c.lease = a.GetAcquired().GetLease()
	return a
}

// start starts a shell script under key, which takes input.
func (c *sessionClient) start(key, script string, life computerv1alpha1.EndOfLife) *computerv1alpha1.ProcessStatus {
	c.t.Helper()
	if c.lease == "" {
		require.Nil(c.t, c.acquire().GetRefusal())
	}
	return c.must(&computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_StartProcess{StartProcess: &computerv1alpha1.StartProcess{
		Lease: c.lease, Key: key, Epoch: c.welcome.GetEpoch(), Command: []string{"sh", "-c", script}, EndOfLife: life, TakesInput: true,
	}}}).GetProcess()
}

// sessionMedia is the media connection of a session.
type sessionMedia struct {
	c    *sessionClient
	conn *wire.Conn
}

func (c *sessionClient) media() *sessionMedia {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(c.t.Context(), sessionWait)
	defer cancel()
	conn, err := c.at.Dial(ctx, computerapi.PathMedia, bearer(c.token), wire.MaxMedia)
	require.NoError(c.t, err)
	c.t.Cleanup(func() { _ = conn.Close() })
	m := &sessionMedia{c: c, conn: conn}
	m.send(&computerv1alpha1.MediaRequest{Id: 1, Request: &computerv1alpha1.MediaRequest_OpenMedia{
		OpenMedia: &computerv1alpha1.OpenMedia{Session: c.welcome.GetSession(), MediaToken: c.welcome.GetMediaToken()},
	}})
	require.NotNil(c.t, m.receive().GetMediaOpened())
	return m
}

func (m *sessionMedia) send(r *computerv1alpha1.MediaRequest) {
	m.c.t.Helper()
	require.NoError(m.c.t, m.conn.Send(r))
}

func (m *sessionMedia) receive() *computerv1alpha1.MediaMessage {
	m.c.t.Helper()
	got := &computerv1alpha1.MediaMessage{}
	_, err := m.conn.Receive(got)
	require.NoError(m.c.t, err)
	require.Nil(m.c.t, got.GetMediaRefused())
	return got
}

func (m *sessionMedia) read(process string, from uint64) {
	m.c.t.Helper()
	m.send(&computerv1alpha1.MediaRequest{Id: 2, Request: &computerv1alpha1.MediaRequest_ReadProcess{
		ReadProcess: &computerv1alpha1.ReadProcess{Lease: m.c.lease, Process: process, Offset: from},
	}})
}

// input sends data as the input from offset on, and ends the input after it where end is true.
func (m *sessionMedia) input(process string, offset uint64, data string, end bool) {
	m.c.t.Helper()
	m.send(&computerv1alpha1.MediaRequest{Id: 3, Request: &computerv1alpha1.MediaRequest_ProcessInput{ProcessInput: &computerv1alpha1.ProcessInput{
		Lease: m.c.lease, Process: process, Epoch: m.c.welcome.GetEpoch(), Offset: offset, Data: []byte(data), End: end,
	}}})
}

// prints takes the output until it is want.
func (m *sessionMedia) prints(want string) {
	m.c.t.Helper()
	timer := time.AfterFunc(sessionWait, func() { _ = m.conn.Close() })
	defer timer.Stop()
	for got := ""; got != want; {
		got += string(m.receive().GetEvent().GetProcessOutput().GetData())
		require.True(m.c.t, strings.HasPrefix(want, got), "the output is %q, not %q", got, want)
	}
}

// call makes a request of the computer's base calls, or describe.
func callComputer(t *testing.T, at wire.Endpoint, token, method, path, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, at.URL+"/"+path, strings.NewReader(body))
	require.NoError(t, err)
	req.Header = bearer(token)
	transport := at.Transport()
	t.Cleanup(transport.CloseIdleConnections)
	resp, err := transport.RoundTrip(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func describeComputer(t *testing.T, at wire.Endpoint) *computerv1alpha1.Description {
	t.Helper()
	resp := callComputer(t, at, suitePerson, http.MethodGet, computerapi.PathDescribe, "")
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, "%s", data)
	d := &computerv1alpha1.Description{}
	require.NoError(t, protojson.Unmarshal(data, d))
	return d
}

// checkRestart checks that a computer's processes and its halt go on over a restart of the node agent.
// restart ends the node agent that serves at, begins another, and answers where that one serves.
func checkRestart(t *testing.T, at wire.Endpoint, restart func() wire.Endpoint) {
	const counts = "echo began; while read -r l; do echo got $l; done; echo over"
	c := openSession(t, at, suiteAgent)
	goesOn := c.start("goes-on", counts, byItself).GetProcess()
	c.start("with-the-lease", "echo began; exec sleep 600", withLease)
	m := c.media()
	m.read(goesOn, 0)
	m.input(goesOn, 0, "one\n", false)
	m.prints("began\ngot one\n")

	at = restart()
	c = openSession(t, at, suiteAgent)
	again := c.start("goes-on", counts, byItself)
	assert.Equal(t, goesOn, again.GetProcess(), "the same start is the process that runs")
	assert.EqualValues(t, len("one\n"), again.GetInputOffset())
	assert.EqualValues(t, len("one\n"), again.GetInputTaken())
	m = c.media()
	m.read(goesOn, 0)
	// What was sent before the restart is sent again, as by a client that got no answer.
	m.input(goesOn, 0, "one\ntwo\n", true)
	m.prints("began\ngot one\ngot two\nover\n")
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		ends := map[string]*computerv1alpha1.ProcessEnd{}
		for _, p := range c.must(&computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_ListProcesses{ListProcesses: &computerv1alpha1.ListProcesses{Lease: c.lease}}}).GetProcesses().GetProcesses() {
			ends[p.GetKey()] = p.GetEnd()
		}
		if assert.NotNil(collect, ends["goes-on"]) {
			assert.Zero(collect, ends["goes-on"].GetCode())
		}
		assert.EqualValues(collect, sigTerm, ends["with-the-lease"].GetSignal(), "its lease ended with the node agent")
	}, sessionWait, 20*time.Millisecond)

	person := openSession(t, at, suitePerson)
	person.halt(ofComputer, rolePerson)
	at = restart()
	assert.Equal(t, rolePerson.String(), describeComputer(t, at).GetState().GetHaltedBy().String())
	const echo = `{"command":["echo","ran"]}`
	assert.Equal(t, http.StatusConflict, callComputer(t, at, suiteAgent, http.MethodPost, "exec", echo).StatusCode)
	openSession(t, at, suitePerson).resume(ofComputer, rolePerson)
	assert.Equal(t, http.StatusOK, callComputer(t, at, suiteAgent, http.MethodPost, "exec", echo).StatusCode)
}

func TestSessionsGoOnOverARestartOfTheNodeAgent(t *testing.T) {
	for name, onSocket := range map[string]bool{"unix": true, "websocket": false} {
		t.Run(name, func(t *testing.T) {
			s := newServedComputer(t, true)
			checkRestart(t, s.listen(t, onSocket), func() wire.Endpoint {
				s.restart(t)
				return s.listen(t, onSocket)
			})
		})
	}
}

// restart ends the node agent as its stop does, and begins another from what it left.
func (s *servedComputer) restart(t *testing.T) {
	t.Helper()
	s.shim.sessions.Close()
	s.shim.Close()
	shim, err := NewShim(s.state, Runtimes{testHandler: s.client}, testLog(), 10*time.Millisecond)
	require.NoError(t, err)
	t.Cleanup(shim.Close)
	s.serve(t, shim, true)
}

func TestWithoutSessionsTheNodeAPIServesNoComputer(t *testing.T) {
	at := newServedComputer(t, false).listen(t, false)
	// As on a path the node API knows no call of.
	unknown := problemOf(t, callComputer(t, at, suitePerson, http.MethodGet, "nothing/v1", ""))
	for _, path := range []string{computerapi.PathDescribe, computerapi.PathControl, computerapi.PathMedia} {
		p := problemOf(t, callComputer(t, at, suitePerson, http.MethodGet, path, ""))
		assert.Equal(t, unknown.Type, p.Type, path)
		assert.Equal(t, unknown.Status, p.Status, path)
	}
}

func TestDescribeWakesNoComputer(t *testing.T) {
	s := newServedComputer(t, true)
	at := s.listen(t, false)
	assert.Equal(t, "team-a/ws-1", describeComputer(t, at).GetId())
	assert.Equal(t, computerv1alpha1.Power_POWER_RUNNING.String(), describeComputer(t, at).GetState().GetPower().String())
	require.Equal(t, http.StatusOK, callComputer(t, at, suitePerson, http.MethodPost, "pause", "").StatusCode)
	assert.Equal(t, computerv1alpha1.Power_POWER_ASLEEP.String(), describeComputer(t, at).GetState().GetPower().String())
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_PAUSED, s.rt.state("pod-1"))
}

func TestAComputerThatIsNotHereIsToldOnlyToThoseWhoMayDescribeIt(t *testing.T) {
	s := newServedComputer(t, true)
	at := serveComputer(t, s.api, nodeapi.Sandbox{Namespace: "team-a", Name: "other"}, false)
	for token, status := range map[string]int{suitePerson: http.StatusNotFound, "outsider": http.StatusForbidden, "nobody": http.StatusUnauthorized} {
		assert.Equal(t, status, callComputer(t, at, token, http.MethodGet, computerapi.PathDescribe, "").StatusCode, token)
		assert.Equal(t, status, callComputer(t, at, token, http.MethodGet, computerapi.PathControl, "").StatusCode, token)
	}
}

func TestACallerWhoMayNotDescribeAComputerMakesNothingOfIt(t *testing.T) {
	s := newServedComputer(t, true)
	at := s.listen(t, false)
	for _, path := range []string{computerapi.PathDescribe, computerapi.PathControl, computerapi.PathMedia} {
		assert.Equal(t, http.StatusForbidden, callComputer(t, at, "outsider", http.MethodGet, path, "").StatusCode, path)
	}
	assert.False(t, s.shim.sessions.has("pod-1"))
	assert.NoFileExists(t, s.shim.sessions.path("pod-1"))
	describeComputer(t, at)
	assert.True(t, s.shim.sessions.has("pod-1"), "the control: one who may")
}

func TestTheSessionsOfAVMEndWithIt(t *testing.T) {
	s := newServedComputer(t, true)
	c := openSession(t, s.listen(t, false), suiteAgent)
	c.halt(ofComputer, roleAgent)
	kept := s.shim.sessions.path("pod-1")
	require.FileExists(t, kept)
	_, err := s.shim.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "pod-1", Signal: uint32(sigKill)})
	require.NoError(t, err)

	for {
		m := &computerv1alpha1.ControlMessage{}
		_, err := c.conn.Receive(m)
		require.NoError(t, err)
		if ended := m.GetEvent().GetSessionEnded(); ended != nil {
			assert.Equal(t, computerv1alpha1.SessionEndReason_SESSION_END_REASON_COMPUTER_GONE.String(), ended.GetReason().String())
			break
		}
	}
	require.Eventually(t, func() bool { _, err := os.Stat(kept); return os.IsNotExist(err) }, sessionWait, 10*time.Millisecond)
}

func TestWhatWasKeptOfAComputerThatIsGoneIsRemovedAtTheStart(t *testing.T) {
	// The records keep the VMs that ended of a Sandbox whose VM runs, in no order.
	for range 10 {
		s := newServedComputer(t, false)
		ended := *s.shim.recs.Containers["pod-1"]
		ended.ID, ended.Proc = "pod-0", &process{Status: statusStopped}
		s.shim.mu.Lock()
		s.shim.recs.Containers["pod-0"] = &ended
		s.shim.mu.Unlock()
		dir := t.TempDir()
		const halted = `{"version":1,"haltedBy":2}`
		for _, key := range []string{"gone", "pod-0", "pod-1"} {
			require.NoError(t, os.WriteFile(filepath.Join(dir, key+".json"), []byte(halted), 0o600))
		}
		sessions, err := NewSessions(s.shim, SessionOptions{Credentials: s.policy, Authz: s.policy, Dir: dir}, testLog())
		require.NoError(t, err)
		sessions.Close()
		assert.NoFileExists(t, filepath.Join(dir, "gone.json"))
		assert.NoFileExists(t, filepath.Join(dir, "pod-0.json"))
		assert.FileExists(t, filepath.Join(dir, "pod-1.json"))
	}
}

func TestASessionRunsNoCommandInAPodThatACallMayNotEnter(t *testing.T) {
	s := newServedComputer(t, true)
	secret := cleanPods()
	pod := secret.pods["team-a/ws-1"]
	pod.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "KEY", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{}}}}
	s.shim.sessions.pods = newPodPolicy(secret)
	c := openSession(t, s.listen(t, false), suiteAgent)
	assert.Equal(t, computerv1alpha1.RefusalReason_REFUSAL_REASON_FORBIDDEN.String(), c.acquire().GetRefusal().GetReason().String())
}

func TestARunningCommandKeepsItsVMAwakeAndAnOpenSessionDoesNot(t *testing.T) {
	s := newServedComputer(t, true)
	clock := newTestClock()
	s.shim.sleep.now = clock.now
	pauser := NewIdlePauser(s.shim, 10*time.Minute, time.Hour, testLog())
	// The last use is one on the test's clock.
	s.shim.sleep.use("pod-1")()
	c := openSession(t, s.listen(t, false), suiteAgent)
	m := c.media()
	process := c.start("k", "cat", byItself).GetProcess()
	clock.advance(time.Hour)
	pauser.pass(t.Context())
	require.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, s.rt.state("pod-1"))

	m.input(process, 0, "", true)
	require.Eventually(t, func() bool { return c.start("k", "cat", byItself).GetEnd() != nil }, sessionWait, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		clock.advance(time.Hour)
		pauser.pass(t.Context())
		return s.rt.state("pod-1") == v1alpha2.MachineState_MACHINE_STATE_PAUSED
	}, sessionWait, 10*time.Millisecond)
}

func TestAHaltIsAnsweredWhileTheMediaConnectionIsFull(t *testing.T) {
	for name, onSocket := range map[string]bool{"unix": true, "websocket": false} {
		t.Run(name, func(t *testing.T) {
			s := newServedComputer(t, true)
			c := openSession(t, s.listen(t, onSocket), suiteAgent)
			m := c.media()
			m.read(c.start("k", "exec cat /dev/zero", byItself).GetProcess(), 0)
			// Nobody reads the connection, and the command writes more than it can hold.
			time.Sleep(time.Second)
			asked := time.Now()
			c.halt(ofSession, 0)
			assert.Less(t, time.Since(asked), time.Second)
		})
	}
}

func TestAnActionOfADeviceIsAUseOfItsVM(t *testing.T) {
	s, shim := newComputer(t)
	s.desk = devicestest.NewDesk(t)
	s.serve(t, shim, true)
	c := openSession(t, s.listen(t, false), suiteAgent)
	lease := c.must(&computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Acquire{Acquire: &computerv1alpha1.Acquire{
		Capability: computerapi.CapabilityKeyboard, Role: roleAgent, Mode: computerv1alpha1.Mode_MODE_CONTROL,
	}}}).GetAcquired().GetLease()
	clock := newTestClock()
	shim.sleep.now = clock.now
	shim.sleep.use("pod-1")()
	clock.advance(time.Hour)
	require.Equal(t, time.Hour, shim.sleep.idleFor("pod-1"), "a lease alone is no use")
	c.must(&computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Act{Act: &computerv1alpha1.Act{
		Lease: lease, Key: "k", Epoch: c.welcome.GetEpoch(), ExpiresNs: c.welcome.GetNowNs() + uint64(sessionWait),
		Action: &computerv1alpha1.Act_Keyboard{Keyboard: &keyboardv1alpha1.Action{Action: &keyboardv1alpha1.Action_Type{Type: &keyboardv1alpha1.Type{Text: "a"}}}},
	}}})
	assert.Zero(t, shim.sleep.idleFor("pod-1"))
}
