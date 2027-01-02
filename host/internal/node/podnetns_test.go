package node

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
)

// podNetNS is the network namespace the CRI plugin names in a test Pod's
// sandbox spec, under /var/run as containerd names it.
const podNetNS = "/var/run/netns/cni-1"

// hostRootWithNetNS makes a host root whose /var/run links to /run, as
// Talos's and most hosts' does, holding the Pod's network namespace file.
func hostRootWithNetNS(t *testing.T) (root, netns string) {
	t.Helper()
	root = t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "run", "netns"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "var"), 0o755))
	require.NoError(t, os.Symlink("/run", filepath.Join(root, "var", "run")))
	netns = filepath.Join(root, "run", "netns", "cni-1")
	require.NoError(t, os.WriteFile(netns, nil, 0o444))
	return root, netns
}

func TestInHostRootFollowsAnAbsoluteLinkInsideTheRoot(t *testing.T) {
	root, netns := hostRootWithNetNS(t)
	got, err := inHostRoot(root, podNetNS)
	require.NoError(t, err)
	assert.Equal(t, netns, got, "/var/run is the host's /run, not the node agent's")

	got, err = inHostRoot(root, "/run/netns/cni-1")
	require.NoError(t, err)
	assert.Equal(t, netns, got, "control: a path with no link")

	_, err = inHostRoot(root, "/var/run/netns/absent")
	assert.Error(t, err, "a namespace the host does not hold")
}

// listenCall is one listen the WakeProxy asked in a network namespace.
type listenCall struct {
	path, address string
	lis           net.Listener
}

// fakeNetNS stands in for listening in a Pod's network namespace, which takes
// privilege: it listens on a loopback port of its own and records what was
// asked.
type fakeNetNS struct {
	mu    sync.Mutex
	calls []listenCall
}

func (f *fakeNetNS) listen(path, address string) (net.Listener, error) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, listenCall{path: path, address: address, lis: lis})
	return lis, nil
}

func (f *fakeNetNS) listened() []listenCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]listenCall(nil), f.calls...)
}

// newForwardingProxy runs a Pod whose sandbox spec names withNetNS's network
// namespace, or none, and whose container declares ports, under a WakeProxy
// listening through a fakeNetNS.
func newForwardingProxy(t *testing.T, withNetNS bool, ports ...int) (*WakeProxy, *fakeRuntime, *Shim, *fakeNetNS, string) {
	t.Helper()
	rt := newFakeRuntime()
	path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	spec := testSpec
	if withNetNS {
		spec = strings.Replace(testSpec, `"linux":{`, `"linux":{"namespaces":[{"type":"network","path":"`+podNetNS+`"}],`, 1)
		require.NotEqual(t, testSpec, spec, "control: the spec names the network namespace")
	}
	api := shimClient(t, path)
	_, err := api.Create(t.Context(), &v1alpha1.CreateRequest{ContainerId: "pod-1", SandboxId: "pod-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(spec)})
	require.NoError(t, err)
	_, err = api.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: "pod-1"})
	require.NoError(t, err)
	pods := cleanPods()
	pod := pods.pods["team-a/ws-1"]
	for _, port := range ports {
		pod.Spec.Containers[0].Ports = append(pod.Spec.Containers[0].Ports, corev1.ContainerPort{ContainerPort: int32(port), Protocol: corev1.ProtocolTCP})
	}
	pod.Spec.Containers[0].Ports = append(pod.Spec.Containers[0].Ports, corev1.ContainerPort{ContainerPort: 5353, Protocol: corev1.ProtocolUDP})
	pods.pods["team-a/ws-1"] = pod
	root, netns := hostRootWithNetNS(t)
	p := NewWakeProxy(shim, pods, "127.0.0.1", root, anyPort, time.Hour, testLog())
	p.dialGuest = dialUnmarked
	f := &fakeNetNS{}
	p.listenIn = f.listen
	return p, rt, shim, f, netns
}

