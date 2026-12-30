package node

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
	"github.com/garamsh/mica/lib/workspaceapi"
)

const countsLines = "echo began; while read -r l; do echo got $l; done; echo over"

// asPerson is the lease on processes and the media connection of a person.
func asPerson(c *sessionClient) *sessionClient {
	c.t.Helper()
	a := c.must(&computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Acquire{Acquire: &computerv1alpha1.Acquire{Capability: "process/v1alpha1", Role: rolePerson}}})
	c.lease = a.GetAcquired().GetLease()
	return c
}

// endOf answers how the caller's process under key ended, or nil while it runs.
func (c *sessionClient) endOf(key string) *computerv1alpha1.ProcessEnd {
	c.t.Helper()
	for _, p := range c.must(&computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_ListProcesses{ListProcesses: &computerv1alpha1.ListProcesses{Lease: c.lease}}}).GetProcesses().GetProcesses() {
		if p.GetKey() == key {
			return p.GetEnd()
		}
	}
	c.t.Fatalf("no process has the key %s", key)
	return nil
}

// signalled answers the signals the guest was sent for a command, in order.
func (s *servedComputer) signalled(id string) []uint32 {
	s.rt.host.mu.Lock()
	defer s.rt.host.mu.Unlock()
	return s.rt.host.run[id].signals
}

func TestProcessesGoOnOverASleepOnTheNodesDisk(t *testing.T) {
	s := newServedComputer(t, true)
	at := s.listen(t, false)
	person := asPerson(openSession(t, at, suitePerson))
	goesOn := person.start("goes-on", countsLines, byItself).GetProcess()
	m := person.media()
	m.read(goesOn, 0)
	m.input(goesOn, 0, "one\n", false)
	m.prints("began\ngot one\n")
	agent := openSession(t, at, suiteAgent)
	halted := agent.start("halted", "exec sleep 600", byItself).GetProcess()

	require.Equal(t, http.StatusOK, callComputer(t, at, suitePerson, http.MethodPost, "pause", "").StatusCode)
	_, _, inUse := s.shim.sleep.asleep("pod-1")
	assert.False(t, inUse, "a command of a VM that sleeps is no use of it")
	_, err := s.shim.sleepToDisk(t.Context(), "pod-1", "test")
	require.NoError(t, err)
	person.halt(ofComputer, rolePerson)
	assert.Equal(t, computerv1alpha1.Power_POWER_ASLEEP.String(), describeComputer(t, at).GetState().GetPower().String())

	generation := person.welcome.GetState().GetGeneration()
	asPerson(person)
	state := describeComputer(t, at).GetState()
	assert.Equal(t, computerv1alpha1.Power_POWER_RUNNING.String(), state.GetPower().String(), "an Acquire wakes it")
	assert.Greater(t, state.GetGeneration(), generation)
	assert.Equal(t, rolePerson.String(), state.GetHaltedBy().String())
	assert.Equal(t, []uint32{sigTerm}, s.signalled(halted), "before the wake is over")
	require.Eventually(t, func() bool { return agent.endOf("halted") != nil }, sessionWait, 10*time.Millisecond)
	_, _, inUse = s.shim.sleep.asleep("pod-1")
	assert.True(t, inUse, "and what runs is a use again")
	m.input(goesOn, 4, "two\n", true)
	m.prints("got two\nover\n")
}

