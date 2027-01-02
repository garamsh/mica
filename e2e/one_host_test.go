//go:build e2e_real

package e2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/computerapi/wire"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// oneHost is a running mica-host whose only micad is the node's, and a client of its
// administration socket.
type oneHost struct {
	n   *node
	dir string
	// clients is where the client sockets are served.
	clients string
	starts  int
	cmd     *exec.Cmd
	exited  <-chan struct{}
	client  *http.Client
}

// oneHostRuntime is the runtimeClassName that names the node's micad.
const oneHostRuntime = "mica-computer"

// oneHostNamespace is that of every Sandbox of these tests.
const oneHostNamespace = "e2e"

func startOneHost(t *testing.T, n *node) *oneHost {
	t.Helper()
	h := &oneHost{n: n, dir: filepath.Join(n.work, "one-host")}
	require.NoError(t, os.Mkdir(h.dir, 0o700))
	// A socket's path is short.
	var err error
	h.clients, err = os.MkdirTemp("", "clients")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(h.clients) })
	config, err := json.Marshal(map[string]any{
		"socket":     map[string]any{"path": h.socket()},
		"socket_dir": h.clients,
		"state_dir":  filepath.Join(h.dir, "state"),
		"runtimes":   map[string]any{oneHostRuntime: n.socket},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(h.dir, "host.json"), config, 0o600))
	h.client = &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", h.socket())
		},
	}}
	h.start(t)
	return h
}

func (h *oneHost) socket() string { return filepath.Join(h.dir, "host.sock") }

func (h *oneHost) start(t *testing.T) {
	t.Helper()
	h.starts++
	h.cmd = exec.Command(os.Getenv(envHost), "--config", filepath.Join(h.dir, "host.json"))
	var logFile string
	logFile, h.exited = startLogged(t, h.cmd, filepath.Join(h.n.work, fmt.Sprintf("mica-host-%d.log", h.starts)))
	waitSocket(t, h.socket(), h.cmd, logFile)
}

// kill ends mica-host as a crash does.
func (h *oneHost) kill(t *testing.T) {
	t.Helper()
	require.NoError(t, h.cmd.Process.Kill())
	<-h.exited
}

// hostSandbox is what the tests read of a Sandbox.
type hostSandbox struct {
	Metadata struct {
		UID string `json:"uid"`
	} `json:"metadata"`
	Status struct {
		Conditions []struct{ Type, Status, Reason, Message string } `json:"conditions"`
	} `json:"status"`
}

// appender publishes an image and answers a Sandbox of it, with extra in its Pod's spec, whose
// entrypoint appends a line to /started and waits.
func (h *oneHost) appender(t *testing.T) func(extra map[string]any) map[string]any {
	t.Helper()
	program, err := entryProgram()
	require.NoError(t, err)
	image := h.n.registry.publish("computer", []string{"/bin/entry"}, layer(dir("bin"), executable("bin/entry", string(program))))
	return func(extra map[string]any) map[string]any {
		spec := map[string]any{
			"runtimeClassName": oneHostRuntime,
			"containers": []any{map[string]any{
				"name": "computer", "image": image.Repository + "@" + image.Digest, "args": []any{"append-wait", "/started", "once"},
				"resources": map[string]any{"limits": map[string]any{"cpu": "1", "memory": "256Mi"}},
			}},
		}
		maps.Copy(spec, extra)
		return map[string]any{
			"apiVersion": "agents.x-k8s.io/v1beta1", "kind": "Sandbox",
			"spec": map[string]any{"podTemplate": map[string]any{"spec": spec}},
		}
	}
}

func (h *oneHost) call(t *testing.T, ctx context.Context, method, name string, body any) (int, hostSandbox) {
	t.Helper()
	var sandbox hostSandbox
	return h.ask(t, ctx, method, "namespaces/"+oneHostNamespace+"/sandboxes/"+name, body, &sandbox), sandbox
}

// ask makes a call on the administration socket, and reads what is no refusal into answer.
func (h *oneHost) ask(t *testing.T, ctx context.Context, method, path string, body, answer any) int {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(ctx, method, "http://mica/v1alpha1/"+path, strings.NewReader(string(raw)))
	require.NoError(t, err)
	resp, err := h.client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	said, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	if resp.StatusCode >= http.StatusBadRequest {
		t.Logf("%s %s: %d %s", method, path, resp.StatusCode, said)
		return resp.StatusCode
	}
	require.NoError(t, json.Unmarshal(said, answer), "%s %s: %d %s", method, path, resp.StatusCode, said)
	return resp.StatusCode
}

