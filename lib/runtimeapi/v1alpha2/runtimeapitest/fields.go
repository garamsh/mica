package runtimeapitest

import (
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// RuntimeFigures checks the figures of runtime info: the capacity's four totals (RA-91), the
// Machine prefixes (RA-93), the Driver's limits, which Create Machine enforces as invalid and
// before it makes anything (RA-94), and the Driver's CPU model (RA-95), which Snapshots compares
// with a snapshot's.
func RuntimeFigures(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	info := r.info()
	c := info.GetCapacity()
	assert.Positive(t, c.GetCpus(), "the logical CPUs micad may run on")
	assert.Positive(t, c.GetMemoryBytes(), "the host's total memory")
	assert.Positive(t, c.GetStateTotalBytes(), "the size of the state directory's filesystem")
	assert.LessOrEqual(t, c.GetStateAvailableBytes(), c.GetStateTotalBytes(), "the available bytes are within the filesystem's size")

	prefixes := info.GetMachinePrefixes()
	assert.LessOrEqual(t, len(prefixes), 2, "one Machine prefix for each IP family at most")
	var parsed []netip.Prefix
	for _, p := range prefixes {
		prefix, err := netip.ParsePrefix(p)
		require.NoError(t, err, "Machine prefix %q is in CIDR form", p)
		assert.Equal(t, prefix.Masked().String(), p, "Machine prefix %q has its host bits clear", p)
		parsed = append(parsed, prefix)
	}
	if len(parsed) == 2 {
		assert.True(t, parsed[0].Addr().Is4() && parsed[1].Addr().Is6(), "one prefix of each family, IPv4 first: %v", prefixes)
	}

	driver := info.GetDrivers()[0]
	assert.NotEmpty(t, driver.GetCpuModel(), "the CPU model a restore compares a snapshot's with")
	if limit := driver.GetLimits().GetMaxVcpus(); limit > 0 {
		over := r.request(r.name("conf-limit"))
		over.Resources = &v1alpha2.Resources{CpuCount: limit + 1, MemoryBytes: over.GetResources().GetMemoryBytes()}
		_, err := r.c.CreateMachine(r.ctx(), over)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "create a Machine of more vCPUs than the Driver's limit")
		r.absent(over.GetMachineId(), "a create refused by the Driver's limit")

		ceiling := r.request(r.name("conf-limit"))
		ceiling.ResourceCeiling = &v1alpha2.Resources{CpuCount: limit + 1}
		_, err = r.c.CreateMachine(r.ctx(), ceiling)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "create a Machine whose ceiling is above the Driver's limit")
		r.absent(ceiling.GetMachineId(), "a create refused by the Driver's limit")

		// Control: the limit itself is accepted. The vCPUs are the ceiling's, so a Driver that
		// cannot resize them takes it too.
		at := r.request(r.name("conf-limit"))
		at.Resources = &v1alpha2.Resources{CpuCount: limit, MemoryBytes: at.GetResources().GetMemoryBytes()}
		at.ResourceCeiling = &v1alpha2.Resources{CpuCount: limit}
		_, err = r.c.CreateMachine(r.ctx(), at)
		require.NoError(t, err, "create a Machine whose ceiling is the Driver's limit")
		t.Cleanup(func() { r.remove(at.GetMachineId()) })
	}
}

// exists reports whether the node holds a Machine of the identifier.
func (r *run) exists(id string) bool {
	_, err := r.c.InspectMachine(r.ctx(), &v1alpha2.InspectMachineRequest{MachineId: id})
	return v1alpha2.KindOf(err) != v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND
}

// absent requires the node to hold no Machine of the identifier.
func (r *run) absent(id, after string) {
	r.t.Helper()
	_, err := r.c.InspectMachine(r.ctx(), &v1alpha2.InspectMachineRequest{MachineId: id})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "inspect "+id+" after "+after)
}