// A halt that came while the VM was thought to sleep reaches it once it is found to run.
func TestAVMThatRunsWithoutAWakeWakesItsSessions(t *testing.T) {
	for name, runs := range map[string]func(*testing.T, *servedComputer, wire.Endpoint, func()){
		"a pause that failed": func(t *testing.T, s *servedComputer, at wire.Endpoint, halt func()) {
			s.rt.set(func() { s.rt.onPause = func(string) error { halt(); return failed("it does not pause") } })
			assert.NotEqual(t, http.StatusOK, callComputer(t, at, suitePerson, http.MethodPost, "pause", "").StatusCode)
		},
		"a restore the records lost": func(t *testing.T, s *servedComputer, at wire.Endpoint, halt func()) {
			require.Equal(t, http.StatusOK, callComputer(t, at, suitePerson, http.MethodPost, "pause", "").StatusCode)
			_, err := s.shim.sleepToDisk(t.Context(), "pod-1", "test")
			require.NoError(t, err)
			halt()
			s.shim.update("pod-1", func(c *container) {
				c.Restores++
				c.Disk.Restoring = restoredID(c)
			})
			_, err = s.client.RestoreMachine(t.Context(), &v1alpha2.RestoreMachineRequest{MachineId: "pod-1-r1", RequestId: "lost", SnapshotId: "pod-1-s0", SnapshotDigest: fakeDigest("pod-1-s0")})
			require.NoError(t, err)
			NewDiskSleeper(s.shim, DiskSleeperOptions{Interval: time.Hour}, testLog()).pass(t.Context())
			require.Nil(t, record(t, s.shim, "pod-1").Disk, "the setup: the pass found it")
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newServedComputer(t, true)
			at := s.listen(t, false)
			agent := openSession(t, at, suiteAgent)
			halted := agent.start("halted", "exec sleep 600", byItself).GetProcess()
			person := openSession(t, at, suitePerson)
			runs(t, s, at, func() {
				person.halt(ofComputer, rolePerson)
				assert.Empty(t, s.signalled(halted))
			})
			assert.Equal(t, []uint32{sigTerm}, s.signalled(halted))
			assert.Equal(t, computerv1alpha1.Power_POWER_RUNNING.String(), describeComputer(t, at).GetState().GetPower().String())
		})
	}
}

// suspendable is a served computer whose Sandbox can be suspended.
type suspendable struct {
	*servedComputer
	suspends *suspendFixture
	// readsPods says that the node agent reads the Pod's spec, which names its containers before any
	// is created.
	readsPods bool
}

func newSuspendable(t *testing.T, readsPods bool) *suspendable {
	t.Helper()
	s := &servedComputer{rt: newComputerRuntime(t), policy: &suitePolicy{}, state: filepath.Join(t.TempDir(), "state.json")}
	s.client = serveRuntime(t, s.rt)
	f := &suspendFixture{rt: s.rt.fakeRuntime, api: &fakeSuspendAPI{fakeSandboxes: &fakeSandboxes{objects: map[nodeapi.Sandbox]*SandboxObject{
		ws1: {UID: "sb-uid", ResourceVersion: "1", Annotations: map[string]string{}, OperatingMode: "Running", TemplateDigest: madeFrom},
	}}}, cluster: newFakeCluster(map[string]*Pod{"team-a/ws-1": podWithMemory("uid-1", "1Gi")})}
	c := &suspendable{servedComputer: s, suspends: f, readsPods: readsPods}
	c.begin(t)
	startPod(t, f.client, "pod-1", "ctr-1")
	return c
}

// begin begins a node agent on what an earlier one left.
func (s *suspendable) begin(t *testing.T) {
	t.Helper()
	path, shim := serveShim(t, s.state, s.rt.fakeRuntime, s.client)
	if s.readsPods {
		require.NoError(t, shim.SetMachineSizing(DefaultMachineDefaults, s.suspends.cluster))
	}
	s.suspends.shim, s.suspends.client = shim, shimClient(t, path)
	s.suspends.sp = NewSuspender(shim, s.suspends.api, s.suspends.cluster, testNode, 0, 0, testLog())
	s.serve(t, shim, true)
}

func (s *suspendable) mode(m string) { s.suspends.sandbox().OperatingMode = m }

// suspend has the VM kept, which runs on until endSuspended.
func (s *suspendable) suspend(t *testing.T) {
	t.Helper()
	s.mode(workspaceapi.OperatingModeSuspended)
	s.rt.set(func() { s.rt.ignoresTerm = map[string]bool{"ctr-1": true} })
	_, err := s.suspends.client.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "ctr-1", Signal: 15})
	require.NoError(t, err)
	require.Contains(t, s.rt.heldSnapshots(), "suspend-pod-1")
}

