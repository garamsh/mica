//go:build e2e_real

package e2e_test

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/garamsh/sluice/egressapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// gateway is the node's IPv4 gateway of node_test.go's network section. micad puts it on each tap
// as a host address, so a listener on the host is reachable from a guest at gateway:port and the
// host's packets to a guest leave from it.
const gateway = "10.77.0.1"

// tcpAllow is a rule that allows TCP to or from one host and one port.
func tcpAllow(host string, port int) *v1alpha2.NetworkRule {
	return &v1alpha2.NetworkRule{
		Prefix:   host + "/32",
		Protocol: v1alpha2.Protocol_PROTOCOL_TCP,
		Ports:    []*v1alpha2.PortRange{{First: uint32(port), Last: uint32(port)}},
	}
}

// policyMachine creates a Machine of the image under the policy, starts it, and returns its IPv4
// address. It reads the policy and the address back: a Machine that came up under another policy
// would pass the dials below for the wrong reason.
func (n *node) policyMachine(t *testing.T, ctx context.Context, id, image string, policy *v1alpha2.NetworkPolicy) string {
	t.Helper()
	req := createRequest(id, image)
	req.NetworkPolicy = policy
	n.runMachine(t, ctx, req)
	inspected, err := n.client.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: id})
	require.NoError(t, err)
	got := inspected.Machine.NetworkPolicy
	assert.Equal(t, describeRules(policy.GetIngress()), describeRules(got.GetIngress()), "the ingress rules %s is in effect under", id)
	require.Len(t, inspected.Machine.Addresses, 1, "the node serves IPv4 only")
	return inspected.Machine.Addresses[0]
}

// describeRules renders rules as comparable strings.
func describeRules(rules []*v1alpha2.NetworkRule) []string {
	out := []string{}
	for _, rule := range rules {
		ports := []string{}
		for _, p := range rule.Ports {
			ports = append(ports, fmt.Sprintf("%d-%d", p.First, p.Last))
		}
		out = append(out, fmt.Sprintf("%s %s %s", rule.Prefix, rule.Protocol, strings.Join(ports, ",")))
	}
	return out
}

// hostListener is a TCP listener the test serves on every address of the host, the gateway among
// them, and the remote addresses that connected to it.
type hostListener struct {
	port int
	mu   sync.Mutex
	from []string
}

// listenOnHost listens on the port, one of its own choice for 0.
func listenOnHost(t *testing.T, port int) *hostListener {
	t.Helper()
	listener, err := net.Listen("tcp4", fmt.Sprintf("0.0.0.0:%d", port))
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	l := &hostListener{port: listener.Addr().(*net.TCPAddr).Port}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			l.mu.Lock()
			l.from = append(l.from, conn.RemoteAddr().(*net.TCPAddr).IP.String())
			l.mu.Unlock()
			conn.Close()
		}
	}()
	return l
}

// connections counts the connections the listener accepted from the address.
func (l *hostListener) connections(from string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	count := 0
	for _, f := range l.from {
		if f == from {
			count++
		}
	}
	return count
}

// guestDial dials the address from inside the Machine and returns how the guest says it ended.
func (n *node) guestDial(t *testing.T, ctx context.Context, machine, id, address string) string {
	t.Helper()
	out, code := n.exec(t, ctx, machine, id, "/bin/entry", "dial", address)
	require.Zero(t, code, "the dial command ran")
	return strings.TrimSpace(out)
}

// hostDial dials the Machine's address from the host, from the gateway address, and returns how
// the host saw it end.
func hostDial(address string) string {
	dialer := net.Dialer{Timeout: 4 * time.Second, LocalAddr: &net.TCPAddr{IP: net.ParseIP(gateway)}}
	conn, err := dialer.Dial("tcp4", address)
	if err == nil {
		conn.Close()
		return "connected"
	}
	if nerr, ok := err.(net.Error); ok && nerr.Timeout() {
		return "timeout"
	}
	return err.Error()
}

// guestAsk asks the address from inside the Machine, over TCP or UDP, and returns the greeting it
// got or how the guest says the asking ended.
func (n *node) guestAsk(t *testing.T, ctx context.Context, machine, network, address string) string {
	t.Helper()
	command := map[string]string{"tcp": "ask", "udp": "ask-udp"}[network]
	id := strings.NewReplacer(".", "-", ":", "-").Replace(command + "-" + machine + "-" + address)
	out, code := n.exec(t, ctx, machine, id, "/bin/entry", command, address)
	require.Zero(t, code, "the %s command ran", command)
	return strings.TrimSpace(out)
}

