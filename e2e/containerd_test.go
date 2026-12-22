//go:build e2e_real

package e2e_test

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// The inputs of the containerd path, which `make test-e2e` builds or fetches.
const (
	envContainerd = "MICA_E2E_CONTAINERD"
	envCrictl     = "MICA_E2E_CRICTL"
	envShim       = "MICA_E2E_SHIM"
	envNodeAgent  = "MICA_E2E_MICA_NODE"
)

// handlers is the containerd runtime handler, and RuntimeClass, of each Driver (ADR 0118 item 3).
var handlers = map[string]string{"firecracker": "mica-light", "cloud-hypervisor": "mica-computer"}

// A Pod of the Driver's handler runs as a kubelet runs it on a cluster node: containerd's CRI
// plugin runs containerd-shim-mica-v2 under the drop-in the mica-node package ships, the shim
// forwards to mica-node, and mica-node runs the Pod as one VM on the real micad and its container in
// it (ADR 0193). Nothing arms the fencing deadline but mica-node. The Pod and its container are
// run, exec'd into, stopped and removed through crictl, and the VM is checked on micad.
func TestE2E_ContainerdRunsAPodsContainerThroughTheShimAndTheNodeAgent(t *testing.T) {
	n := startNode(t)
	handler := handlers[driver.driver]
	require.NotEmpty(t, handler, "the handler of Driver %s", driver.driver)
	program, err := entryProgram()
	require.NoError(t, err)
	image := n.registry.publish("pod", []string{"/bin/entry"}, layer(dir("bin"), executable("bin/entry", string(program))))
	imageRef := image.Repository + "@" + image.Digest

	require.Equal(t, v1alpha2.DeadlinePhase_DEADLINE_PHASE_NOT_ARMED, n.deadline(t).GetPhase(), "the deadline is not armed before mica-node runs")
	startNodeAgent(t, n, handler)
	assert.Equal(t, v1alpha2.DeadlinePhase_DEADLINE_PHASE_ARMED, n.deadline(t).GetPhase(), "mica-node armed the deadline before it served the shim")
	cri := startContainerd(t, n, handler, imageRef)

	cri.run(t, "pull", imageRef)
	podCgroup := makePodCgroup(t, n)
	uid := fmt.Sprintf("e2e-%d", time.Now().UnixNano())
	pod := cri.writeJSON(t, "pod.json", map[string]any{
		"metadata":      map[string]any{"name": "pod", "namespace": "e2e", "uid": uid, "attempt": 0},
		"log_directory": filepath.Join(cri.dir, "pod-logs"),
		"linux": map[string]any{
			"cgroup_parent": podCgroup,
			// The Pod's limits, which containerd writes into the sandbox's spec as its
			// io.kubernetes.cri.sandbox-cpu-* and sandbox-memory annotations.
			"resources": map[string]any{"cpu_period": 100000, "cpu_quota": 200000, "memory_limit_in_bytes": 512 << 20},
			// The Pod runs in the node's network namespace, as no CNI is configured here; the VM
			// is on the node's own network either way.
			"security_context": map[string]any{"namespace_options": map[string]any{"network": 2}},
		},
	})
	container := cri.writeJSON(t, "container.json", map[string]any{
		"metadata": map[string]any{"name": "main", "attempt": 0},
		"image":    map[string]any{"image": imageRef},
		"log_path": "main.log",
		"linux": map[string]any{"resources": map[string]any{
			"cpu_period": 100000, "cpu_quota": 100000, "memory_limit_in_bytes": 256 << 20,
		}},
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()

	// The Pod's sandbox is its VM, made and started at runp.
	podID := cri.run(t, "runp", "--runtime", handler, pod)
	vm, err := n.client.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: podID})
	require.NoError(t, err, "the Pod's VM is a Machine on micad")
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, vm.GetMachine().GetState())
	assert.Equal(t, uint32(2), vm.GetMachine().GetResources().GetCpuCount(), "the vCPUs of the Pod's CPU limit")
	assert.Equal(t, uint64(512<<20), vm.GetMachine().GetResources().GetMemoryBytes(), "the memory of the Pod's memory limit")

	ctrID := cri.run(t, "create", podID, container, pod)
	cri.run(t, "--timeout", startTimeout.String(), "start", ctrID)
	assert.Equal(t, "CONTAINER_RUNNING", cri.containerState(t, ctrID))
	// The entrypoint's line reaches containerd's log of the container through the shim's stdio.
	require.Eventually(t, func() bool {
		return strings.Contains(cri.run(t, "logs", ctrID), "hello from the entrypoint")
	}, time.Minute, time.Second, "the container's log")

	assert.Equal(t, "through containerd", cri.run(t, "exec", ctrID, "/bin/entry", "echo", "through", "containerd"))

	// A long output arrives whole and in order (#1386): its reader is a hash, so the test holds
	// none of it, and the time it took is logged as the path's throughput.
	const long = 300 << 20
	got, began := sha256.New(), time.Now()
	run := cri.execOutput(ctx, t, ctrID, "/bin/entry", "noise", strconv.Itoa(long))
	size, err := io.Copy(got, run.stdout)
	require.NoError(t, err)
	took := time.Since(began)
	run.wait(t)
	assert.Equal(t, int64(long), size)
	assert.Equal(t, noiseSum(t, long), hex.EncodeToString(got.Sum(nil)), "the SHA-256 of the output")
	t.Logf("%d MiB through crictl exec in %s, %.0f MiB/s", long>>20, took, float64(long>>20)/took.Seconds())

	// Input and output at once, each longer than what the guest keeps, whose reader comes after the
	// command has waited longer than one write of its input does: every byte goes in and comes out.
	const both = 40 << 20
	echoed := cri.execCommand(ctx, "exec", "-i", ctrID, "/bin/entry", "copy")
	echoed.cmd.Stdin = io.LimitReader(rand.NewChaCha8([32]byte{}), both)
	echoed.start(t)
	time.Sleep(8 * time.Second)
	back := sha256.New()
	size, err = io.Copy(back, echoed.stdout)
	require.NoError(t, err)
	echoed.wait(t)
	assert.Equal(t, int64(both), size)
	assert.Equal(t, noiseSum(t, both), hex.EncodeToString(back.Sum(nil)), "the SHA-256 of the input that came back")

	// A reader that leaves in the middle of an output leaves the container usable (#1380).
	early := cri.execOutput(ctx, t, ctrID, "/bin/entry", "noise", strconv.Itoa(long))
	_, err = io.CopyN(io.Discard, early.stdout, 1<<20)
	require.NoError(t, err)
	require.NoError(t, early.cmd.Process.Kill())
	_ = early.cmd.Wait()
	assert.Equal(t, "after a reader left", cri.run(t, "exec", ctrID, "/bin/entry", "echo", "after", "a", "reader", "left"))

	cri.run(t, "stop", "--timeout", "30", ctrID)
	assert.Equal(t, "CONTAINER_EXITED", cri.containerState(t, ctrID))
	cri.run(t, "rm", ctrID)
	cri.run(t, "stopp", podID)
	stopped, err := n.client.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: podID})
	if err == nil {
		assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_STOPPED, stopped.GetMachine().GetState(), "the Pod's stop ended its VM")
	} else {
		assert.Equal(t, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, v1alpha2.KindOf(err), "the Pod's stop ended its VM: %v", err)
	}
	cri.run(t, "rmp", podID)
	_, err = n.client.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: podID})
	assert.Equal(t, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, v1alpha2.KindOf(err), "the Pod's removal deleted its VM: %v", err)
}