func (s *suspendable) endSuspended(t *testing.T) {
	t.Helper()
	_, err := s.suspends.client.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "ctr-1", Signal: 9})
	require.NoError(t, err)
	waitFor(t, s.suspends.client, "ctr-1", "")
	_, err = s.suspends.client.Delete(t.Context(), &v1alpha1.DeleteRequest{ContainerId: "ctr-1"})
	require.NoError(t, err)
	s.end(t, "pod-1")
}

// end ends the VM of a Pod, whose sandbox container is id.
func (s *suspendable) end(t *testing.T, id string) {
	t.Helper()
	_, err := s.suspends.client.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: id, Signal: 9})
	require.NoError(t, err)
	waitFor(t, s.suspends.client, id, "")
	_, err = s.suspends.client.Delete(t.Context(), &v1alpha1.DeleteRequest{ContainerId: id})
	require.NoError(t, err)
}

// create creates and starts the container id of the Pod whose sandbox container is pod, which is the
// Pod's VM where the two are one.
func (s *suspendable) create(t *testing.T, pod, id string) {
	t.Helper()
	kind := v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER
	if pod == id {
		kind = v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX
	}
	_, err := s.suspends.client.Create(t.Context(), &v1alpha1.CreateRequest{ContainerId: id, SandboxId: pod, Kind: kind, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	require.NoError(t, err)
	_, err = s.suspends.client.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: id})
	require.NoError(t, err)
}

// checkSuspend checks that a halt and the processes of a Sandbox go on in the VM of its next Pod. between
// runs while it has none.
func checkSuspend(t *testing.T, s *suspendable, between func()) {
	at := s.listen(t, false)
	person := asPerson(openSession(t, at, suitePerson))
	goesOn := person.start("goes-on", countsLines, byItself).GetProcess()
	person.start("ended", "exit 3", byItself)
	m := person.media()
	m.read(goesOn, 0)
	m.input(goesOn, 0, "one\n", false)
	m.prints("began\ngot one\n")
	agent := openSession(t, at, suiteAgent)
	halted := agent.start("halted", "trap '' TERM; echo ignores; while :; do sleep 0.1; done", byItself).GetProcess()
	ignores := agent.media()
	ignores.read(halted, 0)
	ignores.prints("ignores\n")
	require.Eventually(t, func() bool { return person.endOf("ended") != nil }, sessionWait, 10*time.Millisecond)

	s.suspend(t)
	assert.Equal(t, computerv1alpha1.RefusalReason_REFUSAL_REASON_ASLEEP.String(), agent.acquire().GetRefusal().GetReason().String(),
		"nothing is begun in a VM whose snapshot is taken")
	person.halt(ofComputer, rolePerson)
	require.Eventually(t, func() bool { return len(s.signalled(halted)) > 0 }, sessionWait, 10*time.Millisecond, "the VM runs until its Pod ended")
	s.endSuspended(t)
	between()

	s.mode("Running")
	s.create(t, "pod-2", "pod-2")
	assert.Equal(t, []uint32{sigTerm, sigTerm}, s.signalled(halted), "again by the time the next VM runs, and before its Pod has a container")
	s.create(t, "pod-2", "ctr-2")
	s.suspends.sp.pass(t.Context())
	require.NotContains(t, s.suspends.sandbox().Annotations, workspaceapi.AnnotationSuspendSnapshot)
	assert.NoFileExists(t, s.shim.sessions.path("suspend-pod-1"), "what the snapshot kept goes with it")

	at = s.listen(t, false)
	assert.Equal(t, rolePerson.String(), describeComputer(t, at).GetState().GetHaltedBy().String())
	assert.Equal(t, http.StatusConflict, callComputer(t, at, suiteAgent, http.MethodPost, "exec", `{"command":["echo","ran"]}`).StatusCode)
	agent = openSession(t, at, suiteAgent)
	agent.acquire()
	assert.Equal(t, halted, agent.must(&computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_AttachProcess{AttachProcess: &computerv1alpha1.AttachProcess{Lease: agent.lease, Process: &computerv1alpha1.AttachProcess_Key{Key: "halted"}}}}).GetProcess().GetProcess())
	require.Eventually(t, func() bool { return agent.endOf("halted").GetSignal() == int32(sigKill) }, sessionWait, 50*time.Millisecond, "SIGKILL follows")
	person = asPerson(openSession(t, at, suitePerson))
	assert.EqualValues(t, 3, person.endOf("ended").GetCode())
	assert.Equal(t, goesOn, person.start("goes-on", countsLines, byItself).GetProcess())
	m = person.media()
	m.read(goesOn, 0)
	m.input(goesOn, 4, "two\n", true)
	m.prints("began\ngot one\ngot two\nover\n")
}

