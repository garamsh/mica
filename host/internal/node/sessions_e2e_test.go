//go:build e2e_real

package node

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/computerapi/wire"
	"github.com/garamsh/mica/lib/runtimeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
)

var realComputers atomic.Uint32

// newRealComputer is newServedComputer with a Pod of its own on a micad that runs. The end-to-end test of
// e2e/ names the micad and an image with a shell.
func newRealComputer(t *testing.T) *servedComputer {
	t.Helper()
	socket, image := os.Getenv("MICA_E2E_SOCKET"), os.Getenv("MICA_E2E_IMAGE")
	require.NotEmpty(t, socket, "the end-to-end test of e2e/ runs this one")
	require.NotEmpty(t, image, "the end-to-end test of e2e/ runs this one")
	conn, err := runtimeapi.Dial(t.Context(), socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	s := &servedComputer{policy: &suitePolicy{}, state: filepath.Join(t.TempDir(), "state.json"), client: v1alpha2.NewRuntimeServiceClient(conn)}
	shim, err := NewShim(s.state, Runtimes{testHandler: s.client}, testLog(), 10*time.Millisecond)
	require.NoError(t, err)

	pod := fmt.Sprintf("computer-%d", realComputers.Add(1))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if _, err := s.client.StopMachine(ctx, &v1alpha2.StopMachineRequest{MachineId: pod, GracePeriod: durationpb.New(0)}); err != nil {
			t.Logf("stop the VM %s: %v", pod, err)
		}
		_, err := s.client.DeleteMachine(ctx, &v1alpha2.DeleteMachineRequest{MachineId: pod})
		if err != nil {
			t.Logf("delete the VM %s: %v", pod, err)
		}
	})
	t.Cleanup(shim.Close)
	spec := []byte(`{"process":{"args":["sleep","infinity"],"env":["PATH=/bin"],"cwd":"/","user":{"uid":0,"gid":0}},"annotations":{` +
		`"io.kubernetes.cri.image-name":"` + image + `","io.kubernetes.cri.container-name":"ws",` +
		`"io.kubernetes.cri.sandbox-namespace":"team-a","io.kubernetes.cri.sandbox-name":"ws-1","io.kubernetes.cri.sandbox-uid":"uid-1"}}`)
	kinds := map[string]v1alpha1.ContainerKind{pod: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, pod + "-ws": v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER}
	for _, id := range []string{pod, pod + "-ws"} {
		_, err := shim.Create(t.Context(), &v1alpha1.CreateRequest{ContainerId: id, SandboxId: pod, Kind: kinds[id], Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: spec})
		require.NoError(t, err)
		_, err = shim.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: id})
		require.NoError(t, err)
	}
	s.serve(t, shim, true)
	return s
}

// TestRealVM_SessionsPassTheComputerContract and the test after it are run by
// TestE2E_TheNodeAgentServesTheSessionsOfARealGuest of e2e/.
func TestRealVM_SessionsPassTheComputerContract(t *testing.T) {
	for name, onSocket := range map[string]bool{"unix": true, "websocket": false} {
		t.Run(name, func(t *testing.T) { checkSessions(t, onSocket, newRealComputer) })
	}
}

func TestRealVM_SessionsGoOnOverARestartOfTheNodeAgent(t *testing.T) {
	s := newRealComputer(t)
	checkRestart(t, s.listen(t, true), func() wire.Endpoint {
		s.restart(t)
		return s.listen(t, true)
	})
}