// CreateFields checks what a Machine keeps of the Create Machine fields that shape its
// entrypoint and its record: the command, the env by name and in order, the user, the files
// without their content and the working directory (RA-40), `restart_on_boot` (RA-79) and the
// annotations byte for byte (RA-80), each reported by Inspect and List in Created, Running and
// Stopped; the user the entrypoint runs as, unset before the first start and root's 0 and 0 after
// it for a Machine that sets none (RA-97); a disk made by Create disk attached at Create with
// where it is mounted (RA-60, RA-61), with the disk hotplug capability; and the refusals as invalid of an env name holding "=", a
// file mode above 07777, a relative working directory and a mount path on an unformatted disk.
// Addresses and routed prefixes (RA-81, RA-82) are asked for inside the node's Machine prefix
// for IPv4, when it states one.
func CreateFields(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	r.arm()

	for _, tc := range []struct {
		name   string
		change func(*v1alpha2.CreateMachineRequest)
	}{
		{"an env name holding =", func(q *v1alpha2.CreateMachineRequest) {
			q.Env = []*v1alpha2.EnvVar{{Name: "A=B", Value: "x"}}
		}},
		{"an env name given twice", func(q *v1alpha2.CreateMachineRequest) {
			q.Env = []*v1alpha2.EnvVar{{Name: "A", Value: "x"}, {Name: "A", Value: "y"}}
		}},
		{"a file mode above 07777", func(q *v1alpha2.CreateMachineRequest) {
			q.Files = []*v1alpha2.File{{Path: "/etc/conf", Content: []byte("x"), Mode: 0o10000}}
		}},
		{"a relative file path", func(q *v1alpha2.CreateMachineRequest) {
			q.Files = []*v1alpha2.File{{Path: "etc/conf", Content: []byte("x"), Mode: 0o644}}
		}},
		{"a relative working directory", func(q *v1alpha2.CreateMachineRequest) { q.WorkingDir = "srv" }},
		{"a working directory with ..", func(q *v1alpha2.CreateMachineRequest) { q.WorkingDir = "/srv/../etc" }},
	} {
		req := r.request(r.name("conf-fields-bad"))
		tc.change(req)
		_, err := r.c.CreateMachine(r.ctx(), req)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "create with "+tc.name)
		r.absent(req.GetMachineId(), "a create with "+tc.name)
	}

	hotplug := r.capable(v1alpha2.Capability_CAPABILITY_DISK_HOTPLUG)
	if hotplug {
		raw := r.name("conf-fields-raw")
		r.createDiskOf(raw, 1<<20, v1alpha2.Filesystem_FILESYSTEM_NONE)
		mounted := r.request(r.name("conf-fields-bad"))
		mounted.Disks = []*v1alpha2.DiskAttachment{{DiskId: raw, MountPath: "/mnt/raw"}}
		_, err := r.c.CreateMachine(r.ctx(), mounted)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "create with a mount path on an unformatted disk")
		assert.Empty(t, r.disk(raw).GetHolderMachineId(), "a refused create holds no disk")
	}

	id := r.name("conf-fields")
	req := r.request(id)
	req.Command = r.program("wait")
	req.Env = []*v1alpha2.EnvVar{{Name: "ZETA", Value: "secret-z"}, {Name: "ALPHA", Value: "secret-a"}}
	req.Files = []*v1alpha2.File{{Path: "/etc/conf.d/app.conf", Content: []byte("key=value\n"), Mode: 0o640, Uid: 0, Gid: 0}}
	req.WorkingDir = "/tmp"
	req.RestartOnBoot = true
	req.Annotations = map[string]string{"example.com/owner": "conformance", "note": "ünïcode ✓"}
	data := r.name("conf-fields-data")
	if hotplug {
		r.createDisk(data, 64<<20)
		req.Disks = []*v1alpha2.DiskAttachment{{DiskId: data, MountPath: "/mnt/data"}}
	}
	created, err := r.c.CreateMachine(r.ctx(), req)
	require.NoError(t, err, "create with every field")
	t.Cleanup(func() { r.remove(id) })

	check := func(m *v1alpha2.Machine, after string) {
		t.Helper()
		assert.Equal(t, []string{"ZETA", "ALPHA"}, m.GetEnvNames(), "%s: the env's names in the order sent", after)
		require.Len(t, m.GetFiles(), 1, "%s: the file placed", after)
		f := m.GetFiles()[0]
		assert.Equal(t, []any{"/etc/conf.d/app.conf", uint32(0o640), uint32(0), uint32(0), uint64(len("key=value\n"))},
			[]any{f.GetPath(), f.GetMode(), f.GetUid(), f.GetGid(), f.GetSizeBytes()}, "%s: the file's path, mode, owner and size", after)
		assert.Equal(t, "/tmp", m.GetWorkingDir(), "%s: the working directory", after)
		assert.True(t, m.GetRestartOnBoot(), "%s: restart_on_boot", after)
		assert.Equal(t, req.GetAnnotations(), m.GetAnnotations(), "%s: the annotations byte for byte", after)
		if hotplug {
			i := slices.IndexFunc(m.GetDisks(), func(a *v1alpha2.DiskAttachment) bool { return a.GetDiskId() == data })
			if assert.GreaterOrEqual(t, i, 0, "%s: the disk attached at Create", after) {
				assert.Equal(t, "/mnt/data", m.GetDisks()[i].GetMountPath(), "%s: where the disk is mounted", after)
			}
		}
	}
	check(created.GetMachine(), "create")
	assert.Nil(t, created.GetMachine().EntrypointUid, "a Machine that never booted reports no entrypoint user")
	if hotplug {
		assert.Equal(t, id, r.disk(data).GetHolderMachineId(), "the disk made by Create disk is held like any disk")
	}

	r.start(id)
	running := r.inspect(id)
	check(running, "start")
	if assert.NotNil(t, running.EntrypointUid, "a booted Machine reports its entrypoint's user") {
		assert.Equal(t, []uint32{0, 0}, []uint32{running.GetEntrypointUid(), running.GetEntrypointGid()}, "no user is root's 0 and 0")
	}
	r.stop(id)
	stopped := r.inspect(id)
	check(stopped, "stop")
	assert.NotNil(t, stopped.EntrypointUid, "Stop keeps the entrypoint's user")
	list, err := r.c.ListMachines(r.ctx(), &v1alpha2.ListMachinesRequest{})
	require.NoError(t, err)
	i := slices.IndexFunc(list.GetMachines(), func(m *v1alpha2.Machine) bool { return m.GetId() == id })
	require.GreaterOrEqual(t, i, 0, "List reports the Machine")
	check(list.GetMachines()[i], "list")

	r.addresses()
}

