package node

import (
	"bufio"
	"context"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

func TestParseWakePorts(t *testing.T) {
	ports, err := parseWakePorts("30080:8080, 30443:8443", DefaultWakePorts)
	require.NoError(t, err, "control: well-formed pairs are taken")
	assert.Equal(t, []wakePort{{30080, 8080}, {30443, 8443}}, ports)

	for _, bad := range []string{"30080", "30080:", ":8080", "0:8080", "30080:70000", "a:b", "30080:8080,"} {
		_, err := parseWakePorts(bad, anyPort)
		assert.Error(t, err, bad)
	}
}

// anyPort lets a test serve the free port the system gave it.
var anyPort = PortRange{First: 1, Last: 65535}

func TestParseWakePortsTakesTheNodePortsOfTheRangeAlone(t *testing.T) {
	ports, err := parseWakePorts("30000:80,32767:81", DefaultWakePorts)
	require.NoError(t, err, "both ends are of the range")
	assert.Len(t, ports, 2)

	for _, value := range []string{"29999:80", "32768:80", "30000:80,8080:81"} {
		ports, err := parseWakePorts(value, DefaultWakePorts)
		assert.ErrorContains(t, err, "30000-32767", value)
		assert.Empty(t, ports, value)
	}
}

func TestParsePortRange(t *testing.T) {
	r, err := ParsePortRange("20000-20010")
	require.NoError(t, err)
	assert.Equal(t, PortRange{First: 20000, Last: 20010}, r)

	for _, bad := range []string{"", "30000", "30001-30000", "0-10", "1-65536", "a-b", "1-2-3"} {
		_, err := ParsePortRange(bad)
		assert.Error(t, err, bad)
	}
}

// echoGuest serves, on a loopback port standing in for the VM's guest port,
// one line back to each connection; it answers the port.
func echoGuest(t *testing.T) int {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = lis.Close() })
	go func() {
		for {
			conn, err := lis.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				line, _ := bufio.NewReader(conn).ReadString('\n')
				_, _ = io.WriteString(conn, "echo "+line)
			}()
		}
	}()
	return lis.Addr().(*net.TCPAddr).Port
}

// freePort answers a loopback port nothing listens on.
func freePort(t *testing.T) int {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := lis.Addr().(*net.TCPAddr).Port
	require.NoError(t, lis.Close())
	return port
}

func newWakeProxy(t *testing.T, annotation string) (*WakeProxy, *fakeRuntime, *Shim) {
	t.Helper()
	rt := newFakeRuntime()
	path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	startPod(t, shimClient(t, path), "pod-1", "ctr-1")
	pods := cleanPods()
	pod := pods.pods["team-a/ws-1"]
	pod.Annotations = map[string]string{AnnotationWakePorts: annotation}
	pods.pods["team-a/ws-1"] = pod
	p := NewWakeProxy(shim, pods, "127.0.0.1", "/", anyPort, time.Hour, testLog())
	p.dialGuest = dialUnmarked
	return p, rt, shim
}

// dialUnmarked stands in for the marked dial, which needs CAP_NET_ADMIN, where
// the guest is a loopback port no rule guards.
func dialUnmarked(ctx context.Context, address string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp", address)
}

func TestWakeProxyWakesAPausedVMAndPassesTheConnection(t *testing.T) {
	guestPort, nodePort := echoGuest(t), freePort(t)
	p, rt, shim := newWakeProxy(t, strconv.Itoa(nodePort)+":"+strconv.Itoa(guestPort))
	rt.mu.Lock()
	rt.inspect["pod-1"] = &v1alpha2.Machine{Addresses: []string{"127.0.0.1/8"}}
	rt.mu.Unlock()
	rt.setState("pod-1", v1alpha2.MachineState_MACHINE_STATE_PAUSED)
	shim.sleep.paused("pod-1", "no use for 10m0s")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	var conn net.Conn
	require.Eventually(t, func() bool {
		var err error
		conn, err = net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(nodePort)))
		return err == nil
	}, 5*time.Second, 10*time.Millisecond, "the node port is served")
	defer conn.Close()
	_, err := io.WriteString(conn, "hello\n")
	require.NoError(t, err)
	reply, err := bufio.NewReader(conn).ReadString('\n')
	require.NoError(t, err)
	assert.Equal(t, "echo hello\n", reply, "the connection reaches the guest port")
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, rt.state("pod-1"), "the connection woke the VM")
	assert.Equal(t, time.Duration(0), shim.sleep.idleFor("pod-1"), "an open connection is a use of the VM")
}

