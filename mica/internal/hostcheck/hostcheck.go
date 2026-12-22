// Package hostcheck checks a host against the conditions its kernel, its network settings and
// micad's image cache meet for naru to run on it (naru ADR 0143 item 1, ADR 0087), and names each
// one that is unmet with what meets it.
package hostcheck

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"strconv"
	"strings"
)

// Result is one condition and, when the host does not meet it, what is missing and what meets it.
type Result struct {
	Condition string
	// Missing is empty when the host meets the condition.
	Missing string
	// Warning, on a met condition, is what the host meets it with that is weaker than the
	// default, such as an image cache checked by a digest taken at pull (ADR 0171 item 6).
	Warning string
}

// Met reports whether the host meets the condition.
func (r Result) Met() bool { return r.Missing == "" }

// The release, Landlock ABI and cgroup controllers ADR 0143 item 1 names.
const (
	minMajor, minMinor = 6, 12
	minLandlockABI     = 6
)

var cgroupControllers = []string{"memory", "pids", "cpu"}

// symbol is a kernel configuration option and, for a tristate one, the module it builds.
type symbol struct{ option, module string }

// ImageCache is the image cache of micad whose state directory is stateDir: images under it
// (image.md §Layout), the one directory of it that needs fs-verity (ADR 0008).
func ImageCache(stateDir string) string { return path.Join(stateDir, "images") }

// Integrity is the image_store.integrity of micad's configuration (ADR 0171).
type Integrity string

const (
	// FSVerity is the default: the image cache holds fs-verity files (ADR 0008).
	FSVerity Integrity = "fs-verity"
	// DigestAtPull is the operator's choice on a node whose kernel has no fs-verity.
	DigestAtPull Integrity = "digest-at-pull"
)

// Valid reports whether i is one of the two modes.
func (i Integrity) Valid() bool { return i == FSVerity || i == DigestAtPull }

// DigestAtPullWarning is what an image cache checked by a digest taken at pull does not guard
// against (ADR 0171 item 4).
const DigestAtPullWarning = `image_store.integrity is "digest-at-pull", so no check covers a read: a block changed on disk after micad's check before a boot, by a disk fault or by anyone with root on the host, reaches the guest unnoticed, and root can restore a file's modification time (ADR 0171 item 4); on a kernel built with CONFIG_FS_VERITY and an image cache that holds fs-verity files, leave image_store.integrity at "fs-verity" for the kernel to check every read`

// KVM is the condition of /dev/kvm, which a host without virtualization can never meet.
const KVM = "/dev/kvm (KVM with VT-x or AMD-V)"

// ImageCacheCondition is the condition of the image cache of micad whose state directory is
// stateDir, which mica host image-cache meets on a host whose file system takes no fs-verity.
func ImageCacheCondition(stateDir string) string {
	return fmt.Sprintf("micad's image cache %s on a file system with fs-verity", ImageCache(stateDir))
}

// DigestAtPullCondition is the condition of the image cache of micad whose state directory is
// stateDir under image_store.integrity "digest-at-pull", which any file system meets (ADR 0171).
func DigestAtPullCondition(stateDir string) string {
	return fmt.Sprintf("micad's image cache %s, checked by a digest taken at pull", ImageCache(stateDir))
}