// addresses checks requested addresses and routed prefixes (RA-81, RA-82): an address of a bad
// form and a routed prefix with host bits set are invalid on any node; on a node that states a
// Machine prefix for IPv4, an address inside it is given as asked with a routed prefix kept as
// given, and the prefix's network address is invalid.
func (r *run) addresses() {
	t := r.t
	var v4 netip.Prefix
	for _, p := range r.info().GetMachinePrefixes() {
		if prefix, err := netip.ParsePrefix(p); err == nil && prefix.Addr().Is4() {
			v4 = prefix
		}
	}
	for _, tc := range []struct{ name, ipv4, prefix string }{
		{"an IPv4 address of a bad form", "10.0.0", ""},
		{"a routed prefix with host bits set", "", "198.51.100.1/24"},
	} {
		req := r.request(r.name("conf-addr"))
		req.RequestedIpv4 = tc.ipv4
		if tc.prefix != "" {
			req.RoutedPrefixes = []string{tc.prefix}
		}
		_, err := r.c.CreateMachine(r.ctx(), req)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "ask for "+tc.name)
		r.absent(req.GetMachineId(), "a request for "+tc.name)
	}
	if !v4.IsValid() {
		return
	}

	network := r.request(r.name("conf-addr"))
	network.RequestedIpv4 = v4.Addr().String()
	_, err := r.c.CreateMachine(r.ctx(), network)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "ask for the Machine prefix's network address")
	r.absent(network.GetMachineId(), "a refused request for an address")

	// The address in the middle of the prefix, far from both ends, where a node puts its gateway
	// and resolvers, and from the addresses a node assigning from the start gives the scenarios'
	// other Machines.
	middle := v4.Addr()
	for range 1 << (31 - v4.Bits()) {
		middle = middle.Next()
	}
	id := r.name("conf-addr")
	req := r.request(id)
	req.RequestedIpv4 = middle.String()
	req.RoutedPrefixes = []string{"198.51.100.0/24"}
	created, err := r.c.CreateMachine(r.ctx(), req)
	require.NoError(t, err, "ask for %s and a routed prefix", middle)
	t.Cleanup(func() { r.remove(id) })
	assert.Equal(t, []string{"198.51.100.0/24"}, created.GetMachine().GetRoutedPrefixes(), "the routed prefixes as given")
	assert.Contains(t, r.inspect(id).GetAddresses(), middle.String(), "the Machine has the address it asked for")
}

