package v1alpha2_test

import (
	"fmt"
	"github.com/stretchr/testify/require"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestImageRef_Validate(t *testing.T) {
	tests := []struct {
		name       string
		repository string
		digest     string
		valid      bool
	}{
		{"plain repository", "registry.example/ns/app", digest, true},
		{"host with a port is not a tag", "registry:5000/app", digest, true},
		{"tag on the last segment", "app:latest", digest, false},
		{"tag after a host with a port", "registry:5000/app:1.2", digest, false},
		{"digest inside the repository", "app@" + digest, digest, false},
		{"empty repository", "", digest, false},
		{"tag in place of the digest", "registry.example/app", "latest", false},
		{"uppercase digest", "registry.example/app", "sha256:ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := (&v1alpha2.ImageRef{Repository: tc.repository, Digest: tc.digest}).Validate()
			if tc.valid {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

func TestCreateMachineRequest_Validate_RefusesNonDigestImage(t *testing.T) {
	ok := &v1alpha2.CreateMachineRequest{MachineId: "m", RequestId: "r", ImageDigest: digest}
	assert.NoError(t, ok.Validate())

	tagged := &v1alpha2.CreateMachineRequest{MachineId: "m", RequestId: "r", ImageDigest: "app:latest"}
	assert.Error(t, tagged.Validate())
}

func TestCreateMachineRequest_Validate_AcceptsAnOSFormWithoutAnImageDigest(t *testing.T) {
	os := &v1alpha2.CreateMachineRequest{MachineId: "m", RequestId: "r", OsBoot: &v1alpha2.OsBoot{BootSet: "os"}}
	assert.NoError(t, os.Validate())

	both := &v1alpha2.CreateMachineRequest{MachineId: "m", RequestId: "r", OsBoot: &v1alpha2.OsBoot{BootSet: "os"}, ImageDigest: digest}
	assert.NoError(t, both.Validate(), "both forms set is the service's to refuse")

	neither := &v1alpha2.CreateMachineRequest{MachineId: "m", RequestId: "r"}
	assert.Error(t, neither.Validate(), "control: neither form is still refused")
}

func TestCreateDiskRequest_Validate_RefusesAMissingIdentifierOrRequestID(t *testing.T) {
	assert.NoError(t, (&v1alpha2.CreateDiskRequest{DiskId: "d", RequestId: "r", SizeBytes: 1}).Validate())
	assert.Error(t, (&v1alpha2.CreateDiskRequest{RequestId: "r", SizeBytes: 1}).Validate())
	assert.Error(t, (&v1alpha2.CreateDiskRequest{DiskId: "d", SizeBytes: 1}).Validate())
}

func TestCreateDiskFromStreamRequest_Validate(t *testing.T) {
	start := func(change func(*v1alpha2.CreateDiskFromStreamStart)) *v1alpha2.CreateDiskFromStreamRequest {
		s := &v1alpha2.CreateDiskFromStreamStart{DiskId: "d", RequestId: "r", SizeBytes: 1, Filesystem: v1alpha2.Filesystem_FILESYSTEM_NONE}
		change(s)
		return &v1alpha2.CreateDiskFromStreamRequest{Part: &v1alpha2.CreateDiskFromStreamRequest_Start{Start: s}}
	}
	digest := func(sum string) *v1alpha2.CreateDiskFromStreamRequest {
		return &v1alpha2.CreateDiskFromStreamRequest{Part: &v1alpha2.CreateDiskFromStreamRequest_Digest{Digest: &v1alpha2.DiskStreamDigest{Sha256: sum}}}
	}
	assert.NoError(t, start(func(*v1alpha2.CreateDiskFromStreamStart) {}).Validate(), "control: the complete start is accepted")
	assert.NoError(t, digest(strings.Repeat("a", 64)).Validate(), "control: a digest of 64 lowercase hexadecimal digits is accepted")
	assert.NoError(t, (&v1alpha2.CreateDiskFromStreamRequest{Part: &v1alpha2.CreateDiskFromStreamRequest_Extent{Extent: &v1alpha2.DiskExtent{Offset: 1, Data: []byte("x")}}}).Validate(), "control: an extent is the service's to check")
	for name, r := range map[string]*v1alpha2.CreateDiskFromStreamRequest{
		"no disk":            start(func(s *v1alpha2.CreateDiskFromStreamStart) { s.DiskId = "" }),
		"no request":         start(func(s *v1alpha2.CreateDiskFromStreamStart) { s.RequestId = "" }),
		"no size":            start(func(s *v1alpha2.CreateDiskFromStreamStart) { s.SizeBytes = 0 }),
		"no filesystem":      start(func(s *v1alpha2.CreateDiskFromStreamStart) { s.Filesystem = v1alpha2.Filesystem_FILESYSTEM_UNSPECIFIED }),
		"a short digest":     digest("abc"),
		"an upper-case hash": digest(strings.Repeat("A", 64)),
		"no part":            {},
	} {
		assert.Error(t, r.Validate(), name)
	}
}

func TestReadDiskRequest_Validate_NeedsExactlyOneSource(t *testing.T) {
	assert.NoError(t, (&v1alpha2.ReadDiskRequest{DiskId: "d"}).Validate())
	assert.NoError(t, (&v1alpha2.ReadDiskRequest{SnapshotId: "s"}).Validate())
	assert.Error(t, (&v1alpha2.ReadDiskRequest{}).Validate())
	assert.Error(t, (&v1alpha2.ReadDiskRequest{DiskId: "d", SnapshotId: "s"}).Validate())
}

func TestNetworkRule_Validate(t *testing.T) {
	tests := []struct {
		name     string
		prefix   string
		protocol v1alpha2.Protocol
		ports    []*v1alpha2.PortRange
		valid    bool
	}{
		// Valid: IPv4 TCP with a port range.
		{"ipv4 tcp port range", "10.0.0.0/24", v1alpha2.Protocol_PROTOCOL_TCP, []*v1alpha2.PortRange{{First: 80, Last: 443}}, true},
		// Valid: IPv4 TCP, no ports (every port).
		{"ipv4 tcp no ports", "10.0.0.0/24", v1alpha2.Protocol_PROTOCOL_TCP, nil, true},
		// Valid: single-port range.
		{"ipv4 tcp single port", "192.168.1.0/24", v1alpha2.Protocol_PROTOCOL_TCP, []*v1alpha2.PortRange{{First: 80, Last: 80}}, true},
		// Valid: IPv6 UDP.
		{"ipv6 udp", "fd00::/48", v1alpha2.Protocol_PROTOCOL_UDP, []*v1alpha2.PortRange{{First: 53, Last: 53}}, true},
		// Valid: ICMPv6 with IPv6 prefix.
		{"icmpv6 ipv6", "fd00::/64", v1alpha2.Protocol_PROTOCOL_ICMPV6, nil, true},
		// Valid: ICMP with IPv4 prefix.
		{"icmp ipv4", "10.0.0.0/8", v1alpha2.Protocol_PROTOCOL_ICMP, nil, true},
		// Valid: any protocol with IPv4.
		{"any ipv4", "10.0.0.0/24", v1alpha2.Protocol_PROTOCOL_ANY, nil, true},
		// Invalid: unspecified protocol.
		{"unspecified protocol", "10.0.0.0/24", v1alpha2.Protocol_PROTOCOL_UNSPECIFIED, nil, false},
		// Invalid: out-of-range protocol value.
		{"out-of-range protocol", "10.0.0.0/24", v1alpha2.Protocol(99), nil, false},
		// Valid: single address /32.
		{"ipv4 /32", "192.168.0.1/32", v1alpha2.Protocol_PROTOCOL_TCP, []*v1alpha2.PortRange{{First: 22, Last: 22}}, true},
		// Valid: single address /128.
		{"ipv6 /128", "::1/128", v1alpha2.Protocol_PROTOCOL_TCP, nil, true},

		// Invalid: unparseable prefix.
		{"bad prefix", "not-a-cidr", v1alpha2.Protocol_PROTOCOL_TCP, nil, false},
		// Invalid: empty prefix.
		{"empty prefix", "", v1alpha2.Protocol_PROTOCOL_TCP, nil, false},
		// Invalid: prefix without mask.
		{"prefix no mask", "10.0.0.0", v1alpha2.Protocol_PROTOCOL_TCP, nil, false},
		// Invalid: ICMP with IPv6 prefix.
		{"icmp ipv6 prefix", "fd00::/64", v1alpha2.Protocol_PROTOCOL_ICMP, nil, false},
		// Invalid: ICMPv6 with IPv4 prefix (near miss: ICMPv6 with IPv6 is valid).
		{"icmpv6 ipv4 prefix", "10.0.0.0/24", v1alpha2.Protocol_PROTOCOL_ICMPV6, nil, false},
		// Invalid: port outside range (first below 1).
		{"port first zero", "10.0.0.0/24", v1alpha2.Protocol_PROTOCOL_TCP, []*v1alpha2.PortRange{{First: 0, Last: 80}}, false},
		// Invalid: port outside range (above 65535).
		{"port above 65535", "10.0.0.0/24", v1alpha2.Protocol_PROTOCOL_TCP, []*v1alpha2.PortRange{{First: 80, Last: 70000}}, false},
		// Invalid: first above last (near miss: valid with first == last).
		{"first above last", "10.0.0.0/24", v1alpha2.Protocol_PROTOCOL_TCP, []*v1alpha2.PortRange{{First: 443, Last: 80}}, false},
		// Invalid: ports on ICMP rule.
		{"icmp with ports", "10.0.0.0/24", v1alpha2.Protocol_PROTOCOL_ICMP, []*v1alpha2.PortRange{{First: 80, Last: 80}}, false},
		// Invalid: ports on ICMPv6 rule (near miss: ICMPv6 without ports is valid).
		{"icmpv6 with ports", "fd00::/64", v1alpha2.Protocol_PROTOCOL_ICMPV6, []*v1alpha2.PortRange{{First: 80, Last: 80}}, false},
		// Invalid: ports on any protocol rule.
		{"any with ports", "10.0.0.0/24", v1alpha2.Protocol_PROTOCOL_ANY, []*v1alpha2.PortRange{{First: 80, Last: 80}}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := (&v1alpha2.NetworkRule{
				Prefix:   tc.prefix,
				Protocol: tc.protocol,
				Ports:    tc.ports,
			}).Validate()
			if tc.valid {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

func TestNetworkPolicy_Validate(t *testing.T) {
	ipv4Rule := &v1alpha2.NetworkRule{Prefix: "10.0.0.0/24", Protocol: v1alpha2.Protocol_PROTOCOL_TCP, Ports: []*v1alpha2.PortRange{{First: 80, Last: 443}}}
	badRule := &v1alpha2.NetworkRule{Prefix: "fd00::/64", Protocol: v1alpha2.Protocol_PROTOCOL_ICMP}

	// Valid: empty policy.
	assert.NoError(t, (&v1alpha2.NetworkPolicy{}).Validate())

	// Valid: one good rule, and several.
	assert.NoError(t, (&v1alpha2.NetworkPolicy{Ingress: []*v1alpha2.NetworkRule{ipv4Rule}}).Validate())
	assert.NoError(t, (&v1alpha2.NetworkPolicy{Ingress: []*v1alpha2.NetworkRule{ipv4Rule, ipv4Rule}}).Validate())

	// Invalid: one bad rule, alone and beside a good one.
	assert.Error(t, (&v1alpha2.NetworkPolicy{Ingress: []*v1alpha2.NetworkRule{badRule}}).Validate())
	assert.Error(t, (&v1alpha2.NetworkPolicy{Ingress: []*v1alpha2.NetworkRule{ipv4Rule, badRule}}).Validate())
}

// No policy opens a way out of a Machine (RA-213): an egress rule is refused by the field's name,
// with what to do instead, however good the rule and whatever stands beside it.
func TestNetworkPolicy_Validate_RefusesAnEgressRuleSayingWhatToDo(t *testing.T) {
	good := &v1alpha2.NetworkRule{Prefix: "10.0.0.0/24", Protocol: v1alpha2.Protocol_PROTOCOL_TCP}
	for name, policy := range map[string]*v1alpha2.NetworkPolicy{
		"alone":                    {Egress: []*v1alpha2.NetworkRule{good}},
		"beside an ingress rule":   {Egress: []*v1alpha2.NetworkRule{good}, Ingress: []*v1alpha2.NetworkRule{good}},
		"an empty rule is one too": {Egress: []*v1alpha2.NetworkRule{{}}},
	} {
		err := policy.Validate()
		require.ErrorContains(t, err, "egress: no policy opens a way out of a Machine", name)
		assert.ErrorContains(t, err, "egress gateway", name)
	}
}

func TestCreateMachineRequest_Validate_RefusesInvalidPolicy(t *testing.T) {
	ok := &v1alpha2.CreateMachineRequest{
		MachineId:   "m",
		RequestId:   "r",
		ImageDigest: digest,
		NetworkPolicy: &v1alpha2.NetworkPolicy{
			Ingress: []*v1alpha2.NetworkRule{{Prefix: "10.0.0.0/24", Protocol: v1alpha2.Protocol_PROTOCOL_TCP, Ports: []*v1alpha2.PortRange{{First: 80, Last: 80}}}},
		},
	}
	assert.NoError(t, ok.Validate())

	invalid := &v1alpha2.CreateMachineRequest{
		MachineId:   "m",
		RequestId:   "r",
		ImageDigest: digest,
		NetworkPolicy: &v1alpha2.NetworkPolicy{
			Ingress: []*v1alpha2.NetworkRule{{Prefix: "fd00::/64", Protocol: v1alpha2.Protocol_PROTOCOL_ICMP}},
		},
	}
	assert.Error(t, invalid.Validate())
}

func TestRestoreMachineRequest_Validate_RefusesInvalidPolicy(t *testing.T) {
	ok := &v1alpha2.RestoreMachineRequest{
		MachineId:  "m",
		RequestId:  "r",
		SnapshotId: "snap",
		NetworkPolicy: &v1alpha2.NetworkPolicy{
			Ingress: []*v1alpha2.NetworkRule{{Prefix: "10.0.0.0/24", Protocol: v1alpha2.Protocol_PROTOCOL_TCP, Ports: []*v1alpha2.PortRange{{First: 80, Last: 80}}}},
		},
	}
	assert.NoError(t, ok.Validate())

	invalid := &v1alpha2.RestoreMachineRequest{
		MachineId:  "m",
		RequestId:  "r",
		SnapshotId: "snap",
		NetworkPolicy: &v1alpha2.NetworkPolicy{
			Ingress: []*v1alpha2.NetworkRule{{Prefix: "10.0.0.0/24", Protocol: v1alpha2.Protocol_PROTOCOL_UNSPECIFIED}},
		},
	}
	assert.Error(t, invalid.Validate())
}

// A terminal's size is 1 to 65535 rows and columns, at an exec and at a
// resize, and a resize names its exec and a size.
func TestTerminalSize_Validate(t *testing.T) {
	for _, tc := range []struct {
		rows, columns uint32
		valid         bool
	}{
		{24, 80, true},
		{1, 1, true},
		{65535, 65535, true},
		{0, 80, false},
		{24, 0, false},
		{65536, 80, false},
		{24, 65536, false},
	} {
		size := &v1alpha2.TerminalSize{Rows: tc.rows, Columns: tc.columns}
		exec := (&v1alpha2.ExecRequest{ExecId: "x", RequestId: "r", Terminal: size}).Validate()
		resize := (&v1alpha2.ResizeTerminalRequest{ExecId: "x", Size: size}).Validate()
		if tc.valid {
			assert.NoError(t, exec, "%dx%d", tc.rows, tc.columns)
			assert.NoError(t, resize, "%dx%d", tc.rows, tc.columns)
		} else {
			assert.Error(t, exec, "%dx%d", tc.rows, tc.columns)
			assert.Error(t, resize, "%dx%d", tc.rows, tc.columns)
		}
	}
	assert.NoError(t, (&v1alpha2.ExecRequest{ExecId: "x", RequestId: "r"}).Validate(), "an exec on pipes names no terminal")
	assert.Error(t, (&v1alpha2.ResizeTerminalRequest{ExecId: "x"}).Validate(), "a resize names a size")
	assert.Error(t, (&v1alpha2.ResizeTerminalRequest{Size: &v1alpha2.TerminalSize{Rows: 1, Columns: 1}}).Validate(), "a resize names an exec")
}

func TestValidateProbes(t *testing.T) {
	http := func() *v1alpha2.Probe {
		return &v1alpha2.Probe{Name: "http", Kind: &v1alpha2.Probe_HttpGet{HttpGet: &v1alpha2.HttpGetProbe{Port: 8080, Path: "/healthz"}}}
	}
	with := func(change func(*v1alpha2.Probe)) []*v1alpha2.Probe {
		p := http()
		change(p)
		return []*v1alpha2.Probe{p}
	}
	nine := make([]*v1alpha2.Probe, 9)
	for i := range nine {
		nine[i] = &v1alpha2.Probe{Name: "p" + string(rune('0'+i)), Kind: &v1alpha2.Probe_Tcp{Tcp: &v1alpha2.TcpProbe{Port: 22}}}
	}
	tests := []struct {
		name   string
		probes []*v1alpha2.Probe
		refuse string
	}{
		{"none", nil, ""},
		{"one of each kind with every field", []*v1alpha2.Probe{
			{Name: "cli.ok", Kind: &v1alpha2.Probe_Exec{Exec: &v1alpha2.ExecProbe{Argv: []string{"/bin/true"}}}},
			{Name: "ssh_port", Kind: &v1alpha2.Probe_Tcp{Tcp: &v1alpha2.TcpProbe{Port: 65535}}},
			{Name: "http-ready", Kind: &v1alpha2.Probe_HttpGet{HttpGet: &v1alpha2.HttpGetProbe{Port: 1, Path: "/a?b=c", Scheme: "http"}},
				InitialDelay: durationpb.New(0), Period: durationpb.New(time.Millisecond), Timeout: durationpb.New(24 * time.Hour), SuccessThreshold: 2, FailureThreshold: 5},
		}, ""},
		{"eight", nine[:8], ""},
		{"nine", nine, "at most 8"},
		{"an empty name", with(func(p *v1alpha2.Probe) { p.Name = "" }), "the name"},
		{"a name of 64 bytes", with(func(p *v1alpha2.Probe) { p.Name = strings.Repeat("a", 64) }), "the name"},
		{"a name with a space", with(func(p *v1alpha2.Probe) { p.Name = "a b" }), "the name"},
		{"a name twice", append(with(func(*v1alpha2.Probe) {}), http()), "given twice"},
		{"no kind", with(func(p *v1alpha2.Probe) { p.Kind = nil }), "no kind"},
		{"an exec with no program", with(func(p *v1alpha2.Probe) { p.Kind = &v1alpha2.Probe_Exec{Exec: &v1alpha2.ExecProbe{Argv: []string{""}}} }), "no program"},
		{"a tcp port of 0", with(func(p *v1alpha2.Probe) { p.Kind = &v1alpha2.Probe_Tcp{Tcp: &v1alpha2.TcpProbe{}} }), "port 0"},
		{"an http port above 65535", with(func(p *v1alpha2.Probe) { p.GetHttpGet().Port = 65536 }), "port 65536"},
		{"a relative path", with(func(p *v1alpha2.Probe) { p.GetHttpGet().Path = "healthz" }), "the path"},
		{"a path with a space", with(func(p *v1alpha2.Probe) { p.GetHttpGet().Path = "/a b" }), "the path"},
		{"a path over 2048 bytes", with(func(p *v1alpha2.Probe) { p.GetHttpGet().Path = "/" + strings.Repeat("a", 2048) }), "the path"},
		{"https", with(func(p *v1alpha2.Probe) { p.GetHttpGet().Scheme = "https" }), "scheme"},
		{"a negative initial delay", with(func(p *v1alpha2.Probe) { p.InitialDelay = durationpb.New(-time.Second) }), "initial_delay"},
		{"an initial delay over 24 h", with(func(p *v1alpha2.Probe) { p.InitialDelay = durationpb.New(25 * time.Hour) }), "initial_delay"},
		{"a zero timeout", with(func(p *v1alpha2.Probe) { p.Timeout = durationpb.New(0) }), "timeout"},
		{"a zero period", with(func(p *v1alpha2.Probe) { p.Period = durationpb.New(0) }), "period"},
		{"a timeout over 24 h", with(func(p *v1alpha2.Probe) { p.Timeout = durationpb.New(25 * time.Hour) }), "timeout"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := v1alpha2.ValidateProbes(tc.probes)
			if tc.refuse == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tc.refuse)
			if len(tc.probes) <= 8 {
				assert.ErrorContains(t, err, `probe "`, "a refusal names the probe")
			}
		})
	}
}

func TestLayerRequests_Validate_RefuseADigestNotSha256(t *testing.T) {
	assert.NoError(t, (&v1alpha2.AttachLayerRequest{MachineId: "m", Digest: digest}).Validate())
	assert.Error(t, (&v1alpha2.AttachLayerRequest{MachineId: "m", Digest: "sha512:00"}).Validate())
	assert.NoError(t, (&v1alpha2.DetachLayerRequest{MachineId: "m", Digest: digest}).Validate())
	assert.Error(t, (&v1alpha2.DetachLayerRequest{MachineId: "m"}).Validate())
}

func TestApplyPluginsRequest_Validate(t *testing.T) {
	plugin := func(name string) *v1alpha2.Plugin {
		return &v1alpha2.Plugin{Name: name, UsrLayer: digest, Services: []*v1alpha2.PluginService{{Name: "daemon", Argv: []string{"/usr/bin/dockerd"}}}}
	}
	many := func(n int) []*v1alpha2.Plugin {
		var ps []*v1alpha2.Plugin
		for i := range n {
			ps = append(ps, plugin("p"+strings.Repeat("x", i)))
		}
		return ps
	}
	tests := []struct {
		name    string
		plugins []*v1alpha2.Plugin
		valid   bool
	}{
		{"none, which unmerges every plugin", nil, true},
		{"one with an etc layer", []*v1alpha2.Plugin{{Name: "node", UsrLayer: digest, EtcLayer: digest}}, true},
		{"the most", many(v1alpha2.MaxPlugins), true},
		{"one too many", many(v1alpha2.MaxPlugins + 1), false},
		{"a name given twice", []*v1alpha2.Plugin{plugin("go"), plugin("go")}, false},
		{"a name the guest refuses", []*v1alpha2.Plugin{plugin("go lang")}, false},
		{"no usr layer", []*v1alpha2.Plugin{{Name: "go"}}, false},
		{"an etc layer not a digest", []*v1alpha2.Plugin{{Name: "go", UsrLayer: digest, EtcLayer: "latest"}}, false},
		{"a service with no program", []*v1alpha2.Plugin{{Name: "go", UsrLayer: digest, Services: []*v1alpha2.PluginService{{Name: "s"}}}}, false},
		{"a service restarted on failure", []*v1alpha2.Plugin{{Name: "go", UsrLayer: digest, Services: []*v1alpha2.PluginService{{Name: "s", Argv: []string{"a"}, Restart: v1alpha2.RestartPolicy_RESTART_POLICY_ON_FAILURE}}}}, true},
		{"an unknown restart policy", []*v1alpha2.Plugin{{Name: "go", UsrLayer: digest, Services: []*v1alpha2.PluginService{{Name: "s", Argv: []string{"a"}, Restart: 4}}}}, false},
		{"a service named twice", []*v1alpha2.Plugin{{Name: "go", UsrLayer: digest, Services: []*v1alpha2.PluginService{{Name: "s", Argv: []string{"a"}}, {Name: "s", Argv: []string{"b"}}}}}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := (&v1alpha2.ApplyPluginsRequest{MachineId: "m", Plugins: tc.plugins}).Validate()
			if tc.valid {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

func TestCreateMachineRequest_Validate_APodFormNeedsNoImage(t *testing.T) {
	pod := &v1alpha2.CreateMachineRequest{MachineId: "m", RequestId: "r", Pod: &v1alpha2.PodForm{}, RootDiskBytes: 1 << 30}
	assert.NoError(t, pod.Validate())

	none := &v1alpha2.CreateMachineRequest{MachineId: "m", RequestId: "r"}
	assert.Error(t, none.Validate(), "a Machine of no form needs an image")
}

func TestCheckPodForm(t *testing.T) {
	pod := func(mutate func(*v1alpha2.CreateMachineRequest)) *v1alpha2.CreateMachineRequest {
		r := &v1alpha2.CreateMachineRequest{MachineId: "m", RequestId: "r", Pod: &v1alpha2.PodForm{}, RootDiskBytes: 1 << 30}
		mutate(r)
		return r
	}
	assert.NoError(t, v1alpha2.CheckPodForm(pod(func(*v1alpha2.CreateMachineRequest) {})))

	tests := map[string]func(*v1alpha2.CreateMachineRequest){
		"image_digest":    func(r *v1alpha2.CreateMachineRequest) { r.ImageDigest = digest },
		"command":         func(r *v1alpha2.CreateMachineRequest) { r.Command = []string{"x"} },
		"args":            func(r *v1alpha2.CreateMachineRequest) { r.Args = []string{"x"} },
		"env":             func(r *v1alpha2.CreateMachineRequest) { r.Env = []*v1alpha2.EnvVar{{Name: "A"}} },
		"user":            func(r *v1alpha2.CreateMachineRequest) { r.User = "1000" },
		"files":           func(r *v1alpha2.CreateMachineRequest) { r.Files = []*v1alpha2.File{{Path: "/f"}} },
		"working_dir":     func(r *v1alpha2.CreateMachineRequest) { r.WorkingDir = "/tmp" },
		"probes":          func(r *v1alpha2.CreateMachineRequest) { r.Probes = []*v1alpha2.Probe{{Name: "p"}} },
		"os_boot":         func(r *v1alpha2.CreateMachineRequest) { r.OsBoot = &v1alpha2.OsBoot{} },
		"root_disk_bytes": func(r *v1alpha2.CreateMachineRequest) { r.RootDiskBytes = 0 },
	}
	for field, mutate := range tests {
		t.Run(field, func(t *testing.T) {
			err := v1alpha2.CheckPodForm(pod(mutate))
			if assert.Error(t, err) {
				assert.Contains(t, err.Error(), field, "the refusal names the field")
			}
		})
	}
}

func TestValidateVolumes(t *testing.T) {
	tests := []struct {
		name    string
		volumes []*v1alpha2.Volume
		valid   bool
	}{
		{"none", nil, true},
		{"a disk and a memory volume", []*v1alpha2.Volume{{Name: "a"}, {Name: "b-1", Medium: v1alpha2.VolumeMedium_VOLUME_MEDIUM_MEMORY, SizeBytes: 1 << 20}}, true},
		{"a name that is not a DNS label", []*v1alpha2.Volume{{Name: "Not_A_Label"}}, false},
		{"an empty name", []*v1alpha2.Volume{{}}, false},
		{"a name twice", []*v1alpha2.Volume{{Name: "a"}, {Name: "a"}}, false},
		{"a medium out of range", []*v1alpha2.Volume{{Name: "a", Medium: 99}}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := v1alpha2.ValidateVolumes(tc.volumes)
			if tc.valid {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}

	many := make([]*v1alpha2.Volume, v1alpha2.MaxVolumes+1)
	for i := range many {
		many[i] = &v1alpha2.Volume{Name: "v" + strings.Repeat("a", i%5) + string(rune('a'+i%26)) + string(rune('a'+i/26))}
	}
	assert.Error(t, v1alpha2.ValidateVolumes(many), "more than MaxVolumes")
}

func TestCreateContainerRequest_Validate(t *testing.T) {
	good := func(mutate func(*v1alpha2.CreateContainerRequest)) *v1alpha2.CreateContainerRequest {
		r := &v1alpha2.CreateContainerRequest{MachineId: "m", RequestId: "r", Name: "web", KubernetesName: "web", ImageDigest: digest}
		mutate(r)
		return r
	}
	assert.NoError(t, good(func(*v1alpha2.CreateContainerRequest) {}).Validate())

	tests := map[string]func(*v1alpha2.CreateContainerRequest){
		"no machine":                  func(r *v1alpha2.CreateContainerRequest) { r.MachineId = "" },
		"no request id":               func(r *v1alpha2.CreateContainerRequest) { r.RequestId = "" },
		"a name with a slash":         func(r *v1alpha2.CreateContainerRequest) { r.Name = "a/b" },
		"an empty name":               func(r *v1alpha2.CreateContainerRequest) { r.Name = "" },
		"a name over 128":             func(r *v1alpha2.CreateContainerRequest) { r.Name = strings.Repeat("a", 129) },
		"a Kubernetes name, no label": func(r *v1alpha2.CreateContainerRequest) { r.KubernetesName = "Not A Label" },
		"an image that is a tag":      func(r *v1alpha2.CreateContainerRequest) { r.ImageDigest = "latest" },
		"the id that is no group":     func(r *v1alpha2.CreateContainerRequest) { r.AdditionalGids = []uint32{2000, math.MaxUint32} },
		"more groups than a process takes": func(r *v1alpha2.CreateContainerRequest) {
			r.AdditionalGids = make([]uint32, 65537)
		},
		"a capability in lower case":  func(r *v1alpha2.CreateContainerRequest) { r.Capabilities = []string{"cap_net_admin"} },
		"a capability with no prefix": func(r *v1alpha2.CreateContainerRequest) { r.Capabilities = []string{"NET_ADMIN"} },
		"a mount of a relative path": func(r *v1alpha2.CreateContainerRequest) {
			r.Mounts = []*v1alpha2.ContainerMount{{Volume: "v", Path: "data"}}
		},
		"a mount path twice": func(r *v1alpha2.CreateContainerRequest) {
			r.Mounts = []*v1alpha2.ContainerMount{{Volume: "v", Path: "/d"}, {Volume: "w", Path: "/d"}}
		},
		"a sub path that leaves": func(r *v1alpha2.CreateContainerRequest) {
			r.Mounts = []*v1alpha2.ContainerMount{{Volume: "v", Path: "/d", SubPath: "../x"}}
		},
		"a terminal of no rows": func(r *v1alpha2.CreateContainerRequest) { r.Terminal = &v1alpha2.TerminalSize{Columns: 80} },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Error(t, good(mutate).Validate())
		})
	}
}

// Root's group and a group named twice are ids like any other, as they are to
// Kubernetes; the one that stands for none and a list no process takes are not.
func TestAdditionalGIDs_Validate(t *testing.T) {
	exec := func(gids []uint32) error {
		return (&v1alpha2.ExecRequest{ExecId: "e", RequestId: "r", AdditionalGids: gids}).Validate()
	}
	assert.NoError(t, exec([]uint32{0, 2000, 2000, math.MaxUint32 - 1}))
	assert.NoError(t, exec(make([]uint32, 65536)))
	assert.Error(t, exec([]uint32{math.MaxUint32}))
	assert.Error(t, exec(make([]uint32, 65537)))
}

func TestContainerRequests_Validate(t *testing.T) {
	assert.NoError(t, (&v1alpha2.StartContainerRequest{MachineId: "m", Name: "web"}).Validate())
	assert.Error(t, (&v1alpha2.StartContainerRequest{MachineId: "m"}).Validate())
	assert.Error(t, (&v1alpha2.DeleteContainerRequest{Name: "web"}).Validate())
	assert.NoError(t, (&v1alpha2.StopContainerRequest{MachineId: "m", Name: "web", Signal: 64, GracePeriod: durationpb.New(time.Second)}).Validate())
	assert.Error(t, (&v1alpha2.StopContainerRequest{MachineId: "m", Name: "web", Signal: 65}).Validate(), "a signal over 64")
	assert.Error(t, (&v1alpha2.StopContainerRequest{MachineId: "m", Name: "web", GracePeriod: durationpb.New(-time.Second)}).Validate(), "a negative grace period")
}

func TestValidateVolumes_ImageVolumes(t *testing.T) {
	image := func(mutate func(*v1alpha2.Volume)) []*v1alpha2.Volume {
		v := &v1alpha2.Volume{Name: "data", Medium: v1alpha2.VolumeMedium_VOLUME_MEDIUM_IMAGE, ImageDigest: digest}
		mutate(v)
		return []*v1alpha2.Volume{v}
	}
	assert.NoError(t, v1alpha2.ValidateVolumes(image(func(*v1alpha2.Volume) {})))
	assert.Error(t, v1alpha2.ValidateVolumes(image(func(v *v1alpha2.Volume) { v.ImageDigest = "" })), "no digest")
	assert.Error(t, v1alpha2.ValidateVolumes(image(func(v *v1alpha2.Volume) { v.ImageDigest = "latest" })), "a tag")
	assert.Error(t, v1alpha2.ValidateVolumes(image(func(v *v1alpha2.Volume) { v.SizeBytes = 1 })), "a size")
	assert.Error(t, v1alpha2.ValidateVolumes(image(func(v *v1alpha2.Volume) { v.Medium = v1alpha2.VolumeMedium_VOLUME_MEDIUM_DISK })), "a digest on a disk volume")
}

func TestValidateVolumes_ClaimVolumes(t *testing.T) {
	for name, tt := range map[string]struct {
		mutate func(*v1alpha2.Volume)
		ok     bool
	}{
		"a claim":                       {func(*v1alpha2.Volume) {}, true},
		"a claim with a group":          {func(v *v1alpha2.Volume) { v.FsGroup = 1000 }, true},
		"no capacity":                   {func(v *v1alpha2.Volume) { v.SizeBytes = 0 }, false},
		"no path":                       {func(v *v1alpha2.Volume) { v.HostPath = "" }, false},
		"a path that is not clean":      {func(v *v1alpha2.Volume) { v.HostPath = "/pods/../etc" }, false},
		"the root":                      {func(v *v1alpha2.Volume) { v.HostPath = "/" }, false},
		"an image digest":               {func(v *v1alpha2.Volume) { v.ImageDigest = digest }, false},
		"a path of a volume in memory":  {func(v *v1alpha2.Volume) { v.Medium = v1alpha2.VolumeMedium_VOLUME_MEDIUM_MEMORY }, false},
		"a group of a volume on a disk": {func(v *v1alpha2.Volume) { v.Medium, v.HostPath, v.FsGroup = 0, "", 1000 }, false},
	} {
		t.Run(name, func(t *testing.T) {
			v := &v1alpha2.Volume{Name: "data", Medium: v1alpha2.VolumeMedium_VOLUME_MEDIUM_CLAIM, HostPath: "/pods/data", SizeBytes: 1 << 30}
			tt.mutate(v)
			err := v1alpha2.ValidateVolumes([]*v1alpha2.Volume{v})
			if tt.ok {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, `volume "data"`)
			}
		})
	}
}

func TestRestoreMachineRequest_Claims(t *testing.T) {
	req := func(claims ...*v1alpha2.ClaimPath) *v1alpha2.RestoreMachineRequest {
		return &v1alpha2.RestoreMachineRequest{MachineId: "m", RequestId: "r", SnapshotId: "s", Claims: claims}
	}
	assert.NoError(t, req(&v1alpha2.ClaimPath{Volume: "data", HostPath: "/pods/data"}).Validate())
	assert.Error(t, req(&v1alpha2.ClaimPath{Volume: "data", HostPath: "data"}).Validate(), "a path that is not absolute")
	assert.Error(t, req(&v1alpha2.ClaimPath{Volume: "data", HostPath: "/a"}, &v1alpha2.ClaimPath{Volume: "data", HostPath: "/b"}).Validate(), "a volume given twice")
}

func TestPullImageRequest_RegistryCredentials(t *testing.T) {
	ref := &v1alpha2.ImageRef{Repository: "registry.example/app", Digest: "sha256:" + strings.Repeat("a", 64)}
	ok := map[string]*v1alpha2.RegistryCredential{
		"registry.example": {Username: "u", Password: "s3cret-pw"},
		"localhost:5000":   {IdentityToken: "tok"},
		"index.docker.io":  {Username: "u", Password: "p"},
	}
	require.NoError(t, (&v1alpha2.PullImageRequest{Image: ref, RegistryCredentials: ok}).Validate())

	many := map[string]*v1alpha2.RegistryCredential{}
	for i := 0; i <= v1alpha2.MaxRegistryCredentials; i++ {
		many[fmt.Sprintf("r%d.example", i)] = &v1alpha2.RegistryCredential{Username: "u", Password: "p"}
	}
	for name, creds := range map[string]map[string]*v1alpha2.RegistryCredential{
		"a scheme":               {"https://registry.example": {Username: "u", Password: "s3cret-pw"}},
		"a path":                 {"registry.example/ns": {Username: "u", Password: "s3cret-pw"}},
		"no password":            {"registry.example": {Username: "u"}},
		"no username":            {"registry.example": {Password: "s3cret-pw"}},
		"a password and a token": {"registry.example": {Username: "u", Password: "s3cret-pw", IdentityToken: "tok"}},
		"an unset credential":    {"registry.example": nil},
		"more than the most":     many,
	} {
		err := (&v1alpha2.PullImageRequest{Image: ref, RegistryCredentials: creds}).Validate()
		require.Error(t, err, name)
		assert.NotContains(t, err.Error(), "s3cret-pw", name+": the error names no secret")
	}
}