// Check reads the host whose file tree is root (os.DirFS("/") for the running one) and whose
// kernel is k, and returns every condition in ADR 0143's order, met or not, with IPv4 forwarding
// after NAT (ADR 0087). stateDir is micad's state directory and integrity the image_store.integrity
// of its configuration. Under FSVerity Check makes and removes one file in its image cache, or in
// the nearest ancestor of it that exists, to learn whether its file system takes fs-verity; under
// DigestAtPull it reports the image cache met with a warning (ADR 0171 item 6).
func Check(root fs.FS, k Kernel, stateDir string, integrity Integrity) []Result {
	h := newHost(root, k)
	return []Result{
		h.release(),
		h.landlock(),
		h.cgroupV2(),
		h.controllers(),
		h.feature("nf_tables", symbol{"CONFIG_NF_TABLES", "nf_tables"}),
		h.feature("nf_tables' netdev family", symbol{"CONFIG_NF_TABLES_NETDEV", ""}),
		h.feature("nf_tables' inet family", symbol{"CONFIG_NF_TABLES_INET", ""}),
		h.feature("connection tracking", symbol{"CONFIG_NF_CONNTRACK", "nf_conntrack"}, symbol{"CONFIG_NFT_CT", "nft_ct"}),
		h.feature("NAT", symbol{"CONFIG_NF_NAT", "nf_nat"}, symbol{"CONFIG_NFT_NAT", "nft_nat"}, symbol{"CONFIG_NFT_MASQ", "nft_masq"}),
		h.forwarding(),
		h.kvm(),
		h.feature("tun", symbol{"CONFIG_TUN", "tun"}),
		h.feature("WireGuard", symbol{"CONFIG_WIREGUARD", "wireguard"}),
		h.imageCache(stateDir, integrity),
	}
}

// host is what Check has read of the host so far.
type host struct {
	root      fs.FS
	kernel    Kernel
	osRelease string
	// distribution is the ID and VERSION_ID of os-release, such as ubuntu 24.04, or empty.
	distribution string
	// config is the kernel's configuration, CONFIG_X to its value; configErr is why it could not
	// be read.
	config    map[string]string
	configErr error
	// modules is every module loaded or installed for the running kernel, with _ for -.
	modules map[string]bool
}

func newHost(root fs.FS, k Kernel) *host {
	h := &host{root: root, kernel: k, modules: map[string]bool{}}
	if b, err := fs.ReadFile(root, "proc/sys/kernel/osrelease"); err == nil {
		h.osRelease = strings.TrimSpace(string(b))
	}
	h.config, h.configErr = h.readConfig()
	h.readModules()
	h.distribution = readDistribution(root)
	return h
}

// readDistribution is the ID and VERSION_ID of /etc/os-release, or of /usr/lib/os-release where the
// first is absent, joined by a space, and empty where neither can be read.
func readDistribution(root fs.FS) string {
	b, err := fs.ReadFile(root, "etc/os-release")
	if err != nil {
		if b, err = fs.ReadFile(root, "usr/lib/os-release"); err != nil {
			return ""
		}
	}
	fields := map[string]string{}
	for line := range strings.Lines(string(b)) {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			fields[k] = strings.Trim(v, `"'`)
		}
	}
	if fields["ID"] == "" {
		return ""
	}
	return strings.TrimSpace(fields["ID"] + " " + fields["VERSION_ID"])
}

// newerKernel says what boots a kernel of Linux 6.12 or later: on Ubuntu 24.04, whose
// general-availability kernel is 6.8, the HWE kernel, which is 6.14 from 24.04.3 on; elsewhere the
// distribution's default kernel.
func (h *host) newerKernel() string {
	if h.distribution == "ubuntu 24.04" {
		return "on Ubuntu 24.04, install the HWE kernel, apt install linux-generic-hwe-24.04 (Linux 6.14 or later from 24.04.3 on), and boot it"
	}
	return fmt.Sprintf("boot a %d.%d or later kernel, such as the default kernel of a distribution naru supports", minMajor, minMinor)
}

func (h *host) release() Result {
	c := fmt.Sprintf("Linux %d.%d or later", minMajor, minMinor)
	if h.osRelease == "" {
		return Result{Condition: c, Missing: "cannot read /proc/sys/kernel/osrelease"}
	}
	major, minor, ok := parseRelease(h.osRelease)
	if !ok {
		return Result{Condition: c, Missing: fmt.Sprintf("the kernel release %q does not start with <major>.<minor>", h.osRelease)}
	}
	if major < minMajor || major == minMajor && minor < minMinor {
		return Result{Condition: c, Missing: fmt.Sprintf("the kernel is %s: %s", h.osRelease, h.newerKernel())}
	}
	return Result{Condition: c}
}