func TestWakeProxyServesADeclaredPortInThePodsNetworkNamespace(t *testing.T) {
	guestPort := echoGuest(t)
	p, rt, shim, f, netns := newForwardingProxy(t, true, guestPort)
	rt.mu.Lock()
	rt.inspect["pod-1"] = &v1alpha2.Machine{Addresses: []string{"127.0.0.1/8"}}
	rt.mu.Unlock()
	rt.setState("pod-1", v1alpha2.MachineState_MACHINE_STATE_PAUSED)
	shim.sleep.paused("pod-1", "no use for 10m0s")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	require.Eventually(t, func() bool { return len(f.listened()) > 0 }, 5*time.Second, 10*time.Millisecond, "a declared port is listened on")
	calls := f.listened()
	require.Len(t, calls, 1, "the TCP port alone, not the UDP one")
	assert.Equal(t, netns, calls[0].path, "in the Pod's network namespace, found under the host root")
	assert.Equal(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(guestPort)), calls[0].address, "on localhost at the declared port, where the CRI plugin's port-forward dials")

	conn, err := net.Dial("tcp", calls[0].lis.Addr().String())
	require.NoError(t, err)
	defer conn.Close()
	_, err = io.WriteString(conn, "hello\n")
	require.NoError(t, err)
	reply, err := bufio.NewReader(conn).ReadString('\n')
	require.NoError(t, err)
	assert.Equal(t, "echo hello\n", reply, "the connection reaches the guest port")
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, rt.state("pod-1"), "the connection woke the VM")
}

func TestWakeProxyServesNoDeclaredPortOfASandboxWithoutANetworkNamespace(t *testing.T) {
	p, _, _, f, _ := newForwardingProxy(t, false, 8080)
	p.sync(t.Context())
	assert.Empty(t, f.listened(), "a sandbox that joins no network namespace has nowhere to be dialed")

	p, _, _, f, _ = newForwardingProxy(t, true, 8080)
	p.sync(t.Context())
	assert.Len(t, f.listened(), 1, "control: the same Pod with its network namespace is served")
}

func TestWakeProxyClosesTheDeclaredPortOfAPodThatStopped(t *testing.T) {
	p, _, shim, f, _ := newForwardingProxy(t, true, 8080)
	p.sync(t.Context())
	require.Len(t, f.listened(), 1, "control: the held Pod's declared port is served")

	shim.mu.Lock()
	shim.recs.Containers["pod-1"].Proc.Status = statusStopped
	shim.mu.Unlock()
	p.sync(t.Context())
	_, err := f.listened()[0].lis.Accept()
	assert.ErrorIs(t, err, net.ErrClosed, "a stopped VM's declared port is closed")
}

// inNamespaceEnv marks the test binary unshare(1) runs again as root of a
// user and network namespace of its own.
const inNamespaceEnv = "MICA_NODE_TEST_IN_NAMESPACE"

// inOwnNamespace runs the calling test again in a fresh user and network
// namespace, which takes no privilege, and fails it unless it passed there.
// It answers true in the run that is to do the test's work.
func inOwnNamespace(t *testing.T) bool {
	t.Helper()
	if os.Getenv(inNamespaceEnv) == "1" {
		return true
	}
	self, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.Command("unshare", "--user", "--map-root-user", "--net", "--", self, "-test.run", "^"+t.Name()+"$", "-test.v", "-test.count", "1")
	cmd.Env = append(os.Environ(), inNamespaceEnv+"=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "the test in a namespace of its own:\n%s", out)
	require.Contains(t, string(out), "--- PASS: "+t.Name(), "the test ran in a namespace of its own:\n%s", out)
	return false
}

// otherNetNS makes a network namespace on a thread of its own, with its
// loopback up as the CNI leaves a Pod's, and answers its path and a function
// that runs a call in it.
func otherNetNS(t *testing.T) (string, func(func())) {
	t.Helper()
	calls := make(chan func())
	ready := make(chan error, 1)
	var tid int
	go func() {
		runtime.LockOSThread() // never unlocked: the thread ends in the namespace
		if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
			ready <- err
			return
		}
		tid = unix.Gettid()
		ready <- loopbackUp()
		for call := range calls {
			call()
		}
	}()
	require.NoError(t, <-ready)
	t.Cleanup(func() { close(calls) })
	in := func(call func()) {
		done := make(chan struct{})
		calls <- func() { call(); close(done) }
		<-done
	}
	return fmt.Sprintf("/proc/%d/task/%d/ns/net", os.Getpid(), tid), in
}

func loopbackUp() error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	ifr, err := unix.NewIfreq("lo")
	if err != nil {
		return err
	}
	if err := unix.IoctlIfreq(fd, unix.SIOCGIFFLAGS, ifr); err != nil {
		return err
	}
	ifr.SetUint16(ifr.Uint16() | unix.IFF_UP)
	return unix.IoctlIfreq(fd, unix.SIOCSIFFLAGS, ifr)
}