// startTimeout bounds a StartContainer call: the entrypoint of a test image starts in well under a
// second, so a call past it is a hang, which fails the test with the logs printed instead of
// holding the run to go test's timeout.
const startTimeout = 120 * time.Second

// startNodeAgent runs the built mica-node with the node's micad as the handler's runtime, as the
// chart's DaemonSet does with no API server to reach, and returns once it serves the shim API.
func startNodeAgent(t *testing.T, n *node, handler string) *nodeAgent {
	t.Helper()
	dir := filepath.Join(n.work, "node-agent")
	require.NoError(t, os.Mkdir(dir, 0o700))
	a := runNodeAgent(t, n, handler, "mica-node.log")
	a.waitServing(t)
	shimConfig, err := json.Marshal(map[string]string{"runtimeHandler": handler, "socket": a.socket})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(n.work, handler+".json"), shimConfig, 0o600))
	return a
}

// nodeAgent is a running mica-node of the node.
type nodeAgent struct {
	cmd     *exec.Cmd
	exited  <-chan struct{}
	socket  string
	logFile string
}

// runNodeAgent starts mica-node on the node's node-agent directory, its output in logName, and
// returns without waiting for it to serve.
func runNodeAgent(t *testing.T, n *node, handler, logName string) *nodeAgent {
	t.Helper()
	dir := filepath.Join(n.work, "node-agent")
	socket := filepath.Join(dir, "shim.sock")
	cmd := exec.Command(os.Getenv(envNodeAgent),
		"--runtime", handler+"="+n.socket,
		"--shim-socket", socket,
		"--state", filepath.Join(dir, "state.json"),
	)
	// The node agent reaches no API server and names no node, as on a node it is not given one.
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "KUBERNETES_") || strings.HasPrefix(kv, "NODE_NAME=")
	})
	logFile, exited := startLogged(t, cmd, filepath.Join(n.work, logName))
	return &nodeAgent{cmd: cmd, exited: exited, socket: socket, logFile: logFile}
}

