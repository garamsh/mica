// Package nodecheck checks a cluster node against the requirements of MICA's
// RuntimeClasses (ADR 0120 item 5) and reports them on the Node as the
// condition mica.garam.sh/NodeReady, which names each requirement the node
// does not meet.
package nodecheck

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"
)

// ConditionType is the Node condition the node agent writes.
const ConditionType = "mica.garam.sh/NodeReady"

// The condition's reasons.
const (
	ReasonMet    = "RequirementsMet"
	ReasonNotMet = "RequirementsNotMet"
)

// Modules are the kernel modules a node needs: KVM, the taps, the guest's
// vsock and micad's nftables table.
var Modules = []string{"kvm", "tun", "vhost_vsock", "nf_tables"}

// Handlers are the containerd runtime handlers of MICA's RuntimeClasses.
var Handlers = []string{"mica-light", "mica-computer"}

// Result is one requirement and, when the node does not meet it, what is
// missing and what meets it.
type Result struct {
	Requirement string
	Missing     string
}

// Met reports whether the node meets the requirement.
func (r Result) Met() bool { return r.Missing == "" }

// Host is what the check reads of the node's own system.
type Host struct {
	// Root is the host's file tree: dev/kvm, proc/modules, proc/cpuinfo,
	// proc/sys/kernel/osrelease, lib/modules and sys/fs/cgroup are read
	// under it.
	Root fs.FS
	// Machine is the kernel's machine name, uname -m.
	Machine string
}

// Runtime is what the kubelet reports of the node's container runtime on
// the Node: status.nodeInfo.containerRuntimeVersion, such as
// containerd://2.1.4, and the names of status.runtimeHandlers, which a
// kubelet and a runtime that do not report handlers leave empty.
type Runtime struct {
	Version  string
	Handlers []string
}

// The values of Report.Virtualization (naru ADR 0110 item 3).
const (
	VirtualizationMetal  = "metal"
	VirtualizationNested = "nested"
)

// Report is a check's results and how the node runs its VMs.
type Report struct {
	Results []Result
	// Virtualization is VirtualizationNested when the node is
	// itself a virtual machine, whose VMs run on nested virtualization, and
	// VirtualizationMetal otherwise.
	Virtualization string
}

// Met reports whether the node meets every requirement.
func (r Report) Met() bool {
	return !slices.ContainsFunc(r.Results, func(res Result) bool { return !res.Met() })
}

// Condition answers the condition's status, reason and message: True with
// how the node runs its VMs, or False naming each requirement not met and
// what is missing.
func (r Report) Condition() (status, reason, message string) {
	if r.Met() {
		how := "on bare metal"
		if r.Virtualization == VirtualizationNested {
			how = "in a virtual machine, on nested virtualization, which is slower than bare metal"
		}
		return "True", ReasonMet, "the node meets micad's requirements and runs its VMs " + how
	}
	var missing []string
	for _, res := range r.Results {
		if !res.Met() {
			missing = append(missing, res.Requirement+": "+res.Missing)
		}
	}
	return "False", ReasonNotMet, strings.Join(missing, "; ")
}

// Check reads the host and the runtime the kubelet reports and answers each
// requirement: x86_64, /dev/kvm, the kernel modules, cgroup v2, containerd 2
// and, where the kubelet reports runtime handlers, micad's two. A nil rt,
// where the Node could not be read, checks the host alone.
func Check(h Host, rt *Runtime) Report {
	c := checker{root: h.Root, modules: map[string]bool{}}
	c.readModules()
	results := []Result{
		architecture(h.Machine),
		c.kvm(),
	}
	for _, m := range Modules {
		results = append(results, c.module(m))
	}
	results = append(results, c.cgroupV2())
	if rt != nil {
		results = append(results, containerd(rt.Version))
		if len(rt.Handlers) > 0 {
			for _, name := range Handlers {
				results = append(results, handler(name, rt.Handlers))
			}
		}
	}
	return Report{Results: results, Virtualization: c.virtualization()}
}

type checker struct {
	root fs.FS
	// osRelease is the running kernel's release, empty when unreadable.
	osRelease string
	// modules holds the modules loaded, built in or installed for the
	// running kernel, with - written _.
	modules map[string]bool
}

func architecture(machine string) Result {
	const r = "x86_64"
	if machine == "x86_64" {
		return Result{Requirement: r}
	}
	return Result{r, fmt.Sprintf("the node is %s; MICA's packages and VMMs are built for x86_64 alone", machine)}
}

func (c *checker) kvm() Result {
	const r = "/dev/kvm"
	info, err := fs.Stat(c.root, "dev/kvm")
	switch {
	case err == nil && info.Mode()&fs.ModeCharDevice != 0:
		return Result{Requirement: r}
	case err == nil:
		return Result{r, "/dev/kvm is not a character device"}
	case !errors.Is(err, fs.ErrNotExist):
		return Result{r, "cannot read /dev/kvm: " + err.Error()}
	}
	switch c.cpuFlag("vmx", "svm") {
	case "vmx":
		return Result{r, "there is no /dev/kvm, and the CPU offers VT-x (vmx): load kvm_intel"}
	case "svm":
		return Result{r, "there is no /dev/kvm, and the CPU offers AMD-V (svm): load kvm_amd"}
	}
	return Result{r, "there is no /dev/kvm, and the CPU offers neither VT-x (vmx) nor AMD-V (svm): turn virtualization on in the firmware, or nested virtualization where the node is itself a virtual machine"}
}