func parseRelease(r string) (major, minor int, ok bool) {
	ma, rest, found := strings.Cut(r, ".")
	if !found {
		return 0, 0, false
	}
	end := strings.IndexFunc(rest, func(c rune) bool { return c < '0' || c > '9' })
	if end == -1 {
		end = len(rest)
	}
	major, err1 := strconv.Atoi(ma)
	minor, err2 := strconv.Atoi(rest[:end])
	return major, minor, err1 == nil && err2 == nil
}

// landlock names one cause for a kernel without Landlock ABI 6 in force: a kernel built without
// Landlock, which no boot parameter mends; Landlock left out of the active LSM list; or an ABI
// older than 6, which lacks the scoping micad's supervisor confines each VMM with.
func (h *host) landlock() Result {
	c := fmt.Sprintf("Landlock ABI %d or later, with landlock in the active LSM list", minLandlockABI)
	lsms, lsmErr := fs.ReadFile(h.root, "sys/kernel/security/lsm")
	list := strings.TrimSpace(string(lsms))
	unlisted := lsmErr == nil && !slices.Contains(strings.Split(list, ","), "landlock")
	abi, err := h.kernel.LandlockABI()
	switch {
	case err != nil:
		return Result{Condition: c, Missing: "cannot read the Landlock ABI: " + err.Error()}
	case abi == 0 && h.configErr == nil && h.config["CONFIG_SECURITY_LANDLOCK"] != "y":
		return Result{Condition: c, Missing: "the kernel is built without CONFIG_SECURITY_LANDLOCK, so no lsm= boot parameter turns Landlock on: boot a kernel built with it"}
	case abi == 0 && unlisted:
		return Result{Condition: c, Missing: fmt.Sprintf("the active LSM list is %q: add landlock to the lsm= boot parameter, lsm=%s,landlock", list, list)}
	case abi == 0:
		return Result{Condition: c, Missing: "the kernel offers no Landlock: boot with landlock in the lsm= boot parameter, on a kernel built with CONFIG_SECURITY_LANDLOCK"}
	case abi < minLandlockABI:
		return Result{Condition: c, Missing: fmt.Sprintf("the kernel reports Landlock ABI %d, which lacks ABI %d's scoping of abstract Unix sockets and signals that micad's supervisor confines each VMM with, so micad refuses to start: %s", abi, minLandlockABI, h.newerKernel())}
	}
	return Result{Condition: c}
}

// forwarding reads IPv4 forwarding, which micad needs for the IPv4 prefix of its configuration and
// refuses to start without (ADR 0087 item 2).
func (h *host) forwarding() Result {
	const c = "IPv4 forwarding, net.ipv4.ip_forward = 1"
	b, err := fs.ReadFile(h.root, "proc/sys/net/ipv4/ip_forward")
	if err != nil {
		return Result{Condition: c, Missing: "cannot read /proc/sys/net/ipv4/ip_forward: " + err.Error()}
	}
	if v := strings.TrimSpace(string(b)); v != "1" {
		return Result{Condition: c, Missing: fmt.Sprintf("/proc/sys/net/ipv4/ip_forward reads %q: the micad package's %s sets it at boot, unless a file of /etc/sysctl.d sets it back; apply it now with /usr/lib/systemd/systemd-sysctl %s", v, SysctlFile, path.Base(SysctlFile))}
	}
	return Result{Condition: c}
}

func (h *host) cgroupV2() Result {
	const c = "cgroup v2 as the unified hierarchy at /sys/fs/cgroup"
	info, err := fs.ReadFile(h.root, "proc/self/mountinfo")
	if err != nil {
		return Result{Condition: c, Missing: "cannot read /proc/self/mountinfo: " + err.Error()}
	}
	fsType := ""
	sc := bufio.NewScanner(bytes.NewReader(info))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		sep := slices.Index(f, "-")
		if sep < 5 || sep+1 >= len(f) || f[4] != "/sys/fs/cgroup" {
			continue
		}
		fsType = f[sep+1] // a later mount on the same point hides an earlier one
	}
	switch fsType {
	case "cgroup2":
		return Result{Condition: c}
	case "":
		return Result{Condition: c, Missing: "nothing is mounted at /sys/fs/cgroup: mount cgroup2 there, as systemd does"}
	default:
		return Result{Condition: c, Missing: fmt.Sprintf("/sys/fs/cgroup is %s, the cgroup v1 or hybrid layout: boot with systemd.unified_cgroup_hierarchy=1", fsType)}
	}
}

