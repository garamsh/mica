package node

import (
	"net/netip"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/workspaceapi"
)

func TestNodeAPIService_IsTheEndpointsAddressWhereItIsThisNodesOwnIP(t *testing.T) {
	for _, tc := range []struct{ endpoint, listen, nodeIP, want string }{
		{"https://10.0.0.5:7443", ":7443", "10.0.0.5", "10.0.0.5:7443"},
		{"https://93.184.215.7:7443", "0.0.0.0:7443", "93.184.215.7", "93.184.215.7:7443"},
		{"https://100.64.0.9:7443", "100.64.0.9:7443", "100.64.0.9", "100.64.0.9:7443"},
		{"https://[fd12::7]:7443", "[::]:7443", "fd12::7", "[fd12::7]:7443"},
		{"https://10.0.0.5", ":443", "10.0.0.5", "10.0.0.5:443"},
	} {
		got, err := NodeAPIService(tc.endpoint, tc.listen, tc.nodeIP, egressListen)
		assert.NoError(t, err, tc.endpoint)
		assert.Equal(t, netip.MustParseAddrPort(tc.want), got, tc.endpoint)
	}
}

func TestNodeAPIService_IsNoneWithoutANodeAPIOrWhereTheEndpointIsNotThisNodesIP(t *testing.T) {
	for name, tc := range map[string]struct{ endpoint, nodeIP string }{
		"the node API is off":   {"", "10.0.0.5"},
		"a name":                {"https://node-1.example:7443", "10.0.0.5"},
		"another node's":        {"https://10.0.0.6:7443", "10.0.0.5"},
		"no node IP to compare": {"https://10.0.0.5:7443", ""},
	} {
		got, err := NodeAPIService(tc.endpoint, ":7443", tc.nodeIP, egressListen)
		assert.NoError(t, err, name)
		assert.False(t, got.IsValid(), name)
	}
}

// Each of these the table must not list: the gateway would refuse it whole.
func TestNodeAPIService_AnswersWhyTheNodesOwnAddressIsNoHostService(t *testing.T) {
	for name, tc := range map[string]struct{ ip, listen, port string }{
		"loopback":                      {"127.0.0.1", ":7443", "7443"},
		"IPv6 loopback":                 {"::1", ":7443", "7443"},
		"link-local":                    {"169.254.10.1", ":7443", "7443"},
		"IPv6 link-local":               {"fe80::1", ":7443", "7443"},
		"unspecified":                   {"0.0.0.0", ":7443", "7443"},
		"multicast":                     {"224.0.0.1", ":7443", "7443"},
		"a platform service":            {"168.63.129.16", ":7443", "7443"},
		"a metadata service":            {"fd00:ec2::254", ":7443", "7443"},
		"a documentation range":         {"192.0.2.7", ":7443", "7443"},
		"IPv6 outside global unicast":   {"100::1", ":7443", "7443"},
		"NAT64 of a loopback":           {"64:ff9b::7f00:1", ":7443", "7443"},
		"the gateway's listen address":  {egressListen.String(), ":7443", "7443"},
		"another port than listened on": {"10.0.0.5", ":7443", "10250"},
		"listening at another address":  {"10.0.0.5", "127.0.0.1:7443", "7443"},
		"a listen address with no port": {"10.0.0.5", "7443", "7443"},
		"a listen port that is a name":  {"10.0.0.5", ":https", "https"},
	} {
		host := tc.ip
		if netip.MustParseAddr(tc.ip).Is6() {
			host = "[" + tc.ip + "]"
		}
		got, err := NodeAPIService("https://"+host+":"+tc.port, tc.listen, tc.ip, egressListen)
		assert.Error(t, err, name)
		assert.False(t, got.IsValid(), name)
	}
}

func TestEgress_NamesTheNodeAPIAsAHostServiceOnlyToAGatewayThatTakesOne(t *testing.T) {
	at := netip.MustParseAddrPort("10.0.0.5:7443")
	for name, tc := range map[string]struct {
		version string
		nodeAPI netip.AddrPort
		want    []string
	}{
		"a gateway that takes one":  {"v0.1.0-dev.18", at, []string{"10.0.0.5:7443"}},
		"a gateway before it":       {"v0.1.0-dev.17", at, nil},
		"a gateway with no version": {"", at, nil},
		"no node API to name":       {"v0.1.0-dev.18", netip.AddrPort{}, nil},
	} {
		e, gw, _ := newIdentityEgress(t, "p")
		gw.version, e.opts.NodeAPI = tc.version, tc.nodeAPI
		require.NoError(t, e.sync(t.Context()), name)
		assert.Equal(t, tc.want, gw.table(t).HostServices, name)
	}
}