func TestAHaltAndTheProcessesGoOnOverASuspend(t *testing.T) {
	for name, readsPods := range map[string]bool{"a Pod whose main container is read": true, "a Pod that has no main container yet": false} {
		t.Run(name, func(t *testing.T) { checkSuspend(t, newSuspendable(t, readsPods), func() {}) })
	}
}

func TestAHaltAndTheProcessesGoOnOverASuspendWhileTheNodeAgentRestarts(t *testing.T) {
	s := newSuspendable(t, true)
	checkSuspend(t, s, func() {
		s.shim.sessions.Close()
		s.shim.Close()
		s.begin(t)
	})
}

// A node agent that ended between the end of a VM and what follows it left the VM's file as it was.
func TestTheNextNodeAgentKeepsAnEndedVMsSessionsWithItsSuspendSnapshot(t *testing.T) {
	s := newSuspendable(t, true)
	openSession(t, s.listen(t, false), suitePerson).halt(ofComputer, rolePerson)
	s.suspend(t)
	s.shim.sessions.Close()
	s.endSuspended(t)
	s.shim.Close()
	require.FileExists(t, s.shim.sessions.path("pod-1"))
	s.begin(t)
	assert.NoFileExists(t, s.shim.sessions.path("pod-1"))
	assert.FileExists(t, s.shim.sessions.path("suspend-pod-1"))

	s.mode("Running")
	startPod(t, s.suspends.client, "pod-2", "ctr-2")
	assert.Equal(t, rolePerson.String(), describeComputer(t, s.listen(t, false)).GetState().GetHaltedBy().String())
}

// A Pod may take long to end once its VM is kept, and the VM runs until then.
func TestAHaltIsCarriedOutInAVMThatIsKeptAndRunsOn(t *testing.T) {
	for name, between := range map[string]func(*testing.T, *suspendable){
		"one node agent": func(*testing.T, *suspendable) {},
		"the next node agent": func(t *testing.T, s *suspendable) {
			s.shim.sessions.Close()
			s.shim.Close()
			s.begin(t)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSuspendable(t, true)
			agent := openSession(t, s.listen(t, false), suiteAgent)
			runs := agent.start("k", "trap '' TERM; echo ignores; while :; do sleep 0.1; done", byItself).GetProcess()
			m := agent.media()
			m.read(runs, 0)
			m.prints("ignores\n")
			s.suspend(t)
			between(t, s)
			openSession(t, s.listen(t, false), suitePerson).halt(ofComputer, rolePerson)
			require.Eventually(t, func() bool { return slices.Equal([]uint32{sigTerm, uint32(sigKill)}, s.signalled(runs)) }, sessionWait, 50*time.Millisecond)
		})
	}
}

func TestASuspendThatFailsWakesTheSessionsAgain(t *testing.T) {
	s := newSuspendable(t, true)
	at := s.listen(t, false)
	agent := openSession(t, at, suiteAgent)
	agent.start("goes-on", "exec cat", byItself)
	s.mode(workspaceapi.OperatingModeSuspended)
	s.rt.set(func() { s.rt.snapshotErr = v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_FAILED, "no room") })
	_, err := s.suspends.client.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "ctr-1", Signal: 15})
	require.Error(t, err)
	require.Eventually(t, func() bool {
		return describeComputer(t, at).GetState().GetPower() == computerv1alpha1.Power_POWER_RUNNING
	}, sessionWait, 10*time.Millisecond)
	agent.start("after", "exec cat", byItself)
	assert.Nil(t, agent.endOf("goes-on"))
}