func TestWakeProxyClosesThePortOfAPodThatLeft(t *testing.T) {
	nodePort := freePort(t)
	p, _, shim := newWakeProxy(t, strconv.Itoa(nodePort)+":8080")
	p.sync(t.Context())
	require.Contains(t, p.serving, nodePort, "control: the held Pod's port is served")

	shim.mu.Lock()
	shim.recs.Containers["pod-1"].Proc.Status = statusStopped
	shim.mu.Unlock()
	p.sync(t.Context())
	assert.NotContains(t, p.serving, nodePort, "a stopped VM's port is closed")
	lis, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(nodePort)))
	require.NoError(t, err, "the port is free again")
	_ = lis.Close()
}

// openUses answers how many uses of the VM the sleep book holds open under
// key, and whether it holds key at all.
func openUses(shim *Shim, key string) (int, bool) {
	shim.sleep.mu.Lock()
	defer shim.sleep.mu.Unlock()
	u, ok := shim.sleep.vms[key]
	if !ok {
		return 0, false
	}
	return u.open, true
}

// sendToDisk pauses pod-1's VM and moves it to the node's disk, its restore
// to come, pod-1-r1, answering Inspect with a loopback address.
func sendToDisk(t *testing.T, rt *fakeRuntime, shim *Shim) {
	t.Helper()
	rt.mu.Lock()
	rt.inspect["pod-1"] = &v1alpha2.Machine{Addresses: []string{"127.0.0.1/8"}}
	rt.inspect["pod-1-r1"] = &v1alpha2.Machine{Addresses: []string{"127.0.0.1/8"}}
	rt.mu.Unlock()
	rt.setState("pod-1", v1alpha2.MachineState_MACHINE_STATE_PAUSED)
	shim.sleep.paused("pod-1", "no use for 10m0s")
	_, err := shim.sleepToDisk(t.Context(), "pod-1", "test")
	require.NoError(t, err)
	require.False(t, rt.exists("pod-1"), "control: the VM sleeps on the disk, its Machine ended")
}

// TestWakeProxyReachesAVMRestoredFromTheDisk passes connections to a VM that
// slept on the node's disk: the first restores it as a new Machine, and each
// is a use of the VM under its sandbox's id, the key the sleep book keeps
// whatever Machine the VM runs as.
func TestWakeProxyReachesAVMRestoredFromTheDisk(t *testing.T) {
	guestPort, nodePort := echoGuest(t), freePort(t)
	p, rt, shim := newWakeProxy(t, strconv.Itoa(nodePort)+":"+strconv.Itoa(guestPort))
	sendToDisk(t, rt, shim)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	for i := range 2 {
		var conn net.Conn
		require.Eventually(t, func() bool {
			var err error
			conn, err = net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(nodePort)))
			return err == nil
		}, 5*time.Second, 10*time.Millisecond, "the node port is served")
		_, err := io.WriteString(conn, "hello\n")
		require.NoError(t, err)
		reply, err := bufio.NewReader(conn).ReadString('\n')
		require.NoError(t, err)
		assert.Equal(t, "echo hello\n", reply, "connection %d reaches the guest port", i)
		open, _ := openUses(shim, "pod-1")
		assert.Equal(t, 1, open, "connection %d is a use of the VM under its sandbox's id", i)
		_, held := openUses(shim, "pod-1-r1")
		assert.False(t, held, "the book knows the VM by no Machine's id")
		_ = conn.Close()
		require.Eventually(t, func() bool { n, _ := openUses(shim, "pod-1"); return n == 0 }, 5*time.Second, 10*time.Millisecond, "the use ends with the connection")
	}
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, rt.state("pod-1-r1"), "the first connection restored the VM")
	assert.Equal(t, "pod-1-r1", record(t, shim, "pod-1").MachineID)
}

// A Pod come later that names a node port another Pod's VM is served on
// takes no port from it, however its name sorts: ws-0 sorts before ws-1.
// The control is ws-1's VM stopped, which frees the port for ws-0.
func TestWakeProxyKeepsAServedPortWithItsPod(t *testing.T) {
	nodePort := freePort(t)
	annotation := strconv.Itoa(nodePort) + ":8080"
	p, _, shim := newWakeProxy(t, annotation)
	p.sync(t.Context())
	require.Contains(t, p.serving, nodePort, "the setup: ws-1's port is served")

	startPodNamed(t, shim, "pod-0", "ctr-0", "ws-0", "uid-0")
	p.pods.(*fakePods).pods["team-a/ws-0"] = Pod{UID: "uid-0", Annotations: map[string]string{AnnotationWakePorts: annotation}}
	p.sync(t.Context())
	require.Contains(t, p.serving, nodePort)
	assert.Equal(t, "ws-1", p.serving[nodePort].target.sandbox.Name, "the Pod the port serves keeps it")

	shim.mu.Lock()
	shim.recs.Containers["pod-1"].Proc.Status = statusStopped
	shim.mu.Unlock()
	p.sync(t.Context())
	require.Contains(t, p.serving, nodePort)
	assert.Equal(t, "ws-0", p.serving[nodePort].target.sandbox.Name, "control: a port no Pod is served on goes to the other")
}
