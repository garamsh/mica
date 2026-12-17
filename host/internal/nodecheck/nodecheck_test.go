package nodecheck_test

import (
	"io/fs"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/host/internal/nodecheck"
	"github.com/garamsh/mvmd/lib/hostapi"
)

const release = "6.12.48+deb13-amd64"

// goodNode is a node that meets every requirement: /dev/kvm, kvm and tun
// loaded, vhost_vsock installed, nf_tables built in, cgroup v2, on metal.
func goodNode() fstest.MapFS {
	return fstest.MapFS{
		"dev/kvm":                   {Mode: fs.ModeDevice | fs.ModeCharDevice | 0o660},
		"proc/modules":              {Data: []byte("kvm_intel 413696 0 - Live 0x0\nkvm 1355776 1 kvm_intel, Live 0x0\ntun 61440 0 - Live 0x0\n")},
		"proc/cpuinfo":              {Data: []byte("processor\t: 0\nflags\t\t: fpu vme vmx sse\n")},
		"proc/sys/kernel/osrelease": {Data: []byte(release + "\n")},
		"lib/modules/" + release + "/modules.dep":     {Data: []byte("kernel/drivers/vhost/vhost_vsock.ko.xz: kernel/drivers/vhost/vhost.ko.xz\n")},
		"lib/modules/" + release + "/modules.builtin": {Data: []byte("kernel/net/netfilter/nf_tables.ko\n")},
		"sys/fs/cgroup/cgroup.controllers":            {Data: []byte("cpuset cpu io memory pids\n")},
	}
}

func goodRuntime() *nodecheck.Runtime {
	return &nodecheck.Runtime{Version: "containerd://2.1.4", Handlers: []string{"runc", "mvmd-light", "mvmd-computer"}}
}

// missing answers each requirement not met, by name, with what is missing.
func missing(r nodecheck.Report) map[string]string {
	out := map[string]string{}
	for _, res := range r.Results {
		if !res.Met() {
			out[res.Requirement] = res.Missing
		}
	}
	return out
}

func TestCheckPassesANodeThatMeetsEveryRequirement(t *testing.T) {
	report := nodecheck.Check(nodecheck.Host{Root: goodNode(), Machine: "x86_64"}, goodRuntime())

	assert.Empty(t, missing(report))
	assert.Len(t, report.Results, 10, "x86_64, /dev/kvm, four modules, cgroup v2, containerd 2 and two handlers")
	status, reason, message := report.Condition()
	assert.Equal(t, "True", status)
	assert.Equal(t, nodecheck.ReasonMet, reason)
	assert.Contains(t, message, "on bare metal")
}