// A node with no egress gateway has no way out at all (ADR 0262): a Machine's dial to a listener on
// the host's own address, to the node's resolver, and to a public address over TCP and UDP times
// out, the end a dropped packet gives and a refusal does not. The host reaches every one of them but
// the resolver. A policy that asks for a way out is refused with the place that has one, at
// CreateMachine and at SetNetworkPolicy.
func TestE2E_WithNoGatewayAMachineReachesNothingAndNoPolicyOpensAWayOut(t *testing.T) {
	n := startNode(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	n.arm(t)
	pulled := n.pullBootable(t, "egress")
	startFarNetwork(t)
	host := listenOnHost(t, 0)
	address := n.policyMachine(t, ctx, "closed", pulled.Digest, &v1alpha2.NetworkPolicy{})

	wayOut := &v1alpha2.NetworkPolicy{Egress: []*v1alpha2.NetworkRule{tcpAllow(farPublic, 22)}}
	req := createRequest("asks", pulled.Digest)
	req.NetworkPolicy = wayOut
	_, err := n.client.CreateMachine(ctx, req)
	require.ErrorContains(t, err, "allow the destination in the table of the node's egress gateway")
	_, err = n.client.SetNetworkPolicy(ctx, &v1alpha2.SetNetworkPolicyRequest{MachineId: "closed", Policy: wayOut})
	require.ErrorContains(t, err, "allow the destination in the table of the node's egress gateway")

	hosts := net.JoinHostPort(gateway, strconv.Itoa(host.port))
	conn, err := net.DialTimeout("tcp4", hosts, 4*time.Second)
	require.NoError(t, err, "control: the host reaches its listener")
	conn.Close()
	require.True(t, greetsNode(farPublic+":22"), "control: the host reaches the public address over TCP")
	require.True(t, greetsNodeOverUDP(farPublic+":"+otherPort), "control: and over UDP")

	assert.Equal(t, "timeout", n.guestAsk(t, ctx, "closed", "tcp", hosts), "the host's own address")
	assert.Zero(t, host.connections(address), "the Machine reached the host's listener")
	resolv, code := n.exec(t, ctx, "closed", "resolv", "/bin/entry", "cat", "/etc/resolv.conf")
	require.Zero(t, code, "read the guest's resolv.conf")
	assert.Contains(t, resolv, "nameserver "+gateway, "the guest's resolver is the node's")
	assert.Equal(t, "timeout", n.guestAsk(t, ctx, "closed", "tcp", gateway+":53"), "the node's resolver")
	assert.Equal(t, "timeout", n.guestAsk(t, ctx, "closed", "tcp", farPublic+":22"), "a public address over TCP")
	assert.Equal(t, "timeout", n.guestAsk(t, ctx, "closed", "udp", farPublic+":"+otherPort), "a public address over UDP")
}

// With a gateway, what a Machine reaches is what the gateway's table names for it and nothing else
// (ADR 0262): a Machine with an empty entry, and one whose entry names another host, reach a public
// destination neither by its address nor by its name, over neither TCP nor UDP. The node reaches it
// each way, and the named host is reached.
func TestE2E_WithAGatewayAMachineReachesNoDestinationItsEntryDoesNotName(t *testing.T) {
	const namedHost = "named.e2e.test"
	n := startEgressNode(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	n.arm(t)
	pulled := n.pullBootable(t, "egress-gateway")
	startFarNetwork(t)
	hostsNames(t)(farPublic+" "+changingName, farLimited+" "+namedHost)

	empty := n.policyMachine(t, ctx, "empty", pulled.Digest, &v1alpha2.NetworkPolicy{})
	other := n.policyMachine(t, ctx, "other", pulled.Digest, &v1alpha2.NetworkPolicy{})
	require.NoError(t, startSluice(t).SetTable(ctx, egressapi.Table{
		Listen:            netip.MustParseAddr(gateway),
		WorkspacePrefixes: []netip.Prefix{netip.MustParsePrefix("10.77.0.0/24")},
		Workspaces: []egressapi.Workspace{
			{ID: "empty", Source: netip.MustParseAddr(empty), Hosts: []string{}},
			{ID: "other", Source: netip.MustParseAddr(other), Hosts: []string{namedHost + ":22"}},
		},
	}))

	tunnel := func(machine, to string) string {
		out, code := n.exec(t, ctx, machine, "tunnel-"+machine, "/bin/entry", "ask", fmt.Sprintf("%s:%d", gateway, egressProxy), "CONNECT "+to+" HTTP/1.1\r\nHost: "+to)
		require.Zero(t, code, "the ask command ran")
		return strings.TrimSpace(out)
	}
	assert.Contains(t, tunnel("other", namedHost+":22"), "200", "control: the gateway carries the host the entry names")
	assert.Contains(t, tunnel("empty", namedHost+":22"), "403", "and to no Machine whose entry does not")

	const greeted = "hello from"
	for _, host := range []string{farPublic, changingName} {
		require.True(t, greetsNode(host+":22"), "control: the node reaches %s over TCP", host)
		require.True(t, greetsNodeOverUDP(host+":"+otherPort), "control: the node reaches %s over UDP", host)
		for _, machine := range []string{"empty", "other"} {
			assert.NotContains(t, n.guestAsk(t, ctx, machine, "tcp", host+":22"), greeted, "%s over TCP to %s", machine, host)
			assert.NotContains(t, n.guestAsk(t, ctx, machine, "udp", host+":"+otherPort), greeted, "%s over UDP to %s", machine, host)
		}
	}
}

// startListening runs a command in the Machine that listens on the ports and returns once the
// guest says each is bound; the command stays running.
func (n *node) startListening(t *testing.T, ctx context.Context, machine string, ports ...int) {
	t.Helper()
	n.startServing(t, ctx, machine, "listen", "listening", ports...)
}

// startServing is startListening with the listener of the entry program it runs and the word that
// program says of each port it has bound.
func (n *node) startServing(t *testing.T, ctx context.Context, machine, serve, said string, ports ...int) {
	t.Helper()
	command := []string{"/bin/entry", serve}
	var want []string
	for _, port := range ports {
		command = append(command, fmt.Sprint(port))
		want = append(want, fmt.Sprintf("%s %d\n", said, port))
	}
	id := "listener-" + machine
	started, err := n.client.Exec(ctx, &v1alpha2.ExecRequest{ExecId: id, RequestId: "exec-" + id, MachineId: machine, Command: command})
	require.NoError(t, err)
	require.Equal(t, v1alpha2.ExecStatus_EXEC_STATUS_STARTED, started.Record.Status, started.Record.Reason)

	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var out strings.Builder
	_, err = v1alpha2.ReadExecOutput(ctx, n.client, machine, id, 0, func(c *v1alpha2.OutputChunk) error {
		out.Write(c.GetData())
		for _, line := range want {
			if !strings.Contains(out.String(), line) {
				return nil
			}
		}
		return errFirstLineIn
	})
	require.ErrorIs(t, err, errFirstLineIn, "the listener's output so far on %s: %q", machine, out.String())
}

// Both Machines listen on two ports in the guest. The host dials from the
// gateway address: under an empty policy the dial times out, and under an ingress rule for that
// address and one port it connects to that port and times out at the other.
func TestE2E_AnIngressRuleAllowsItsSourceAndPortAndAnEmptyPolicyAdmitsNothing(t *testing.T) {
	n := startNode(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	n.arm(t)
	pulled := n.pullBootable(t, "ingress")

	// Two ports no other process of the guest holds.
	const allowed, other = 8081, 8082
	closed := n.policyMachine(t, ctx, "closed", pulled.Digest, &v1alpha2.NetworkPolicy{})
	open := n.policyMachine(t, ctx, "open", pulled.Digest, &v1alpha2.NetworkPolicy{
		Ingress: []*v1alpha2.NetworkRule{tcpAllow(gateway, allowed)},
	})
	n.startListening(t, ctx, "closed", allowed, other)
	n.startListening(t, ctx, "open", allowed, other)

	// The control: the allowed source and port is reached.
	assert.Equal(t, "connected", hostDial(fmt.Sprintf("%s:%d", open, allowed)))

	assert.Equal(t, "timeout", hostDial(fmt.Sprintf("%s:%d", closed, allowed)), "an empty policy, the port the rule above allows")
	assert.Equal(t, "timeout", hostDial(fmt.Sprintf("%s:%d", closed, other)), "an empty policy")
	assert.Equal(t, "timeout", hostDial(fmt.Sprintf("%s:%d", open, other)), "a second port of the allowed source, which no rule names")
}