// module answers whether the kernel has m: loaded, built in, or installed
// for the running kernel, which loads it on first use.
func (c *checker) module(m string) Result {
	r := "the kernel module " + m
	if c.modules[m] {
		return Result{Requirement: r}
	}
	if c.osRelease == "" {
		return Result{r, m + " is not loaded, and the kernel's release cannot be read from /proc/sys/kernel/osrelease to look for it under /lib/modules"}
	}
	return Result{r, fmt.Sprintf("%s is neither loaded, built in, nor installed under /lib/modules/%s: install the kernel's modules, or load it with modprobe %s", m, c.osRelease, m)}
}

// readModules notes the modules loaded and those built in or installed for
// the running kernel; a file that cannot be read adds none.
func (c *checker) readModules() {
	add := func(name string) { c.modules[strings.ReplaceAll(name, "-", "_")] = true }
	if b, err := fs.ReadFile(c.root, "proc/modules"); err == nil {
		for line := range strings.Lines(string(b)) {
			if f := strings.Fields(line); len(f) > 0 {
				add(f[0])
			}
		}
	}
	b, err := fs.ReadFile(c.root, "proc/sys/kernel/osrelease")
	if err != nil {
		return
	}
	c.osRelease = strings.TrimSpace(string(b))
	if c.osRelease == "" || strings.Contains(c.osRelease, "/") {
		c.osRelease = ""
		return
	}
	for _, list := range []string{"modules.builtin", "modules.dep"} {
		b, err := fs.ReadFile(c.root, "lib/modules/"+c.osRelease+"/"+list)
		if err != nil {
			continue
		}
		for line := range strings.Lines(string(b)) {
			path, _, _ := strings.Cut(strings.TrimSpace(line), ":")
			base := path[strings.LastIndex(path, "/")+1:]
			if name, _, ok := strings.Cut(base, ".ko"); ok {
				add(name)
			}
		}
	}
}

// cgroupV2 answers whether /sys/fs/cgroup is the unified hierarchy, whose
// root holds cgroup.controllers; the v1 and hybrid layouts' tmpfs there
// holds none.
func (c *checker) cgroupV2() Result {
	const r = "cgroup v2"
	_, err := fs.Stat(c.root, "sys/fs/cgroup/cgroup.controllers")
	switch {
	case err == nil:
		return Result{Requirement: r}
	case errors.Is(err, fs.ErrNotExist):
		return Result{r, "/sys/fs/cgroup holds no cgroup.controllers, so it is the cgroup v1 or hybrid layout: boot with systemd.unified_cgroup_hierarchy=1"}
	}
	return Result{r, "cannot read /sys/fs/cgroup/cgroup.controllers: " + err.Error()}
}

// containerd answers whether the runtime the kubelet reports is containerd
// of major version 2 or later.
func containerd(version string) Result {
	const r = "containerd 2"
	if version == "" {
		return Result{r, "the Node reports no container runtime version"}
	}
	name, v, ok := strings.Cut(version, "://")
	if !ok || name != "containerd" {
		return Result{r, fmt.Sprintf("the node's container runtime is %s, not containerd", version)}
	}
	digits, _, _ := strings.Cut(strings.TrimPrefix(v, "v"), ".")
	major, err := strconv.Atoi(digits)
	if err != nil {
		return Result{r, fmt.Sprintf("the container runtime version %s is not one this check reads", version)}
	}
	if major < 2 {
		return Result{r, fmt.Sprintf("the node runs containerd %s; MICA's shim and runtime handlers need containerd 2", v)}
	}
	return Result{Requirement: r}
}

// handler answers whether containerd serves the runtime handler name.
func handler(name string, served []string) Result {
	r := "the runtime handler " + name
	if slices.Contains(served, name) {
		return Result{Requirement: r}
	}
	return Result{r, "containerd does not serve it: install the mica-node package or the Talos extension mica-shim, and restart containerd"}
}

// virtualization is nested when a processor's flags include hypervisor,
// which a CPU running under a hypervisor reports (naru ADR 0110 item 3).
func (c *checker) virtualization() string {
	if c.cpuFlag("hypervisor") != "" {
		return VirtualizationNested
	}
	return VirtualizationMetal
}

// cpuFlag answers the first of flags that /proc/cpuinfo lists, or empty.
func (c *checker) cpuFlag(flags ...string) string {
	b, err := fs.ReadFile(c.root, "proc/cpuinfo")
	if err != nil {
		return ""
	}
	for line := range strings.Lines(string(b)) {
		name, value, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(name) != "flags" {
			continue
		}
		have := strings.Fields(value)
		for _, f := range flags {
			if slices.Contains(have, f) {
				return f
			}
		}
	}
	return ""
}