func TestCheckNamesEachRequirementTheNodeDoesNotMeet(t *testing.T) {
	for name, tc := range map[string]struct {
		change      func(fstest.MapFS, *nodecheck.Host, *nodecheck.Runtime)
		requirement string
		says        string
	}{
		"another architecture": {
			change:      func(_ fstest.MapFS, h *nodecheck.Host, _ *nodecheck.Runtime) { h.Machine = "aarch64" },
			requirement: "x86_64", says: "the node is aarch64",
		},
		"no /dev/kvm on a CPU with VT-x": {
			change:      func(root fstest.MapFS, _ *nodecheck.Host, _ *nodecheck.Runtime) { delete(root, "dev/kvm") },
			requirement: "/dev/kvm", says: "load kvm_intel",
		},
		"no /dev/kvm on a CPU without virtualization": {
			change: func(root fstest.MapFS, _ *nodecheck.Host, _ *nodecheck.Runtime) {
				delete(root, "dev/kvm")
				root["proc/cpuinfo"] = &fstest.MapFile{Data: []byte("flags\t\t: fpu sse\n")}
			},
			requirement: "/dev/kvm", says: "turn virtualization on in the firmware",
		},
		"/dev/kvm as a regular file": {
			change: func(root fstest.MapFS, _ *nodecheck.Host, _ *nodecheck.Runtime) {
				root["dev/kvm"] = &fstest.MapFile{Mode: 0o644}
			},
			requirement: "/dev/kvm", says: "not a character device",
		},
		"tun neither loaded nor installed": {
			change: func(root fstest.MapFS, _ *nodecheck.Host, _ *nodecheck.Runtime) {
				root["proc/modules"] = &fstest.MapFile{Data: []byte("kvm 1355776 0 - Live 0x0\n")}
			},
			requirement: "the kernel module tun", says: "/lib/modules/" + release,
		},
		"vhost_vsock not installed": {
			change: func(root fstest.MapFS, _ *nodecheck.Host, _ *nodecheck.Runtime) {
				delete(root, "lib/modules/"+release+"/modules.dep")
			},
			requirement: "the kernel module vhost_vsock", says: "modprobe vhost_vsock",
		},
		"the kernel's release unreadable": {
			change: func(root fstest.MapFS, _ *nodecheck.Host, _ *nodecheck.Runtime) {
				delete(root, "proc/sys/kernel/osrelease")
				root["proc/modules"] = &fstest.MapFile{Data: []byte("kvm 1 0 - Live 0x0\ntun 1 0 - Live 0x0\nvhost_vsock 1 0 - Live 0x0\n")}
			},
			requirement: "the kernel module nf_tables", says: "/proc/sys/kernel/osrelease",
		},
		"cgroup v1": {
			change: func(root fstest.MapFS, _ *nodecheck.Host, _ *nodecheck.Runtime) {
				delete(root, "sys/fs/cgroup/cgroup.controllers")
				root["sys/fs/cgroup/memory/memory.limit_in_bytes"] = &fstest.MapFile{Data: []byte("9223372036854771712\n")}
			},
			requirement: "cgroup v2", says: "systemd.unified_cgroup_hierarchy=1",
		},
		"containerd 1.7": {
			change:      func(_ fstest.MapFS, _ *nodecheck.Host, rt *nodecheck.Runtime) { rt.Version = "containerd://1.7.24~ds1" },
			requirement: "containerd 2", says: "the node runs containerd 1.7.24~ds1",
		},
		"CRI-O": {
			change:      func(_ fstest.MapFS, _ *nodecheck.Host, rt *nodecheck.Runtime) { rt.Version = "cri-o://1.31.2" },
			requirement: "containerd 2", says: "is cri-o://1.31.2, not containerd",
		},
		"no runtime version": {
			change:      func(_ fstest.MapFS, _ *nodecheck.Host, rt *nodecheck.Runtime) { rt.Version = "" },
			requirement: "containerd 2", says: "reports no container runtime version",
		},
		"a handler containerd does not serve": {
			change: func(_ fstest.MapFS, _ *nodecheck.Host, rt *nodecheck.Runtime) {
				rt.Handlers = []string{"runc", "mvmd-light"}
			},
			requirement: "the runtime handler mvmd-computer", says: "restart containerd",
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := goodNode()
			host := nodecheck.Host{Root: root, Machine: "x86_64"}
			rt := goodRuntime()
			tc.change(root, &host, rt)

			report := nodecheck.Check(host, rt)

			got := missing(report)
			require.Len(t, got, 1, "only the requirement changed fails: %v", got)
			assert.Contains(t, got[tc.requirement], tc.says)
			status, reason, message := report.Condition()
			assert.Equal(t, "False", status)
			assert.Equal(t, nodecheck.ReasonNotMet, reason)
			assert.Equal(t, tc.requirement+": "+got[tc.requirement], message)
		})
	}
}

func TestCheckAcceptsEveryContainerdTwoVersionSpelling(t *testing.T) {
	for _, v := range []string{"containerd://2.0.5", "containerd://v2.2.0", "containerd://2.0.4-k3s2", "containerd://3.0.0"} {
		rt := goodRuntime()
		rt.Version = v
		assert.Empty(t, missing(nodecheck.Check(nodecheck.Host{Root: goodNode(), Machine: "x86_64"}, rt)), v)
	}
}

func TestCheckLeavesTheHandlersOutWhereTheKubeletReportsNone(t *testing.T) {
	rt := goodRuntime()
	rt.Handlers = nil

	report := nodecheck.Check(nodecheck.Host{Root: goodNode(), Machine: "x86_64"}, rt)

	assert.Empty(t, missing(report))
	assert.Len(t, report.Results, 8)
}

func TestCheckWithoutTheNodeChecksTheHostAlone(t *testing.T) {
	report := nodecheck.Check(nodecheck.Host{Root: goodNode(), Machine: "x86_64"}, nil)

	assert.Len(t, report.Results, 7)
	for _, res := range report.Results {
		assert.NotEqual(t, "containerd 2", res.Requirement)
	}
}

func TestCheckReportsANestedNodeAsMetAndSlower(t *testing.T) {
	root := goodNode()
	root["proc/cpuinfo"] = &fstest.MapFile{Data: []byte("flags\t\t: fpu vmx hypervisor\n")}

	report := nodecheck.Check(nodecheck.Host{Root: root, Machine: "x86_64"}, goodRuntime())

	assert.Equal(t, hostapi.VirtualizationNested, report.Virtualization)
	status, _, message := report.Condition()
	assert.Equal(t, "True", status)
	assert.Contains(t, message, "nested virtualization")
}

func TestConditionJoinsEveryRequirementNotMet(t *testing.T) {
	root := goodNode()
	delete(root, "dev/kvm")
	delete(root, "sys/fs/cgroup/cgroup.controllers")

	_, _, message := nodecheck.Check(nodecheck.Host{Root: root, Machine: "x86_64"}, goodRuntime()).Condition()

	assert.Regexp(t, `^/dev/kvm: .*; cgroup v2: `, message)
}