// waitReady waits until the Sandbox is ready and its container has started as many times as the
// file that its entrypoint appends to says, and answers the Sandbox's uid.
func (h *oneHost) waitReady(t *testing.T, ctx context.Context, name string, starts int) string {
	t.Helper()
	deadline := time.Now().Add(4 * time.Minute)
	for look := 0; ; look++ {
		code, sandbox := h.call(t, ctx, http.MethodGet, name, nil)
		require.Equal(t, http.StatusOK, code)
		at := "no condition"
		for _, condition := range sandbox.Status.Conditions {
			if condition.Type != "Ready" {
				continue
			}
			at = condition.Status + " " + condition.Message
			if condition.Status != "True" {
				continue
			}
			lines, err := h.started(ctx, sandbox.Metadata.UID)
			if err == nil && lines == starts {
				return sandbox.Metadata.UID
			}
			at = fmt.Sprintf("True, started %d time(s), %v", lines, err)
		}
		require.True(t, time.Now().Before(deadline), "the Sandbox %s does not run as it says: %s", name, at)
		time.Sleep(500 * time.Millisecond)
	}
}

// started answers how many lines the running container's entrypoint left in /started, on the disk of
// its VM.
func (h *oneHost) started(ctx context.Context, uid string) (int, error) {
	machine, err := h.machineOf(ctx, uid)
	if err != nil {
		return 0, err
	}
	vm, err := h.n.client.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: machine})
	if err != nil {
		return 0, err
	}
	for _, container := range vm.GetMachine().GetContainers() {
		if container.GetState() != v1alpha2.ContainerState_CONTAINER_STATE_RUNNING {
			continue
		}
		out, _, err := h.n.inContainer(ctx, machine, container.GetName(), "cat", "/started")
		return strings.Count(out, "\n"), err
	}
	return 0, fmt.Errorf("no container of %d runs", len(vm.GetMachine().GetContainers()))
}

// machineOf answers the Machine of the Sandbox of uid, which has another id after each wake from the
// disk.
func (h *oneHost) machineOf(ctx context.Context, uid string) (string, error) {
	held, err := h.n.client.ListMachines(ctx, &v1alpha2.ListMachinesRequest{})
	if err != nil {
		return "", err
	}
	for _, machine := range held.GetMachines() {
		if strings.HasPrefix(machine.GetId(), uid) {
			return machine.GetId(), nil
		}
	}
	return "", fmt.Errorf("no Machine of %s in %d", uid, len(held.GetMachines()))
}

// vms answers the ids of every Machine of the node.
func (h *oneHost) vms(t *testing.T, ctx context.Context) []string {
	t.Helper()
	held, err := h.n.client.ListMachines(ctx, &v1alpha2.ListMachinesRequest{})
	require.NoError(t, err)
	ids := []string{}
	for _, machine := range held.GetMachines() {
		ids = append(ids, machine.GetId())
	}
	return ids
}

// A host with no Kubernetes runs the computer of a Sandbox that is put on mica-host's administration
// socket (ADR 0265). The computer runs on while mica-host is killed, and is taken up by the next. One whose
// VM ends starts again on its disk, mica-host there or not. A deleted one leaves no VM, disk or
// Sandbox behind, though mica-host is killed in between.
func TestE2E_OneHostRunsTheComputerOfASandboxWithoutKubernetes(t *testing.T) {
	n := startNode(t)
	h := startOneHost(t, n)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Minute)
	defer cancel()
	sandbox := h.appender(t)

	// What one host cannot serve is refused before anything is made.
	code, _ := h.call(t, ctx, http.MethodPut, "refused", sandbox(map[string]any{"serviceAccountName": "robot"}))
	require.Equal(t, http.StatusUnprocessableEntity, code)
	require.Empty(t, h.vms(t, ctx))

	code, made := h.call(t, ctx, http.MethodPut, "ws", sandbox(nil))
	require.Equal(t, http.StatusCreated, code)
	id := h.waitReady(t, ctx, "ws", 1)
	require.Equal(t, made.Metadata.UID, id)
	require.Equal(t, []string{id}, h.vms(t, ctx))

	vmm := n.vmmPIDs(t, id)
	require.NotEmpty(t, vmm)
	h.kill(t)
	h.start(t)
	require.Equal(t, id, h.waitReady(t, ctx, "ws", 1))
	assert.Equal(t, vmm, n.vmmPIDs(t, id), "the VM runs on without mica-host")

	end := func() {
		for _, pid := range n.vmmPIDs(t, id) {
			number, err := strconv.Atoi(pid)
			require.NoError(t, err)
			require.NoError(t, syscall.Kill(number, syscall.SIGKILL))
		}
	}
	end()
	h.waitReady(t, ctx, "ws", 2)
	h.kill(t)
	end()
	h.start(t)
	h.waitReady(t, ctx, "ws", 3)
	require.Equal(t, []string{id}, h.vms(t, ctx), "its VM starts again, and no other is made")

	require.NotEmpty(t, n.entries(t, "disks"))
	code, _ = h.call(t, ctx, http.MethodDelete, "ws", nil)
	require.Equal(t, http.StatusAccepted, code)
	h.kill(t)
	h.start(t)
	deadline := time.Now().Add(2 * time.Minute)
	for {
		if code, _ = h.call(t, ctx, http.MethodGet, "ws", nil); code == http.StatusNotFound {
			break
		}
		require.True(t, time.Now().Before(deadline), "the deleted Sandbox is still there")
		time.Sleep(200 * time.Millisecond)
	}
	assert.Empty(t, h.vms(t, ctx))
	assert.Empty(t, n.entries(t, "disks"), "its disk is gone with it")
}