func TestListenInNetNSListensInThatNamespaceAlone(t *testing.T) {
	if !inOwnNamespace(t) {
		return
	}
	path, in := otherNetNS(t)
	lis, err := listenInNetNS(path, "127.0.0.1:0")
	require.NoError(t, err)
	defer lis.Close()
	go func() {
		for {
			conn, err := lis.Accept()
			if err != nil {
				return
			}
			_, _ = io.WriteString(conn, "here\n")
			_ = conn.Close()
		}
	}()

	var reply string
	in(func() {
		conn, err := net.Dial("tcp", lis.Addr().String())
		if err == nil {
			reply, _ = bufio.NewReader(conn).ReadString('\n')
			_ = conn.Close()
		}
	})
	assert.Equal(t, "here\n", reply, "a dial in the namespace reaches the listener")
	_, err = net.Dial("tcp", lis.Addr().String())
	assert.Error(t, err, "the test's own namespace has no such listener")
}

// The node agent's connection to a VM carries the runtime's client mark, which the
// node's rules admit ahead of the VM's ingress policy (ADR 0200).
func TestWakeProxyMarksItsConnectionToTheGuest(t *testing.T) {
	if !inOwnNamespace(t) {
		return
	}
	require.NoError(t, loopbackUp())
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer lis.Close()
	p := NewWakeProxy(nil, nil, "127.0.0.1", "/", anyPort, time.Hour, testLog())

	conn, err := p.dialGuest(context.Background(), lis.Addr().String())
	require.NoError(t, err)
	defer conn.Close()
	rc, err := conn.(*net.TCPConn).SyscallConn()
	require.NoError(t, err)
	var mark int
	var markErr error
	require.NoError(t, rc.Control(func(fd uintptr) { mark, markErr = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_MARK) }))
	require.NoError(t, markErr)
	assert.Equal(t, int(v1alpha2.ClientConnectionMark), mark)
}

// A node agent that cannot mark its connection to a VM refuses it, since the
// VM's tap would drop it unmarked. In a user namespace that does not own the
// network namespace, as for an unprivileged node agent, the mark is refused.
func TestWakeProxyRefusesAConnectionItCannotMark(t *testing.T) {
	if !inOwnUserNamespace(t) {
		return
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer lis.Close()
	p := NewWakeProxy(nil, nil, "127.0.0.1", "/", anyPort, time.Hour, testLog())

	_, err = p.dialGuest(context.Background(), lis.Addr().String())
	assert.ErrorIs(t, err, unix.EPERM, "the connection is refused, not passed unmarked")
	conn, err := dialUnmarked(context.Background(), lis.Addr().String())
	require.NoError(t, err, "control: the listener takes an unmarked connection")
	_ = conn.Close()
}

// The node API's connection to a guest port carries the same mark, so a Pod's
// Machine, created with no ingress policy, answers it (ADR 0200).
func TestNodeAPIMarksItsConnectionToAGuestPort(t *testing.T) {
	if !inOwnNamespace(t) {
		return
	}
	require.NoError(t, loopbackUp())
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer lis.Close()

	conn, err := newGuestTransport(testLog()).DialContext(context.Background(), "tcp", lis.Addr().String())
	require.NoError(t, err)
	defer conn.Close()
	rc, err := conn.(*net.TCPConn).SyscallConn()
	require.NoError(t, err)
	var mark int
	var markErr error
	require.NoError(t, rc.Control(func(fd uintptr) { mark, markErr = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_MARK) }))
	require.NoError(t, markErr)
	assert.Equal(t, int(v1alpha2.ClientConnectionMark), mark)
}

// A node API that cannot mark its connection to a guest port refuses it.
func TestNodeAPIRefusesAGuestConnectionItCannotMark(t *testing.T) {
	if !inOwnUserNamespace(t) {
		return
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer lis.Close()

	_, err = newGuestTransport(testLog()).DialContext(context.Background(), "tcp", lis.Addr().String())
	assert.ErrorIs(t, err, unix.EPERM)
}

// inOwnUserNamespace is inOwnNamespace with a user namespace of the test's own
// and the network namespace it was started in, where it holds no capability.
func inOwnUserNamespace(t *testing.T) bool {
	t.Helper()
	if os.Getenv(inNamespaceEnv) == "1" {
		return true
	}
	self, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.Command("unshare", "--user", "--map-root-user", "--", self, "-test.run", "^"+t.Name()+"$", "-test.v", "-test.count", "1")
	cmd.Env = append(os.Environ(), inNamespaceEnv+"=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "the test in a user namespace of its own:\n%s", out)
	require.Contains(t, string(out), "--- PASS: "+t.Name(), "the test ran in a user namespace of its own:\n%s", out)
	return false
}
