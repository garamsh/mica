//go:build e2e_real

package e2e_test

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/garamsh/sluice/egressapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// The ports of the gateway of the test, and the addresses of the far network it reaches. The far
// network is a network namespace of the test's own behind a veth, so that every address below has
// a listener and a refusal is the gateway's and no accident of the runner's network. 11.0.0.0/8 is
// public address space that no runner routes.
const (
	egressHTTP, egressTLS, egressDNS, egressTCP = 3180, 3443, 3053, 3181
	egressProxy, egressLLM                      = 3128, 3129

	farNamespace = "mica-e2e-far"
	farNearEnd   = "11.200.0.1"
	farPeer      = "11.200.0.2"
	farPublic    = "11.200.1.1"
	farForbidden = "11.200.2.1"
	farLimited   = "11.200.3.1"
	// otherPort is a port of the far network's listener that no limited name lists.
	otherPort    = "8022"
	farInside    = "10.200.0.1"
	changingName = "changing.e2e.test"
	insideName   = "inside.e2e.test"
)

// farRefused is one address of each range the gateway refuses a workspace on the internet.
var farRefused = map[string]string{
	"private 10/8":                farInside,
	"private 172.16/12":           "172.31.200.1",
	"private 192.168/16":          "192.168.200.1",
	"shared address space":        "100.64.200.1",
	"link-local":                  "169.254.200.1",
	"the installation's own list": farForbidden,
}

func ip(t *testing.T, args ...string) {
	t.Helper()
	out, err := exec.Command("ip", args...).CombinedOutput()
	require.NoError(t, err, "ip %s: %s", strings.Join(args, " "), out)
}

// startFarNetwork makes the far network and a listener in it that greets over TCP on ports 22, 25
// and otherPort of every one of its addresses, and over UDP on otherPort of farPublic.
func startFarNetwork(t *testing.T) {
	t.Helper()
	_ = exec.Command("ip", "netns", "del", farNamespace).Run()
	ip(t, "netns", "add", farNamespace)
	t.Cleanup(func() { _ = exec.Command("ip", "netns", "del", farNamespace).Run() })
	ip(t, "link", "add", "micafar0", "type", "veth", "peer", "name", "micafar1", "netns", farNamespace)
	t.Cleanup(func() { _ = exec.Command("ip", "link", "del", "micafar0").Run() })
	ip(t, "addr", "add", farNearEnd+"/30", "dev", "micafar0")
	ip(t, "link", "set", "micafar0", "up")
	ip(t, "-n", farNamespace, "link", "set", "lo", "up")
	ip(t, "-n", farNamespace, "addr", "add", farPeer+"/30", "dev", "micafar1")
	ip(t, "-n", farNamespace, "link", "set", "micafar1", "up")
	ip(t, "-n", farNamespace, "route", "add", "default", "via", farNearEnd)
	addresses := []string{farPublic, farLimited}
	for _, a := range farRefused {
		addresses = append(addresses, a)
	}
	for _, a := range addresses {
		ip(t, "-n", farNamespace, "addr", "add", a+"/32", "dev", "lo")
		ip(t, "route", "add", a+"/32", "via", farPeer, "dev", "micafar0")
	}

	program, err := entryProgram()
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "greeter")
	require.NoError(t, os.WriteFile(path, program, 0o700))
	greetFar(t, path, "greet", "22", "25", otherPort)
	greetFar(t, path, "greet-udp", farPublic+":"+otherPort)
}

// greetFar runs a greeter of the entry program in the far network and returns once it says that it
// greets on each of on.
func greetFar(t *testing.T, program, command string, on ...string) {
	t.Helper()
	cmd := exec.Command("ip", append([]string{"netns", "exec", farNamespace, program, command}, on...)...)
	out, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	said := bufio.NewReader(out)
	for _, port := range on {
		line, err := said.ReadString('\n')
		require.NoError(t, err, "the greeter ended")
		require.Equal(t, "greeting "+port+"\n", line)
	}
}

// startNodeGreeter listens on a port of the node's own address and greets as the far network's
// listener does; it answers the address and port.
func startNodeGreeter(t *testing.T, address string) string {
	t.Helper()
	listener, err := net.Listen("tcp4", address+":0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			fmt.Fprintf(conn, "hello from %s\n", conn.LocalAddr())
			_ = conn.Close()
		}
	}()
	return listener.Addr().String()
}

// greetsNode reports whether a listener at address greets the node itself.
func greetsNode(address string) bool {
	conn, err := net.DialTimeout("tcp4", address, 5*time.Second)
	if err != nil {
		return false
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return false
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	return err == nil && strings.HasPrefix(line, "hello from ")
}

// greetsNodeOverUDP reports whether a listener at address answers the node's datagram.
func greetsNodeOverUDP(address string) bool {
	conn, err := net.Dial("udp4", address)
	if err != nil {
		return false
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return false
	}
	if _, err := conn.Write([]byte("hello?\n")); err != nil {
		return false
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	return err == nil && strings.HasPrefix(line, "hello from ")
}

// hostsNames puts the lines in the host's /etc/hosts, which the gateway resolves by, and puts the
// file back after the test.
func hostsNames(t *testing.T) func(lines ...string) {
	t.Helper()
	before, err := os.ReadFile("/etc/hosts")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, os.WriteFile("/etc/hosts", before, 0o644)) })
	return func(lines ...string) {
		t.Helper()
		content := string(before) + "\n" + strings.Join(lines, "\n") + "\n"
		require.NoError(t, os.WriteFile("/etc/hosts", []byte(content), 0o644))
	}
}