// A Suspended Sandbox's computer sleeps on the disk of one host: its memory is given back, and neither a
// call nor a mica-host started again wakes it. Once the Sandbox is to run, what ran in it goes on, and
// nothing of the sleep is left.
func TestE2E_OneHostSuspendsAComputerUntilItIsToRun(t *testing.T) {
	n := startNode(t)
	h := startOneHost(t, n)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Minute)
	defer cancel()
	sandbox := h.appender(t)(nil)
	as := func(mode string) map[string]any {
		changed := maps.Clone(sandbox)
		changed["spec"] = maps.Clone(sandbox["spec"].(map[string]any))
		changed["spec"].(map[string]any)["operatingMode"] = mode
		return changed
	}
	code, made := h.call(t, ctx, http.MethodPut, "ws", sandbox)
	require.Equal(t, http.StatusCreated, code)
	id := made.Metadata.UID
	h.waitReady(t, ctx, "ws", 1)
	var opened clientSocket
	require.Less(t, h.ask(t, ctx, http.MethodPut, "sockets/one", clientSocket{Name: "one", Computers: []socketComputer{{oneHostNamespace, "ws"}}}, &opened), http.StatusBadRequest)
	wake := func() int {
		transport := wire.Endpoint{Socket: opened.Path}.Transport()
		defer transport.CloseIdleConnections()
		resp, err := (&http.Client{Transport: transport, Timeout: time.Minute}).Post("http://computer/v1/namespaces/"+oneHostNamespace+"/sandboxes/ws/wake", "", nil)
		require.NoError(t, err)
		defer resp.Body.Close()
		said, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		t.Logf("wake: %d %s", resp.StatusCode, said)
		return resp.StatusCode
	}

	for _, restarted := range []bool{false, true} {
		code, _ = h.call(t, ctx, http.MethodPut, "ws", as("Suspended"))
		require.Equal(t, http.StatusOK, code)
		h.waitCondition(t, ctx, "ws", "Suspended")
		require.Empty(t, h.vms(t, ctx), "its memory is given back")
		if restarted {
			h.kill(t)
			h.start(t)
		}
		require.Equal(t, http.StatusConflict, wake(), "no call wakes it")
		require.Empty(t, h.vms(t, ctx))

		code, _ = h.call(t, ctx, http.MethodPut, "ws", as("Running"))
		require.Equal(t, http.StatusOK, code)
		require.Equal(t, id, h.waitReady(t, ctx, "ws", 1), "its entrypoint runs on, and is not started again")
		require.Equal(t, http.StatusOK, wake())
	}

	require.Eventually(t, func() bool { return len(n.listedSnapshots(t, ctx)) == 0 }, time.Minute, time.Second, "the snapshots of its sleeps are deleted")
	code, _ = h.call(t, ctx, http.MethodPut, "ws", as("Suspended"))
	require.Equal(t, http.StatusOK, code)
	h.waitCondition(t, ctx, "ws", "Suspended")
	code, _ = h.call(t, ctx, http.MethodDelete, "ws", nil)
	require.Equal(t, http.StatusAccepted, code)
	require.Eventually(t, func() bool {
		code, _ := h.call(t, ctx, http.MethodGet, "ws", nil)
		return code == http.StatusNotFound
	}, 2*time.Minute, 200*time.Millisecond, "the deleted Sandbox is still there")
	assert.Empty(t, h.vms(t, ctx))
	assert.Empty(t, n.listedSnapshots(t, ctx))
	assert.Empty(t, n.entries(t, "disks"))
}