func (h *host) controllers() Result {
	c := "the cgroup controllers " + strings.Join(cgroupControllers, ", ")
	b, err := fs.ReadFile(h.root, "sys/fs/cgroup/cgroup.controllers")
	if errors.Is(err, fs.ErrNotExist) {
		return Result{Condition: c, Missing: "there is no /sys/fs/cgroup/cgroup.controllers, which cgroup v2 has"}
	}
	if err != nil {
		return Result{Condition: c, Missing: "cannot read /sys/fs/cgroup/cgroup.controllers: " + err.Error()}
	}
	have := strings.Fields(string(b))
	var missing []string
	for _, ctl := range cgroupControllers {
		if !slices.Contains(have, ctl) {
			missing = append(missing, ctl)
		}
	}
	if len(missing) > 0 {
		return Result{Condition: c, Missing: fmt.Sprintf("the root cgroup offers no %s: boot without cgroup_disable= for it, on a kernel built with it (some kernels need cgroup_enable=)", strings.Join(missing, ", "))}
	}
	return Result{Condition: c}
}

// feature checks options of the kernel's configuration: each built in, or a module that is
// loaded or installed for the running kernel.
func (h *host) feature(c string, needs ...symbol) Result {
	if h.configErr != nil {
		return Result{Condition: c, Missing: h.configErr.Error()}
	}
	var missing []string
	for _, s := range needs {
		switch v := h.config[s.option]; {
		case v == "y":
		case v == "m" && h.modules[s.module]:
		case v == "m":
			missing = append(missing, fmt.Sprintf("%s=m, and the module %s is neither loaded nor installed under /lib/modules/%s: install the kernel's modules", s.option, s.module, h.osRelease))
		default:
			missing = append(missing, fmt.Sprintf("the kernel is built without %s: boot a kernel built with it, such as the default kernel of a distribution naru supports", s.option))
		}
	}
	return Result{Condition: c, Missing: strings.Join(missing, "; ")}
}

// readConfig reads the running kernel's configuration from where the kernel or the distribution
// puts it.
func (h *host) readConfig() (map[string]string, error) {
	paths := []string{"proc/config.gz"}
	if h.osRelease != "" {
		paths = append(paths, "boot/config-"+h.osRelease, "lib/modules/"+h.osRelease+"/config")
	}
	for _, p := range paths {
		b, err := fs.ReadFile(h.root, p)
		if err != nil {
			continue
		}
		if strings.HasSuffix(p, ".gz") {
			if b, err = gunzip(b); err != nil {
				continue
			}
		}
		config := map[string]string{}
		for line := range strings.Lines(string(b)) {
			if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok && strings.HasPrefix(k, "CONFIG_") {
				config[k] = v
			}
		}
		return config, nil
	}
	return nil, fmt.Errorf("cannot read the kernel's configuration from /%s: load the configs module or install the kernel's config file", strings.Join(paths, ", /"))
}