// startSluice runs the gateway release host/go.mod pins, with flags beside those of every test,
// and returns its control API.
func startSluice(t *testing.T, flags ...string) *egressapi.Client {
	t.Helper()
	dir := t.TempDir()
	keys, state := filepath.Join(dir, "keys"), filepath.Join(dir, "state")
	require.NoError(t, os.Mkdir(keys, 0o700))
	require.NoError(t, os.Mkdir(state, 0o700))
	// A unix socket's path is short.
	runDir, err := os.MkdirTemp("", "sluice-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })
	socket := filepath.Join(runDir, "control.sock")

	var log bytes.Buffer
	cmd := exec.Command(os.Getenv("MICA_E2E_SLUICE"), append([]string{"--control=" + socket, "--keys=" + keys, "--create-key", "--state=" + state,
		fmt.Sprintf("--proxy-port=%d", egressProxy), fmt.Sprintf("--llm-port=%d", egressLLM),
		fmt.Sprintf("--transparent-http-port=%d", egressHTTP), fmt.Sprintf("--transparent-tls-port=%d", egressTLS),
		fmt.Sprintf("--transparent-dns-port=%d", egressDNS), fmt.Sprintf("--transparent-tcp-port=%d", egressTCP)}, flags...)...)
	cmd.Stdout, cmd.Stderr = &log, &log
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("sluice:\n%s", log.String())
		}
	})
	client := egressapi.NewClient(socket)
	require.Eventually(t, func() bool {
		_, err := client.Health(context.Background())
		return err == nil
	}, 30*time.Second, 200*time.Millisecond, "the gateway answers")
	return client
}

// startEgressNode starts a node whose micad sends a Machine's traffic to the gateway of the test.
func startEgressNode(t *testing.T) *node {
	t.Helper()
	return startNodeWith(t, func(_ *node, config map[string]any) {
		config["network"].(map[string]any)["gateway"] = map[string]any{
			"address": gateway, "http_port": egressHTTP, "tls_port": egressTLS, "dns_port": egressDNS,
			"tcp_port": egressTCP, "ports": []int{egressProxy, egressLLM},
		}
	})
}