// waitServing returns once the node agent serves the shim API.
func (a *nodeAgent) waitServing(t *testing.T) {
	t.Helper()
	waitSocket(t, a.socket, a.cmd, a.logFile)
}

// crictlClient runs crictl against the test's containerd.
type crictlClient struct {
	dir    string
	config string
}

// startContainerd runs containerd with its CRI plugin and the handlers' drop-in of the mica-node
// package, rewritten only to name the built shim and the test's shim configuration, trusting the
// fixture registry, with imageRef as the Pods' sandbox image.
func startContainerd(t *testing.T, n *node, handler, imageRef string) *crictlClient {
	t.Helper()
	dir := filepath.Join(n.work, "containerd")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "conf.d"), 0o700))
	dropIn, err := os.ReadFile(filepath.Join("..", "packaging", "containerd", "20-mica.toml"))
	require.NoError(t, err)
	rewritten := strings.NewReplacer(
		"/usr/bin/containerd-shim-mica-v2", os.Getenv(envShim),
		"/usr/share/mica-node/shim/", n.work+"/",
	).Replace(string(dropIn))
	require.NotEqual(t, string(dropIn), rewritten, "the drop-in names the shim and its configuration where the test rewrites them")
	require.Contains(t, rewritten, `runtimes.`+handler+`]`, "the drop-in declares the handler %s", handler)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "conf.d", "20-mica.toml"), []byte(rewritten), 0o600))

	certs := filepath.Join(dir, "certs.d", n.registry.host)
	require.NoError(t, os.MkdirAll(certs, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(certs, "hosts.toml"), fmt.Appendf(nil,
		"server = %q\n\n[host.%q]\n  capabilities = [\"pull\", \"resolve\"]\n  ca = %q\n",
		"https://"+n.registry.host, "https://"+n.registry.host, n.registry.caFile), 0o600))

	socket := filepath.Join(dir, "containerd.sock")
	config := fmt.Sprintf(`version = 3
root = %[1]q
state = %[2]q
imports = [%[3]q]

[grpc]
  address = %[4]q

[ttrpc]
  address = %[5]q

[plugins."io.containerd.cri.v1.images".registry]
  config_path = %[6]q

[plugins."io.containerd.cri.v1.images".pinned_images]
  sandbox = %[7]q

[plugins."io.containerd.grpc.v1.cri"]
  stream_server_address = "127.0.0.1"
  stream_server_port = "0"

[plugins."io.containerd.nri.v1.nri"]
  disable = true
`, filepath.Join(dir, "root"), filepath.Join(dir, "state"), filepath.Join(dir, "conf.d", "*.toml"),
		socket, socket+".ttrpc", filepath.Join(dir, "certs.d"), imageRef)
	configFile := filepath.Join(dir, "config.toml")
	require.NoError(t, os.WriteFile(configFile, []byte(config), 0o600))

	cmd := exec.Command(os.Getenv(envContainerd), "--config", configFile, "--log-level", "debug")
	cmd.Env = append(os.Environ(), "PATH="+filepath.Dir(os.Getenv(envShim))+":"+os.Getenv("PATH"))
	// Run after containerd has ended: a shim outlives containerd by design, and what a Pod left
	// mounted stays until it is unmounted.
	t.Cleanup(func() {
		killProcessesOf(t, os.Getenv(envShim))
		unmountUnder(t, dir)
	})
	logFile, _ := startLogged(t, cmd, filepath.Join(n.work, "containerd.log"))
	waitSocket(t, socket, cmd, logFile)
	crictlConfig := filepath.Join(dir, "crictl.yaml")
	require.NoError(t, os.WriteFile(crictlConfig, fmt.Appendf(nil, "runtime-endpoint: unix://%s\nimage-endpoint: unix://%s\ntimeout: 600\n", socket, socket), 0o600))
	return &crictlClient{dir: dir, config: crictlConfig}
}