func TestASuspendThatFailsWakesTheSessionsThoughItsSnapshotIsNotTakenOffYet(t *testing.T) {
	s := newSuspendable(t, true)
	at := s.listen(t, false)
	agent := openSession(t, at, suiteAgent)
	agent.start("goes-on", "exec cat", byItself)
	s.mode(workspaceapi.OperatingModeSuspended)
	s.rt.set(func() {
		s.rt.onSnapshot = func(string) { s.suspends.api.sandboxErr = context.DeadlineExceeded }
		s.rt.snapshotErr = v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_FAILED, "no room")
	})
	_, err := s.suspends.client.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "ctr-1", Signal: 15})
	require.Error(t, err)
	require.NotNil(t, s.shim.suspendRecord(ws1), "the setup: the record stays while the Sandbox is not read")
	require.Eventually(t, func() bool {
		return describeComputer(t, at).GetState().GetPower() == computerv1alpha1.Power_POWER_RUNNING
	}, sessionWait, 10*time.Millisecond)
	agent.start("after", "exec cat", byItself)
}

// A Pod whose VM was restored may end before the snapshot is taken off the Sandbox, and the next one is
// restored from it too.
func TestAHaltOfARestoredVMHoldsInTheNextFromTheSameSnapshot(t *testing.T) {
	for name, between := range map[string]func(*testing.T, *suspendable, func()){
		"one node agent": func(_ *testing.T, _ *suspendable, end func()) { end() },
		"the next node agent": func(t *testing.T, s *suspendable, end func()) {
			s.shim.sessions.Close()
			end()
			s.shim.Close()
			require.FileExists(t, s.shim.sessions.path("pod-2"), "the setup: left as it was")
			s.begin(t)
			assert.NoFileExists(t, s.shim.sessions.path("pod-2"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSuspendable(t, true)
			agent := openSession(t, s.listen(t, false), suiteAgent)
			runs := agent.start("k", "exec sleep 600", byItself).GetProcess()
			s.suspend(t)
			s.endSuspended(t)
			s.mode("Running")
			s.create(t, "pod-2", "pod-2")
			require.Empty(t, s.signalled(runs))
			openSession(t, s.listen(t, false), suitePerson).halt(ofComputer, rolePerson)
			between(t, s, func() { s.end(t, "pod-2") })

			require.Contains(t, s.suspends.sandbox().Annotations, workspaceapi.AnnotationSuspendSnapshot, "the setup: not taken off yet")
			s.create(t, "pod-3", "pod-3")
			at := s.listen(t, false)
			assert.Equal(t, rolePerson.String(), describeComputer(t, at).GetState().GetHaltedBy().String())
			assert.Equal(t, http.StatusConflict, callComputer(t, at, suiteAgent, http.MethodPost, "exec", `{"command":["echo","ran"]}`).StatusCode)
		})
	}
}

func TestWhetherAVMRunsIsAskedOnceForAllWhoWait(t *testing.T) {
	s := newServedComputer(t, true)
	s.shim.sessions.Close()
	s.shim.Close()
	// One whose own watch asks the runtime nothing meanwhile.
	shim, err := NewShim(s.state, Runtimes{testHandler: s.client}, testLog(), time.Hour)
	require.NoError(t, err)
	t.Cleanup(shim.Close)
	s.serve(t, shim, true)
	at := s.listen(t, false)
	describeComputer(t, at)
	s.rt.set(func() { s.rt.inspectErr = v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_FAILED, "micad begins") })
	s.shim.sessions.sleep("pod-1")
	var before int
	s.rt.set(func() { before = s.rt.inspected })
	for range 10 {
		s.shim.sessions.wakeLater("pod-1")
	}
	time.Sleep(1500 * time.Millisecond)
	s.rt.set(func() {
		assert.LessOrEqual(t, s.rt.inspected-before, 3, "one asks again each second")
		s.rt.inspectErr = nil
	})
	awake := func() bool {
		return describeComputer(t, at).GetState().GetPower() == computerv1alpha1.Power_POWER_RUNNING
	}
	require.Eventually(t, awake, sessionWait, 10*time.Millisecond)
	s.shim.sessions.sleep("pod-1")
	s.shim.sessions.wakeLater("pod-1")
	require.Eventually(t, awake, sessionWait, 10*time.Millisecond, "a later one is asked for again")
}