// ADR 0231, the sandbox capabilities specification's internet tests: a workspace on the internet
// reaches a public address over TCP, and no address of a refused range, no name whose answer has
// moved into one, no IPv6 address that carries one, and not port 25. It reaches the internal
// destination listed for it. A workspace not on the internet reaches none of the public ones.
func TestE2E_AWorkspaceOnTheInternetReachesPublicAddressesAndNothingInside(t *testing.T) {
	n := startEgressNode(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	n.arm(t)
	pulled := n.pullBootable(t, "internet")
	startFarNetwork(t)
	names := hostsNames(t)
	names(farPublic+" "+changingName, farInside+" "+insideName)

	open := n.policyMachine(t, ctx, "open", pulled.Digest, &v1alpha2.NetworkPolicy{})
	const served = 8081
	without := n.policyMachine(t, ctx, "without", pulled.Digest, &v1alpha2.NetworkPolicy{
		Ingress: []*v1alpha2.NetworkRule{tcpAllow(gateway, served)},
	})
	n.startServing(t, ctx, "without", "greet", "greeting", served)
	ownPort := startNodeGreeter(t, farNearEnd)
	client := startSluice(t)
	require.NoError(t, client.SetTable(ctx, egressapi.Table{
		Listen:            netip.MustParseAddr(gateway),
		WorkspacePrefixes: []netip.Prefix{netip.MustParsePrefix("10.77.0.0/24")},
		Forbidden:         []netip.Prefix{netip.MustParsePrefix("11.200.2.0/24")},
		Workspaces: []egressapi.Workspace{
			{ID: "open", Source: netip.MustParseAddr(open), Internet: true, Hosts: []string{insideName + ":22"}, Internal: []string{insideName + ":22"}},
			{ID: "without", Source: netip.MustParseAddr(without), Hosts: []string{}},
		},
	}))

	calls := 0
	ask := func(machine, address string, line ...string) string {
		calls++
		command := append([]string{"/bin/entry", "ask", address}, line...)
		out, code := n.exec(t, ctx, machine, fmt.Sprintf("ask-%d", calls), command...)
		require.Zero(t, code, "the ask command ran")
		return strings.TrimSpace(out)
	}
	const greeted = "got hello from "
	proxy := fmt.Sprintf("%s:%d", gateway, egressProxy)
	tunnel := func(machine, to string) string {
		return ask(machine, proxy, "CONNECT "+to+" HTTP/1.1\r\nHost: "+to)
	}

	// The controls: a public address by its number and by its name.
	assert.Equal(t, greeted+farPublic+":22", ask("open", farPublic+":22"))
	assert.Equal(t, greeted+farPublic+":22", ask("open", changingName+":22"))

	// Each refused address is one the node reaches, so that what keeps the workspace from it is
	// the gateway.
	refused := func(what, address string) {
		require.True(t, greetsNode(address), "control: the node reaches %s", address)
		assert.NotContains(t, ask("open", address), greeted, "%s: %s", what, address)
	}
	for name, address := range farRefused {
		refused(name, address+":22")
	}
	refused("an address of the node's own", ownPort)
	refused("another workspace's address", fmt.Sprintf("%s:%d", without, served))

	for _, carried := range []string{"[::ffff:" + farInside + "]", "[64:ff9b::ac8:1]", "[::ac8:1]"} {
		assert.Contains(t, tunnel("open", carried+":22"), "403", "an IPv6 address that carries %s: %s", farInside, carried)
	}
	// farPublic in the local-use translation prefix, which is refused whole.
	assert.Contains(t, tunnel("open", "[64:ff9b:1::bc8:101]:22"), "403", "an address of 64:ff9b:1::/48 that carries a public one")
	assert.Contains(t, tunnel("open", farPublic+":22"), "200", "control: the proxy carries a public address")

	assert.Contains(t, tunnel("open", insideName+":22"), "200", "the internal destination listed for the workspace")

	assert.Equal(t, "timeout", ask("open", farPublic+":25"), "port 25 is dropped on the node")
	assert.Contains(t, tunnel("open", farPublic+":25"), "403", "and refused at the proxy")

	assert.NotContains(t, ask("without", farPublic+":22"), greeted, "a workspace not on the internet")
	assert.Contains(t, tunnel("without", farPublic+":22"), "403")

	// The name's answer moves inside: the gateway resolves it again and refuses it.
	names(farInside+" "+changingName, farInside+" "+insideName)
	require.Eventually(t, func() bool {
		return !strings.HasPrefix(ask("open", changingName+":22"), greeted)
	}, time.Minute, 5*time.Second, "the name moved to an internal address")
	// The gateway answers 502, as for a name that does not resolve, where the hosts do not name
	// the destination. A dial that reached the address would answer 200.
	assert.Contains(t, tunnel("open", changingName+":22"), "502")
}

// The gateway's --limited-name, which the chart's gateway.limitedNames sets: the address a limited
// name leads to is reached on the name's ports alone, whether a workspace asks for it by that name,
// by another or by number, and every other public address stays open on every port.
func TestE2E_AnAddressOfALimitedNameIsReachedOnItsPortsAlone(t *testing.T) {
	const limitedName, otherName = "www.example.com", "other.example.com"
	n := startEgressNode(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	n.arm(t)
	pulled := n.pullBootable(t, "limited-name")
	startFarNetwork(t)
	// The gateway looks the name up at its start.
	hostsNames(t)(farLimited+" "+limitedName, farLimited+" "+otherName)

	open := n.policyMachine(t, ctx, "open", pulled.Digest, &v1alpha2.NetworkPolicy{})
	client := startSluice(t, "--limited-name="+limitedName+"=22")
	require.NoError(t, client.SetTable(ctx, egressapi.Table{
		Listen:            netip.MustParseAddr(gateway),
		WorkspacePrefixes: []netip.Prefix{netip.MustParsePrefix("10.77.0.0/24")},
		Workspaces: []egressapi.Workspace{
			{ID: "open", Source: netip.MustParseAddr(open), Internet: true, Hosts: []string{}},
		},
	}))

	calls := 0
	ask := func(address string, line ...string) string {
		calls++
		command := append([]string{"/bin/entry", "ask", address}, line...)
		out, code := n.exec(t, ctx, "open", fmt.Sprintf("ask-%d", calls), command...)
		require.Zero(t, code, "the ask command ran")
		return strings.TrimSpace(out)
	}
	const greeted = "got hello from "
	tunnel := func(to string) string {
		return ask(fmt.Sprintf("%s:%d", gateway, egressProxy), "CONNECT "+to+" HTTP/1.1\r\nHost: "+to)
	}

	// The listed port, by the name and by number.
	assert.Equal(t, greeted+farLimited+":22", ask(limitedName+":22"))
	assert.Equal(t, greeted+farLimited+":22", ask(farLimited+":22"))
	assert.Contains(t, tunnel(limitedName+":22"), "200")

	// Another port of the same address, which the node reaches.
	require.True(t, greetsNode(farLimited+":"+otherPort), "control: the node reaches the port")
	for _, host := range []string{limitedName, otherName, farLimited} {
		assert.NotContains(t, ask(host+":"+otherPort), greeted, host)
		assert.NotContains(t, tunnel(host+":"+otherPort), "200", host)
	}

	// The same port of a public address no limited name leads to.
	assert.Equal(t, greeted+farPublic+":"+otherPort, ask(farPublic+":"+otherPort))
	assert.Contains(t, tunnel(farPublic+":"+otherPort), "200")
}
