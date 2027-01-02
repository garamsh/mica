//go:build e2e_real

package node

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/garamsh/mica/lib/computerapi/computer/v1beta1/computertest"
	"github.com/garamsh/mica/lib/computerapi/wire"
	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
	"github.com/garamsh/mica/lib/workspaceapi"
)

var realComputers atomic.Uint32

// newRealComputer is newServedComputer with a Pod of its own on a micad that runs. The end-to-end test of
// e2e/ names the micad and an image with a shell.
func newRealComputer(t *testing.T) *servedComputer {
	t.Helper()
	socket, image := os.Getenv("MICA_E2E_SOCKET"), os.Getenv("MICA_E2E_IMAGE")
	require.NotEmpty(t, socket, "the end-to-end test of e2e/ runs this one")
	require.NotEmpty(t, image, "the end-to-end test of e2e/ runs this one")
	s, shim := newRealShim(t, socket)
	startRealPod(t, s.client, shim, image)
	t.Cleanup(shim.Close)
	s.serve(t, shim, true)
	return s
}

// newRealShim answers a Shim of the micad at socket, which nothing serves yet. The caller closes it, before
// its Pods end.
func newRealShim(t *testing.T, socket string) (*servedComputer, *Shim) {
	t.Helper()
	conn, err := runtimeapi.Dial(t.Context(), socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	s := &servedComputer{policy: &suitePolicy{}, state: filepath.Join(t.TempDir(), "state.json"), client: v1alpha2.NewRuntimeServiceClient(conn)}
	shim, err := NewShim(s.state, Runtimes{testHandler: s.client}, testLog(), 10*time.Millisecond)
	require.NoError(t, err)
	return s, shim
}

// startRealPod starts a Pod of testSandbox on a VM of its own, and answers its id.
func startRealPod(t *testing.T, client v1alpha2.RuntimeServiceClient, shim *Shim, image string) string {
	t.Helper()
	pod := fmt.Sprintf("computer-%d", realComputers.Add(1))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		// A sleep on the node's disk gives the VM another Machine.
		machines, err := client.ListMachines(ctx, &v1alpha2.ListMachinesRequest{})
		if err != nil {
			t.Logf("list the VMs of %s: %v", pod, err)
			return
		}
		for _, m := range machines.GetMachines() {
			if id := m.GetId(); id != pod && !strings.HasPrefix(id, pod+"-r") {
				continue
			}
			if err := endMachine(ctx, client, m.GetId()); err != nil {
				t.Logf("end the VM %s: %v", m.GetId(), err)
			}
		}
	})
	// The path is the one images have: a plugin's services start with the container's environment, and theirs
	// are in /usr/local/bin. The capabilities are those that containerd gives a container that asks for none.
	const capabilities = `["CAP_CHOWN","CAP_DAC_OVERRIDE","CAP_FSETID","CAP_FOWNER","CAP_MKNOD","CAP_NET_RAW","CAP_SETGID",` +
		`"CAP_SETUID","CAP_SETFCAP","CAP_SETPCAP","CAP_NET_BIND_SERVICE","CAP_SYS_CHROOT","CAP_KILL","CAP_AUDIT_WRITE"]`
	spec := []byte(`{"process":{"args":["sleep","infinity"],"env":["PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"],"cwd":"/","user":{"uid":0,"gid":0},` +
		`"capabilities":{"bounding":` + capabilities + `,"effective":` + capabilities + `,"permitted":` + capabilities + `}},"annotations":{` +
		`"io.kubernetes.cri.image-name":"` + image + `","io.kubernetes.cri.container-name":"ws",` +
		`"io.kubernetes.cri.sandbox-namespace":"team-a","io.kubernetes.cri.sandbox-name":"ws-1","io.kubernetes.cri.sandbox-uid":"uid-1"}}`)
	kinds := map[string]v1alpha1.ContainerKind{pod: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, pod + "-ws": v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER}
	for _, id := range []string{pod, pod + "-ws"} {
		_, err := shim.Create(t.Context(), &v1alpha1.CreateRequest{ContainerId: id, SandboxId: pod, Kind: kinds[id], Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: spec})
		require.NoError(t, err)
		_, err = shim.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: id})
		require.NoError(t, err)
	}
	return pod
}

// TestRealVM_SessionsPassTheComputerContract and the tests after it are run by
// TestE2E_TheNodeAgentServesTheSessionsOfARealGuest of e2e/.
func TestRealVM_SessionsPassTheComputerContract(t *testing.T) {
	t.Run("unix", func(t *testing.T) { checkSessions(t, onSocket, suiteOf(true, newRealComputer)) })
	t.Run("websocket", func(t *testing.T) { checkSessions(t, computertest.Config{}, suiteOf(false, newRealComputer)) })
}

