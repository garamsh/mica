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

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

func TestParseWakePorts(t *testing.T) {
	ports, err := parseWakePorts("30080:8080, 30443:8443")
	require.NoError(t, err, "control: well-formed pairs are taken")
	assert.Equal(t, []wakePort{{30080, 8080}, {30443, 8443}}, ports)

	for _, bad := range []string{"30080", "30080:", ":8080", "0:8080", "30080:70000", "a:b", "30080:8080,"} {
		_, err := parseWakePorts(bad)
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
	return NewWakeProxy(shim, pods, "127.0.0.1", time.Hour, testLog()), rt, shim
}

func TestWakeProxyWakesAPausedVMAndPassesTheConnection(t *testing.T) {
	guestPort, nodePort := echoGuest(t), freePort(t)
	p, rt, shim := newWakeProxy(t, strconv.Itoa(nodePort)+":"+strconv.Itoa(guestPort))
	rt.mu.Lock()
	rt.inspect["ctr-1"] = &v1alpha2.Machine{Addresses: []string{"127.0.0.1/8"}}
	rt.mu.Unlock()
	rt.setState("ctr-1", v1alpha2.MachineState_MACHINE_STATE_PAUSED)
	shim.sleep.paused("ctr-1", "no use for 10m0s")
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
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, rt.state("ctr-1"), "the connection woke the VM")
	assert.Equal(t, time.Duration(0), shim.sleep.idleFor("ctr-1"), "an open connection is a use of the VM")
}

func TestWakeProxyClosesThePortOfAPodThatLeft(t *testing.T) {
	nodePort := freePort(t)
	p, _, shim := newWakeProxy(t, strconv.Itoa(nodePort)+":8080")
	p.sync(t.Context())
	require.Contains(t, p.serving, nodePort, "control: the held Pod's port is served")

	shim.mu.Lock()
	shim.recs.Containers["ctr-1"].Proc.Status = statusStopped
	shim.mu.Unlock()
	p.sync(t.Context())
	assert.NotContains(t, p.serving, nodePort, "a stopped VM's port is closed")
	lis, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(nodePort)))
	require.NoError(t, err, "the port is free again")
	_ = lis.Close()
}