func TestANodeAgentServesBeforeItsRuntimeAnswers(t *testing.T) {
	t.Parallel()
	s := newServedComputer(t, true)
	agent := openSession(t, s.listen(t, false), suiteAgent)
	halted := agent.start("halted", "exec sleep 600", byItself).GetProcess()
	person := openSession(t, s.listen(t, false), suitePerson)
	names := []string{"pod-1"}
	for _, n := range []string{"2", "3", "4"} {
		startPodNamed(t, s.shim, "pod-"+n, "ctr-"+n, "ws-"+n, "uid-"+n)
		names = append(names, "pod-"+n)
	}
	require.Equal(t, http.StatusOK, callComputer(t, s.listen(t, false), suitePerson, http.MethodPost, "pause", "").StatusCode)
	person.halt(ofComputer, rolePerson)
	s.shim.sessions.Close()
	s.shim.Close()
	kept, err := os.ReadFile(s.shim.sessions.path("pod-1"))
	require.NoError(t, err)
	for _, name := range names {
		require.NoError(t, os.WriteFile(s.shim.sessions.path(name), kept, 0o600))
	}
	_, err = s.client.ResumeMachine(t.Context(), &v1alpha2.ResumeMachineRequest{MachineId: "pod-1"})
	require.NoError(t, err)
	shim, err := NewShim(s.state, Runtimes{testHandler: s.client}, testLog(), 10*time.Millisecond)
	require.NoError(t, err)
	t.Cleanup(shim.Close)
	answers := make(chan struct{})
	s.rt.set(func() { s.rt.inspectHold = answers })

	begun := time.Now()
	s.serve(t, shim, true)
	assert.Less(t, time.Since(begun), time.Second, "however many computers there are")
	at := s.listen(t, false)
	assert.Equal(t, http.StatusConflict, callComputer(t, at, suiteAgent, http.MethodPost, "exec", `{"command":["echo","ran"]}`).StatusCode, "the halt holds")
	assert.Less(t, time.Since(begun), sessionAskTimeout+5*time.Second)
	assert.Empty(t, s.signalled(halted), "the setup: the runtime did not answer")
	close(answers)
	require.Eventually(t, func() bool { return len(s.signalled(halted)) > 0 }, sessionWait, 10*time.Millisecond)
}

// A node agent that begins while its runtime does not answer takes up the halt once it does.
func TestAHaltIsTakenUpOnceTheRuntimeAnswers(t *testing.T) {
	s := newServedComputer(t, true)
	agent := openSession(t, s.listen(t, false), suiteAgent)
	halted := agent.start("halted", "exec sleep 600", byItself).GetProcess()
	require.Equal(t, http.StatusOK, callComputer(t, s.listen(t, false), suitePerson, http.MethodPost, "pause", "").StatusCode)
	agent.halt(ofComputer, roleAgent)
	s.shim.sessions.Close()
	s.shim.Close()
	_, err := s.client.ResumeMachine(context.Background(), &v1alpha2.ResumeMachineRequest{MachineId: "pod-1"})
	require.NoError(t, err)
	s.rt.set(func() { s.rt.inspectErr = v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_FAILED, "micad begins") })
	shim, err := NewShim(s.state, Runtimes{testHandler: s.client}, testLog(), 10*time.Millisecond)
	require.NoError(t, err)
	t.Cleanup(shim.Close)
	s.serve(t, shim, true)
	assert.Empty(t, s.signalled(halted))
	s.rt.set(func() { s.rt.inspectErr = nil })
	require.Eventually(t, func() bool { return len(s.signalled(halted)) > 0 }, sessionWait, 10*time.Millisecond)
}