func TestRealVM_SessionsGoOnOverARestartOfTheNodeAgent(t *testing.T) {
	s := newRealComputer(t)
	checkRestart(t, s.listen(t, true), func() wire.Endpoint {
		s.restart(t)
		return s.listen(t, true)
	})
}

// checkRealSleep checks that what a halt ended while the VM slept ends as it wakes, and that the other
// processes go on. sleep and wake put the VM to sleep and wake it.
func checkRealSleep(t *testing.T, s *servedComputer, sleep, wake func()) {
	at := s.listen(t, true)
	person := asPerson(openSession(t, at, suitePerson))
	goesOn := person.start("goes-on", countsLines, byItself).GetProcess()
	m := person.media()
	m.read(goesOn, 0)
	m.input(goesOn, 0, "one\n", false)
	m.prints("began\ngot one\n")
	agent := openSession(t, at, suiteAgent)
	agent.start("halted", "echo began; exec sleep 600", byItself)

	sleep()
	person.halt(ofComputer, rolePerson)
	wake()

	at = s.listen(t, true)
	require.Equal(t, rolePerson.String(), describeComputer(t, at).GetState().GetHaltedBy().String())
	agent = openSession(t, at, suiteAgent)
	require.Nil(t, agent.acquire().GetRefusal())
	require.Eventually(t, func() bool { return agent.endOf("halted").GetSignal() == int32(sigTerm) }, sessionWait, 100*time.Millisecond)
	person = asPerson(openSession(t, at, suitePerson))
	again := person.start("goes-on", countsLines, byItself)
	require.Equal(t, goesOn, again.GetProcess())
	require.EqualValues(t, len("one\n"), again.GetInputTaken())
	m = person.media()
	m.read(goesOn, 0)
	m.input(goesOn, 4, "two\n", true)
	m.prints("began\ngot one\ngot two\nover\n")
}

func TestRealVM_SessionsGoOnOverASleepOnTheNodesDisk(t *testing.T) {
	s := newRealComputer(t)
	at := s.listen(t, true)
	var key string
	for k := range s.shim.running() {
		key = k
	}
	checkRealSleep(t, s, func() {
		require.Equal(t, http.StatusOK, callComputer(t, at, suitePerson, http.MethodPost, "pause", "").StatusCode)
		_, err := s.shim.sleepToDisk(t.Context(), key, "test")
		require.NoError(t, err)
	}, func() {
		require.Equal(t, http.StatusOK, callComputer(t, at, suitePerson, http.MethodPost, "wake", "").StatusCode)
	})
}

func TestRealVM_SessionsGoOnOverASuspend(t *testing.T) {
	s := newRealComputer(t)
	api := &fakeSuspendAPI{fakeSandboxes: &fakeSandboxes{objects: map[nodeapi.Sandbox]*SandboxObject{
		ws1: {UID: "sb-uid", ResourceVersion: "1", Annotations: map[string]string{}, OperatingMode: "Running"},
	}}}
	suspender := NewSuspender(s.shim, api, nil, testNode, 0, 0, testLog())
	var pod string
	for k := range s.shim.running() {
		pod = k
	}
	end := func(id string) {
		// The container may have ended by the signal before.
		if _, err := s.shim.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: id, Signal: uint32(sigKill)}); status.Code(err) != codes.NotFound {
			require.NoError(t, err)
		}
		_, err := s.shim.Wait(t.Context(), &v1alpha1.WaitRequest{ContainerId: id})
		require.NoError(t, err)
		_, err = s.shim.Delete(t.Context(), &v1alpha1.DeleteRequest{ContainerId: id})
		require.NoError(t, err)
	}
	checkRealSleep(t, s, func() {
		api.objects[ws1].OperatingMode = workspaceapi.OperatingModeSuspended
		_, err := s.shim.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: pod + "-ws", Signal: uint32(sigTerm)})
		require.NoError(t, err)
	}, func() {
		end(pod + "-ws")
		end(pod)
		api.objects[ws1].OperatingMode = "Running"
		next := startRealPod(t, s.client, s.shim, os.Getenv("MICA_E2E_IMAGE"))
		require.True(t, record(t, s.shim, next).FromSuspend, "the VM is restored, not booted")
		suspender.pass(t.Context())
	})
}