func gunzip(b []byte) ([]byte, error) {
	r, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

// readModules notes the loaded modules and those installed for the running kernel; a file that
// cannot be read adds none.
func (h *host) readModules() {
	add := func(name string) { h.modules[strings.ReplaceAll(name, "-", "_")] = true }
	if b, err := fs.ReadFile(h.root, "proc/modules"); err == nil {
		for line := range strings.Lines(string(b)) {
			if f := strings.Fields(line); len(f) > 0 {
				add(f[0])
			}
		}
	}
	if h.osRelease == "" {
		return
	}
	for _, list := range []string{"modules.dep", "modules.builtin"} {
		b, err := fs.ReadFile(h.root, "lib/modules/"+h.osRelease+"/"+list)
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

func (h *host) kvm() Result {
	const c = KVM
	info, err := fs.Stat(h.root, "dev/kvm")
	if err == nil && info.Mode()&fs.ModeCharDevice != 0 {
		return Result{Condition: c}
	}
	if err == nil {
		return Result{Condition: c, Missing: "/dev/kvm is not a character device"}
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return Result{Condition: c, Missing: "cannot read /dev/kvm: " + err.Error()}
	}
	switch h.cpuVirtualization() {
	case "vmx":
		return Result{Condition: c, Missing: "there is no /dev/kvm, and the CPU offers VT-x (vmx): load kvm_intel, on a kernel built with CONFIG_KVM_INTEL"}
	case "svm":
		return Result{Condition: c, Missing: "there is no /dev/kvm, and the CPU offers AMD-V (svm): load kvm_amd, on a kernel built with CONFIG_KVM_AMD"}
	default:
		return Result{Condition: c, Missing: "there is no /dev/kvm, and the CPU offers neither VT-x (vmx) nor AMD-V (svm) to this kernel: turn virtualization on in the firmware, or nested virtualization where the host is itself a virtual machine"}
	}
}

// cpuVirtualization is vmx or svm when /proc/cpuinfo lists that flag, and empty otherwise.
func (h *host) cpuVirtualization() string {
	b, err := fs.ReadFile(h.root, "proc/cpuinfo")
	if err != nil {
		return ""
	}
	for line := range strings.Lines(string(b)) {
		name, flags, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(name) != "flags" {
			continue
		}
		f := strings.Fields(flags)
		for _, v := range []string{"vmx", "svm"} {
			if slices.Contains(f, v) {
				return v
			}
		}
	}
	return ""
}

// SysctlFile is the sysctl.d file the micad package installs to turn IPv4 forwarding on.
const SysctlFile = "/usr/lib/sysctl.d/60-mica.conf"

func (h *host) imageCache(stateDir string, integrity Integrity) Result {
	if integrity == DigestAtPull {
		return Result{Condition: DigestAtPullCondition(stateDir), Warning: DigestAtPullWarning}
	}
	dir, c := ImageCache(stateDir), ImageCacheCondition(stateDir)
	f, err := h.kernel.FileSystem(dir)
	if err != nil {
		return Result{Condition: c, Missing: "cannot read its file system: " + err.Error()}
	}
	where := dir
	if f.Dir != dir {
		where = fmt.Sprintf("%s (read at %s, the nearest directory that exists)", dir, f.Dir)
	}
	// A file system of its own in a file, which any host file system holds (ADR 0087 item 1).
	inFile := "put the image cache on an ext4 with the verity feature in a file, as mica host image-cache does for the state directory " + DefaultStateDir
	switch f.Type {
	case "ext4", "f2fs", "btrfs":
	case "xfs":
		return Result{Condition: c, Missing: fmt.Sprintf("%s is on XFS, which has no fs-verity: %s", where, inFile)}
	default:
		return Result{Condition: c, Missing: fmt.Sprintf("%s is on %s, which is none of ext4, f2fs and btrfs: %s", where, f.Type, inFile)}
	}
	ok, err := h.kernel.VerityEnables(f.Dir)
	switch {
	case err != nil:
		return Result{Condition: c, Missing: fmt.Sprintf("cannot tell whether %s takes fs-verity: %v", where, err)}
	case ok:
		return Result{Condition: c}
	case f.Type == "ext4":
		return Result{Condition: c, Missing: fmt.Sprintf("%s is on ext2, ext3 or ext4 without the verity feature: %s, or turn the feature on with tune2fs -O verity on the unmounted device, on a kernel built with CONFIG_FS_VERITY", where, inFile)}
	case f.Type == "f2fs":
		return Result{Condition: c, Missing: fmt.Sprintf("%s is on f2fs without the verity feature: %s, or make the file system with mkfs.f2fs -O verity, on a kernel built with CONFIG_FS_VERITY", where, inFile)}
	default:
		return Result{Condition: c, Missing: fmt.Sprintf("%s is on btrfs and takes no fs-verity: boot a kernel built with CONFIG_FS_VERITY", where)}
	}
}

// DefaultStateDir is the state directory of the packages' configuration template, whose image
// cache the micad package's mount unit mounts from a file when there is one (ADR 0087 item 1).
const DefaultStateDir = "/var/lib/mica"