// Probes checks that Create Machine takes probes and that Inspect and List report one result for
// each, in the order sent, UNKNOWN while the Machine is Created and again once it is Stopped
// (RA-42); a probe the guest would refuse is refused as invalid.
func Probes(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	r.arm()
	for _, tc := range []struct {
		name  string
		probe []*v1alpha2.Probe
	}{
		{"a probe with no name", []*v1alpha2.Probe{{Kind: &v1alpha2.Probe_Tcp{Tcp: &v1alpha2.TcpProbe{Port: 80}}}}},
		{"a probe of no kind", []*v1alpha2.Probe{{Name: "none"}}},
		{"a name used twice", []*v1alpha2.Probe{
			{Name: "twice", Kind: &v1alpha2.Probe_Tcp{Tcp: &v1alpha2.TcpProbe{Port: 80}}},
			{Name: "twice", Kind: &v1alpha2.Probe_Tcp{Tcp: &v1alpha2.TcpProbe{Port: 81}}},
		}},
		{"a port of 0", []*v1alpha2.Probe{{Name: "port", Kind: &v1alpha2.Probe_Tcp{Tcp: &v1alpha2.TcpProbe{}}}}},
		{"a path without /", []*v1alpha2.Probe{{Name: "path", Kind: &v1alpha2.Probe_HttpGet{HttpGet: &v1alpha2.HttpGetProbe{Port: 80, Path: "health"}}}}},
		{"a period above 24 h", []*v1alpha2.Probe{{Name: "period", Kind: &v1alpha2.Probe_Tcp{Tcp: &v1alpha2.TcpProbe{Port: 80}}, Period: durationpb.New(25 * time.Hour)}}},
	} {
		req := r.request(r.name("conf-probe-bad"))
		req.Probes = tc.probe
		_, err := r.c.CreateMachine(r.ctx(), req)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "create with "+tc.name)
		r.absent(req.GetMachineId(), "a create with "+tc.name)
	}

	id := r.name("conf-probe")
	req := r.request(id)
	req.Probes = []*v1alpha2.Probe{
		{Name: "ready.exec", Kind: &v1alpha2.Probe_Exec{Exec: &v1alpha2.ExecProbe{Argv: r.program("exit", "0")}}, Period: durationpb.New(time.Second)},
		{Name: "a-tcp", Kind: &v1alpha2.Probe_Tcp{Tcp: &v1alpha2.TcpProbe{Port: 8080}}, InitialDelay: durationpb.New(time.Hour)},
		{Name: "http_get", Kind: &v1alpha2.Probe_HttpGet{HttpGet: &v1alpha2.HttpGetProbe{Port: 8080, Path: "/healthz"}}, InitialDelay: durationpb.New(time.Hour)},
	}
	created, err := r.c.CreateMachine(r.ctx(), req)
	require.NoError(t, err, "create with three probes")
	t.Cleanup(func() { r.remove(id) })
	unknown := func(m *v1alpha2.Machine, after string) {
		t.Helper()
		var names []string
		for _, p := range m.GetProbes() {
			names = append(names, p.GetName())
			assert.Equal(t, v1alpha2.ProbeStatus_PROBE_STATUS_UNKNOWN.String(), p.GetStatus().String(), "%s: probe %s", after, p.GetName())
			assert.Nil(t, p.GetChangedAt(), "%s: probe %s has not changed", after, p.GetName())
		}
		assert.Equal(t, []string{"ready.exec", "a-tcp", "http_get"}, names, "%s: one result for each probe, in the order sent", after)
	}
	unknown(created.GetMachine(), "create")
	unknown(r.inspect(id), "inspect")
	r.start(id)
	running := r.inspect(id)
	assert.Len(t, running.GetProbes(), 3, "a Running Machine reports each probe")
	r.stop(id)
	unknown(r.inspect(id), "stop")
}