// killProcessesOf kills every process whose executable is the file at path.
func killProcessesOf(t *testing.T, path string) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Logf("list processes: %v", err)
		return
	}
	for _, e := range entries {
		pid := 0
		if _, err := fmt.Sscanf(e.Name(), "%d", &pid); err != nil {
			continue
		}
		if exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid)); err == nil && exe == path {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

// run runs crictl with the arguments and returns its standard output, trimmed, failing the test
// with both outputs when it fails.
func (c *crictlClient) run(t *testing.T, args ...string) string {
	t.Helper()
	var stdout, stderr strings.Builder
	cmd := exec.Command(os.Getenv(envCrictl), append([]string{"--config", c.config}, args...)...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	require.NoError(t, err, "crictl %s:\n%s%s", strings.Join(args, " "), stdout.String(), stderr.String())
	return strings.TrimSpace(stdout.String())
}

// runningExec is a crictl exec whose standard output the test reads itself.
type runningExec struct {
	cmd    *exec.Cmd
	stdout io.Reader
	stderr *strings.Builder
}

// execOutput starts a command in the container and leaves its output to the test.
func (c *crictlClient) execOutput(ctx context.Context, t *testing.T, id string, command ...string) *runningExec {
	t.Helper()
	r := c.execCommand(ctx, append([]string{"exec", id}, command...)...)
	r.start(t)
	return r
}

// execCommand is a crictl exec, not started yet.
func (c *crictlClient) execCommand(ctx context.Context, args ...string) *runningExec {
	r := &runningExec{cmd: exec.CommandContext(ctx, os.Getenv(envCrictl), append([]string{"--config", c.config}, args...)...), stderr: &strings.Builder{}}
	r.cmd.Stderr = r.stderr
	return r
}

func (r *runningExec) start(t *testing.T) {
	t.Helper()
	stdout, err := r.cmd.StdoutPipe()
	require.NoError(t, err)
	r.stdout = stdout
	require.NoError(t, r.cmd.Start())
	t.Cleanup(func() { _ = r.cmd.Process.Kill() })
}

// wait waits for the exec once its output was read to its end, and fails the test when it failed.
func (r *runningExec) wait(t *testing.T) {
	t.Helper()
	require.NoError(t, r.cmd.Wait(), "crictl exec: %s", r.stderr)
}

// noiseSum is the SHA-256 of what "noise" of testdata/entry prints for size.
func noiseSum(t *testing.T, size int64) string {
	t.Helper()
	sum := sha256.New()
	_, err := io.CopyN(sum, rand.NewChaCha8([32]byte{}), size)
	require.NoError(t, err)
	return hex.EncodeToString(sum.Sum(nil))
}

func (c *crictlClient) writeJSON(t *testing.T, name string, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	path := filepath.Join(c.dir, name)
	require.NoError(t, os.WriteFile(path, raw, 0o600))
	return path
}

// containerState is the CRI state containerd reports for the container.
func (c *crictlClient) containerState(t *testing.T, id string) string {
	t.Helper()
	var inspected struct {
		Status struct {
			State string `json:"state"`
		} `json:"status"`
	}
	require.NoError(t, json.Unmarshal([]byte(c.run(t, "inspect", "--output", "json", id)), &inspected))
	return inspected.Status.State
}

// makePodCgroup makes the Pod's cgroup as the kubelet makes one under the cgroupfs driver, and
// removes it once what ran in it is gone.
func makePodCgroup(t *testing.T, n *node) string {
	t.Helper()
	parent := "/" + filepath.Base(n.work) + "-pods"
	require.NoError(t, os.Mkdir("/sys/fs/cgroup"+parent, 0o755))
	// The kubelet enables the controllers of the Pod's ancestors, and none of the Pod's own.
	require.NoError(t, os.WriteFile("/sys/fs/cgroup"+parent+"/cgroup.subtree_control", []byte("+cpu +memory +pids"), 0o644))
	pod := parent + "/pod-e2e"
	require.NoError(t, os.Mkdir("/sys/fs/cgroup"+pod, 0o755))
	t.Cleanup(func() {
		for _, dir := range []string{pod, parent} {
			if err := os.Remove("/sys/fs/cgroup" + dir); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Logf("remove cgroup %s: %v", dir, err)
			}
		}
	})
	return pod
}

// startLogged starts cmd with its output in a file of the node's directory, printed when the test
// fails, and ends it at cleanup. It answers the file and a channel closed once cmd has exited.
func startLogged(t *testing.T, cmd *exec.Cmd, path string) (string, <-chan struct{}) {
	t.Helper()
	logFile, err := os.Create(path)
	require.NoError(t, err)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	require.NoError(t, cmd.Start())
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(30 * time.Second):
			_ = cmd.Process.Kill()
			<-exited
		}
		_ = logFile.Close()
		if t.Failed() {
			if out, err := os.ReadFile(path); err == nil {
				t.Logf("%s:\n%s", filepath.Base(path), out)
			}
		}
	})
	return path, exited
}

// waitSocket returns once the socket accepts a connection, and fails if the process exits first.
func waitSocket(t *testing.T, socket string, cmd *exec.Cmd, logFile string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if conn, err := net.Dial("unix", socket); err == nil {
			_ = conn.Close()
			return
		}
		if cmd.ProcessState != nil || syscall.Kill(cmd.Process.Pid, 0) != nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	out, _ := os.ReadFile(logFile)
	t.Fatalf("%s does not serve %s:\n%s", filepath.Base(cmd.Path), socket, out)
}

// unmountUnder unmounts what containerd left mounted under dir, deepest first, so that the node's
// directory can be removed after a test that failed before containerd removed its Pods.
func unmountUnder(t *testing.T, dir string) {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		t.Logf("read mounts: %v", err)
		return
	}
	defer f.Close()
	var points []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) > 4 && strings.HasPrefix(fields[4], dir+"/") {
			points = append(points, fields[4])
		}
	}
	slices.SortFunc(points, func(a, b string) int { return len(b) - len(a) })
	for _, p := range points {
		if err := syscall.Unmount(p, syscall.MNT_DETACH); err != nil {
			t.Logf("unmount %s: %v", p, err)
		}
	}
}