// A node's service is a workspace's only where its policy's hosts and the
// installation's internal destinations both name it.
func TestEgress_GivesAnAddressAsInternalOnlyWhereThePolicyAndTheInstallationBothNameIt(t *testing.T) {
	const api, other, v6 = "10.0.0.5:7443", "10.0.0.6:7443", "[fd12::7]:7443"
	for name, tc := range map[string]struct{ hosts, internal, want []string }{
		"both":                      {[]string{api, v6}, []string{api, v6}, []string{api, v6}},
		"the policy's hosts alone":  {[]string{api}, nil, nil},
		"egressInternal alone":      {nil, []string{api}, nil},
		"another node's address":    {[]string{other}, []string{api}, nil},
		"another port of this node": {[]string{"10.0.0.5:10250"}, []string{api}, nil},
	} {
		e, gw, _ := newIdentityEgress(t, "p")
		gw.version, e.opts.Internal = "v0.1.0-dev.18", tc.internal
		e.policies.(*fakePolicies).items[0].Spec.Hosts = tc.hosts
		require.NoError(t, e.sync(t.Context()), name)
		w := gw.table(t).Workspaces[0]
		assert.ElementsMatch(t, tc.want, w.Internal, name)
		assert.ElementsMatch(t, tc.hosts, w.Hosts, name)
	}
}

// A gateway before addressesSince refuses the whole table for an address, so
// none is sent to it and the connection that names one is left unbound there.
func TestEgress_BindsAConnectionThatNamesAnAddressOnlyOnAGatewayThatTakesIt(t *testing.T) {
	for version, bound := range map[string]int{"v0.1.0-dev.18": 2, "v0.1.0-dev.17": 1} {
		e, gw, _ := newIdentityEgress(t, "p")
		gw.version = version
		e.policies.(*fakePolicies).items[0].Spec.Connections = []workspaceapi.EgressConnection{
			{Name: "node", Hosts: []string{"10.0.0.5:7443"}},
			forge("forge.test"),
		}
		require.NoError(t, e.sync(t.Context()), version)
		assert.Len(t, gw.table(t).Workspaces[0].Bindings, bound, version)
		assert.Equal(t, bound == 2, slices.Contains(gw.table(t).Workspaces[0].Hosts, "10.0.0.5:7443"), version)
		assert.Contains(t, gw.table(t).Workspaces[0].Hosts, "forge.test", version)
	}
}

// The names of a policy that also names an address still reach an older gateway.
func TestEgress_SendsAPolicysAddressOnlyToAGatewayThatTakesIt(t *testing.T) {
	for version, taken := range map[string]bool{"v0.1.0-dev.18": true, "v0.1.0-dev.17": false} {
		e, gw, _ := newIdentityEgress(t, "p")
		gw.version = version
		e.opts.Internal = []string{"10.0.0.5:7443"}
		e.policies.(*fakePolicies).items[0].Spec.Hosts = []string{"api.test", "10.0.0.5:7443"}
		require.NoError(t, e.sync(t.Context()), version)
		w := gw.table(t).Workspaces[0]
		assert.Contains(t, w.Hosts, "api.test", version)
		assert.Equal(t, taken, slices.Contains(w.Hosts, "10.0.0.5:7443"), version)
		assert.Equal(t, taken, slices.Contains(w.Internal, "10.0.0.5:7443"), version)
	}
}

func TestCheckHosts_TakesAnAddressOnlyAsOneExactAddressWithAPort(t *testing.T) {
	_, err := checkHosts([]string{"10.0.0.5:7443", "[fd12::7]:7443"})
	require.NoError(t, err, "control")
	for name, host := range map[string]string{
		"a range":               "10.0.0.0/24:7443",
		"a wildcard":            "*.10.0.0.5:7443",
		"a wildcard label":      "10.0.0.*:7443",
		"no port":               "10.0.0.5",
		"IPv6 with no port":     "fd12::7",
		"brackets and no port":  "[fd12::7]",
		"IPv6 with no brackets": "fd12::7:7443",
		"port 0":                "10.0.0.5:0",
		"a zone":                "[fe80::1%eth0]:7443",
		"mapped into IPv6":      "[::ffff:10.0.0.5]:7443",
		"not canonical":         "[FD12:0::7]:7443",
	} {
		_, err := checkHosts([]string{host})
		assert.Error(t, err, name)
	}
}
