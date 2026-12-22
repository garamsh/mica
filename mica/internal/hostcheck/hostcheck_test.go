package hostcheck_test

import (
	"bytes"
	"compress/gzip"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/mica/internal/hostcheck"
)

const (
	release    = "6.12.57+deb13-amd64"
	stateDir   = "/var/lib/mica"
	imageCache = "/var/lib/mica/images"
	cacheCond  = "micad's image cache /var/lib/mica/images on a file system with fs-verity"
	landlockC  = "Landlock ABI 6 or later, with landlock in the active LSM list"
)

// fitConfig is the part of a Debian 13 kernel's configuration the check reads.
const fitConfig = `# Linux/x86 6.12.57 Kernel Configuration
CONFIG_NF_TABLES=m
CONFIG_NF_TABLES_INET=y
CONFIG_NF_TABLES_NETDEV=y
CONFIG_NF_CONNTRACK=m
CONFIG_NFT_CT=m
CONFIG_NF_NAT=m
CONFIG_NFT_NAT=m
CONFIG_NFT_MASQ=m
CONFIG_TUN=m
CONFIG_WIREGUARD=m
CONFIG_SECURITY_LANDLOCK=y
# CONFIG_IKCONFIG is not set
`

const fitModulesDep = `kernel/net/netfilter/nf_tables.ko.xz: kernel/lib/libcrc32c.ko.xz
kernel/net/netfilter/nf_conntrack.ko.xz: kernel/lib/libcrc32c.ko.xz
kernel/net/netfilter/nft_ct.ko.xz: kernel/net/netfilter/nf_tables.ko.xz
kernel/net/netfilter/nf_nat.ko.xz: kernel/net/netfilter/nf_conntrack.ko.xz
kernel/net/netfilter/nft_nat.ko.xz: kernel/net/netfilter/nf_nat.ko.xz
kernel/net/netfilter/nft_masq.ko.xz: kernel/net/netfilter/nf_nat.ko.xz
kernel/drivers/net/tun.ko.xz:
kernel/drivers/net/wireguard/wireguard.ko.xz: kernel/net/ipv4/udp_tunnel.ko.xz
`

const fitMountinfo = `22 1 259:2 / / rw,relatime shared:1 - ext4 /dev/vda2 rw
25 22 0:22 / /sys rw,nosuid,nodev,noexec,relatime shared:7 - sysfs sysfs rw
29 25 0:26 / /sys/fs/cgroup rw,nosuid,nodev,noexec,relatime shared:9 - cgroup2 cgroup2 rw,nsdelegate,memory_recursiveprot
`

// fixture is a host and its kernel; fit returns one that meets every condition.
type fixture struct {
	root   fstest.MapFS
	kernel *fakeKernel
}

func fit() fixture {
	file := func(s string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(s)} }
	return fixture{
		root: fstest.MapFS{
			"proc/sys/kernel/osrelease":               file(release + "\n"),
			"sys/kernel/security/lsm":                 file("lockdown,capability,landlock,yama,apparmor"),
			"proc/self/mountinfo":                     file(fitMountinfo),
			"sys/fs/cgroup/cgroup.controllers":        file("cpuset cpu io memory hugetlb pids rdma misc\n"),
			"boot/config-" + release:                  file(fitConfig),
			"lib/modules/" + release + "/modules.dep": file(fitModulesDep),
			"dev/kvm":                      {Mode: fs.ModeDevice | fs.ModeCharDevice | 0o660},
			"proc/cpuinfo":                 file("processor\t: 0\nflags\t\t: fpu vme de pse vmx sse sse2\n"),
			"proc/sys/net/ipv4/ip_forward": file("1\n"),
			"etc/os-release":               file("PRETTY_NAME=\"Debian GNU/Linux 13 (trixie)\"\nID=debian\nVERSION_ID=\"13\"\n"),
		},
		kernel: &fakeKernel{abi: 6, fs: hostcheck.FileSystem{Dir: imageCache, Type: "ext4"}, verity: true},
	}
}

type fakeKernel struct {
	abi        int
	fs         hostcheck.FileSystem
	verity     bool
	verityDirs []string
}

func (k *fakeKernel) LandlockABI() (int, error) { return k.abi, nil }

func (k *fakeKernel) FileSystem(string) (hostcheck.FileSystem, error) { return k.fs, nil }

func (k *fakeKernel) VerityEnables(dir string) (bool, error) {
	k.verityDirs = append(k.verityDirs, dir)
	return k.verity, nil
}

func (f fixture) check() []hostcheck.Result {
	return hostcheck.Check(f.root, f.kernel, stateDir, hostcheck.FSVerity)
}

// unmet is the conditions the results do not meet, each with what is missing.
func unmet(results []hostcheck.Result) map[string]string {
	m := map[string]string{}
	for _, r := range results {
		if !r.Met() {
			m[r.Condition] = r.Missing
		}
	}
	return m
}

func setConfig(f fixture, option, value string) {
	lines := strings.Split(fitConfig, "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, option+"=") {
			lines[i] = option + "=" + value
			if value == "" {
				lines[i] = "# " + option + " is not set"
			}
		}
	}
	f.root["boot/config-"+release] = &fstest.MapFile{Data: []byte(strings.Join(lines, "\n"))}
}

// setRelease makes the running kernel r, with the fit kernel's configuration and modules.
func setRelease(f fixture, r string) {
	f.root["proc/sys/kernel/osrelease"] = &fstest.MapFile{Data: []byte(r + "\n")}
	f.root["boot/config-"+r] = f.root["boot/config-"+release]
	f.root["lib/modules/"+r+"/modules.dep"] = f.root["lib/modules/"+release+"/modules.dep"]
}

func TestCheck_AFitHostMeetsEveryCondition(t *testing.T) {
	f := fit()
	results := f.check()

	assert.Len(t, results, 14, "ADR 0143 item 1's conditions and ADR 0087's IPv4 forwarding, one result each")
	assert.Empty(t, unmet(results))
	assert.Equal(t, []string{imageCache}, f.kernel.verityDirs, "fs-verity is tried in the image cache")
}

// TestCheck_NamesTheOneConditionAHostMisses takes one thing away from a fit host per case. Each
// case checks the fit host first, so the refusal is the change's and not the fixture's.
func TestCheck_NamesTheOneConditionAHostMisses(t *testing.T) {
	tests := []struct {
		name      string
		change    func(f fixture)
		condition string
		missing   string
	}{
		{"a kernel older than 6.12", func(f fixture) { setRelease(f, "6.11.9-generic") },
			"Linux 6.12 or later", "the kernel is 6.11.9-generic"},
		{"a kernel 5.19", func(f fixture) { setRelease(f, "5.19.0") },
			"Linux 6.12 or later", "the kernel is 5.19.0"},
		{"landlock not in the LSM list", func(f fixture) {
			f.root["sys/kernel/security/lsm"] = &fstest.MapFile{Data: []byte("lockdown,capability,yama,apparmor\n")}
			f.kernel.abi = 0
		}, landlockC, "lsm=lockdown,capability,yama,apparmor,landlock"},
		{"no Landlock and no LSM list to read", func(f fixture) {
			delete(f.root, "sys/kernel/security/lsm")
			f.kernel.abi = 0
		}, landlockC, "the kernel offers no Landlock"},
		{"Landlock ABI 5", func(f fixture) { f.kernel.abi = 5 },
			landlockC, "the kernel reports Landlock ABI 5, which lacks ABI 6's scoping of abstract Unix sockets and signals that micad's supervisor confines each VMM with, so micad refuses to start: boot a 6.12 or later kernel"},
		{"a kernel built without Landlock", func(f fixture) {
			setConfig(f, "CONFIG_SECURITY_LANDLOCK", "")
			f.root["sys/kernel/security/lsm"] = &fstest.MapFile{Data: []byte("lockdown,capability,yama,selinux,bpf\n")}
			f.kernel.abi = 0
		}, landlockC, "the kernel is built without CONFIG_SECURITY_LANDLOCK, so no lsm= boot parameter turns Landlock on"},
		{"IPv4 forwarding off", func(f fixture) {
			f.root["proc/sys/net/ipv4/ip_forward"] = &fstest.MapFile{Data: []byte("0\n")}
		}, "IPv4 forwarding, net.ipv4.ip_forward = 1", "reads \"0\": the micad package's /usr/lib/sysctl.d/60-mica.conf sets it at boot"},
		{"cgroup v1 or hybrid at /sys/fs/cgroup", func(f fixture) {
			f.root["proc/self/mountinfo"] = &fstest.MapFile{Data: []byte(strings.Replace(fitMountinfo, "- cgroup2 cgroup2", "- tmpfs tmpfs", 1))}
		}, "cgroup v2 as the unified hierarchy at /sys/fs/cgroup", "systemd.unified_cgroup_hierarchy=1"},
		{"the hybrid layout, cgroup2 below /sys/fs/cgroup", func(f fixture) {
			hybrid := strings.Replace(fitMountinfo, "- cgroup2 cgroup2", "- tmpfs tmpfs", 1) +
				"30 29 0:27 / /sys/fs/cgroup/unified rw,nosuid shared:10 - cgroup2 cgroup2 rw\n"
			f.root["proc/self/mountinfo"] = &fstest.MapFile{Data: []byte(hybrid)}
		}, "cgroup v2 as the unified hierarchy at /sys/fs/cgroup", "/sys/fs/cgroup is tmpfs"},
		{"no memory controller", func(f fixture) {
			f.root["sys/fs/cgroup/cgroup.controllers"] = &fstest.MapFile{Data: []byte("cpuset cpu io pids\n")}
		}, "the cgroup controllers memory, pids, cpu", "offers no memory"},
		{"no nf_tables", func(f fixture) { setConfig(f, "CONFIG_NF_TABLES", "") },
			"nf_tables", "built without CONFIG_NF_TABLES"},
		{"no netdev family", func(f fixture) { setConfig(f, "CONFIG_NF_TABLES_NETDEV", "") },
			"nf_tables' netdev family", "built without CONFIG_NF_TABLES_NETDEV"},
		{"no inet family", func(f fixture) { setConfig(f, "CONFIG_NF_TABLES_INET", "") },
			"nf_tables' inet family", "built without CONFIG_NF_TABLES_INET"},
		{"a conntrack module that is not installed", func(f fixture) {
			f.root["lib/modules/"+release+"/modules.dep"] = &fstest.MapFile{Data: []byte(strings.Replace(fitModulesDep, "nft_ct.ko.xz", "nft_ct_gone.ko.xz", 1))}
		}, "connection tracking", "CONFIG_NFT_CT=m, and the module nft_ct is neither loaded nor installed"},
		{"no masquerade", func(f fixture) { setConfig(f, "CONFIG_NFT_MASQ", "") },
			"NAT", "built without CONFIG_NFT_MASQ"},
		{"no /dev/kvm on a VT-x CPU", func(f fixture) { delete(f.root, "dev/kvm") },
			"/dev/kvm (KVM with VT-x or AMD-V)", "load kvm_intel"},
		{"no /dev/kvm on an AMD-V CPU", func(f fixture) {
			delete(f.root, "dev/kvm")
			f.root["proc/cpuinfo"] = &fstest.MapFile{Data: []byte("flags\t\t: fpu svm sse\n")}
		}, "/dev/kvm (KVM with VT-x or AMD-V)", "load kvm_amd"},
		{"no /dev/kvm on a CPU without virtualization", func(f fixture) {
			delete(f.root, "dev/kvm")
			f.root["proc/cpuinfo"] = &fstest.MapFile{Data: []byte("flags\t\t: fpu sse\n")}
		}, "/dev/kvm (KVM with VT-x or AMD-V)", "turn virtualization on in the firmware"},
		{"a /dev/kvm that is a plain file", func(f fixture) { f.root["dev/kvm"] = &fstest.MapFile{} },
			"/dev/kvm (KVM with VT-x or AMD-V)", "not a character device"},
		{"no tun", func(f fixture) { setConfig(f, "CONFIG_TUN", "") },
			"tun", "built without CONFIG_TUN"},
		{"no WireGuard", func(f fixture) { setConfig(f, "CONFIG_WIREGUARD", "") },
			"WireGuard", "built without CONFIG_WIREGUARD"},
		{"an image cache on XFS", func(f fixture) { f.kernel.fs.Type = "xfs" },
			cacheCond, "is on XFS, which has no fs-verity: put the image cache on an ext4 with the verity feature in a file, as mica host image-cache does"},
		{"an image cache on tmpfs", func(f fixture) { f.kernel.fs.Type = "tmpfs" },
			cacheCond, "is on tmpfs"},
		{"ext4 without verity, read at the nearest directory", func(f fixture) {
			f.kernel.fs.Dir, f.kernel.verity = "/var/lib", false
		}, cacheCond, "(read at /var/lib, the nearest directory that exists) is on ext2, ext3 or ext4 without the verity feature: put the image cache on an ext4 with the verity feature in a file, as mica host image-cache does for the state directory /var/lib/mica, or turn the feature on with tune2fs -O verity"},
		{"f2fs without verity", func(f fixture) { f.kernel.fs.Type, f.kernel.verity = "f2fs", false },
			cacheCond, "mkfs.f2fs -O verity"},
		{"btrfs without fs-verity", func(f fixture) { f.kernel.fs.Type, f.kernel.verity = "btrfs", false },
			cacheCond, "CONFIG_FS_VERITY"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := fit()
			require.Empty(t, unmet(f.check()), "the fit host meets every condition before the change")

			tt.change(f)
			got := unmet(f.check())
			require.Len(t, got, 1, "only the condition the change takes away is missing: %v", got)
			require.Contains(t, got, tt.condition)
			assert.Contains(t, got[tt.condition], tt.missing)
		})
	}
}

func TestCheck_ReadsTheConfigurationTheKernelCarries(t *testing.T) {
	f := fit()
	delete(f.root, "boot/config-"+release)
	got := unmet(f.check())
	assert.Len(t, got, 7, "nf_tables and its families, conntrack, NAT, tun and WireGuard have no configuration to read")
	assert.Contains(t, got["WireGuard"], "cannot read the kernel's configuration from /proc/config.gz, /boot/config-"+release)

	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	_, err := w.Write([]byte(fitConfig))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	f.root["proc/config.gz"] = &fstest.MapFile{Data: gz.Bytes()}
	assert.Empty(t, unmet(f.check()), "/proc/config.gz stands in for the distribution's file")
}

func TestCheck_TakesALoadedModuleThatIsNotInstalled(t *testing.T) {
	f := fit()
	f.root["lib/modules/"+release+"/modules.dep"] = &fstest.MapFile{Data: []byte(strings.Replace(fitModulesDep, "wireguard.ko.xz", "gone.ko.xz", 1))}
	require.Contains(t, unmet(f.check()), "WireGuard", "the module is missing from modules.dep")

	f.root["proc/modules"] = &fstest.MapFile{Data: []byte("wireguard 118784 0 - Live 0x0000000000000000\n")}
	assert.Empty(t, unmet(f.check()))
}

func TestCheck_TriesNoFSVerityOffTheFileSystemsThatHaveIt(t *testing.T) {
	f := fit()
	f.kernel.fs.Type = "xfs"
	require.Contains(t, unmet(f.check()), cacheCond)
	assert.Empty(t, f.kernel.verityDirs, "no file is made on XFS")

	f.kernel.fs.Type = "ext4"
	f.check()
	assert.Equal(t, []string{imageCache}, f.kernel.verityDirs)
}

// TestCheck_NamesWhatADesktopKernelLacks reads the kernels of the first distributions whose
// default kernel is not Debian 13's: Ubuntu 24.04's general-availability and HWE kernels and the
// RHEL 10 family's (naru ADR 0143 item 3), as their os-release, release and Landlock state read.
func TestCheck_NamesWhatADesktopKernelLacks(t *testing.T) {
	ubuntu := "PRETTY_NAME=\"Ubuntu 24.04.3 LTS\"\nNAME=\"Ubuntu\"\nVERSION_ID=\"24.04\"\nID=ubuntu\nID_LIKE=debian\n"
	rhel := "NAME=\"Rocky Linux\"\nVERSION_ID=\"10.0\"\nID=\"rocky\"\nID_LIKE=\"rhel centos fedora\"\n"
	hwe := "on Ubuntu 24.04, install the HWE kernel, apt install linux-generic-hwe-24.04 (Linux 6.14 or later from 24.04.3 on), and boot it"
	tests := []struct {
		name    string
		release string
		os      string
		abi     int
		lsm     string
		built   bool
		want    map[string]string
	}{
		{"Ubuntu 24.04's general-availability kernel, 6.8 with ABI 4", "6.8.0-88-generic", ubuntu, 4, "lockdown,capability,landlock,yama,apparmor", true, map[string]string{
			"Linux 6.12 or later": "the kernel is 6.8.0-88-generic: " + hwe,
			landlockC:             "the kernel reports Landlock ABI 4, which lacks ABI 6's scoping of abstract Unix sockets and signals that micad's supervisor confines each VMM with, so micad refuses to start: " + hwe,
		}},
		{"Ubuntu 24.04's HWE kernel before 24.04.3, 6.11 with ABI 5", "6.11.0-29-generic", ubuntu, 5, "lockdown,capability,landlock,yama,apparmor", true, map[string]string{
			"Linux 6.12 or later": "the kernel is 6.11.0-29-generic: " + hwe,
			landlockC:             "the kernel reports Landlock ABI 5, which lacks ABI 6's scoping of abstract Unix sockets and signals that micad's supervisor confines each VMM with, so micad refuses to start: " + hwe,
		}},
		{"Ubuntu 24.04's HWE kernel from 24.04.3, 6.14 with ABI 6", "6.14.0-37-generic", ubuntu, 6, "lockdown,capability,landlock,yama,apparmor", true, map[string]string{}},
		{"a RHEL 10 family kernel with Landlock outside the LSM list", "6.12.0-55.9.1.el10_0.x86_64", rhel, 0, "lockdown,capability,yama,selinux,bpf", true, map[string]string{
			landlockC: `the active LSM list is "lockdown,capability,yama,selinux,bpf": add landlock to the lsm= boot parameter, lsm=lockdown,capability,yama,selinux,bpf,landlock`,
		}},
		{"a RHEL 10 family kernel built without Landlock", "6.12.0-55.9.1.el10_0.x86_64", rhel, 0, "lockdown,capability,yama,selinux,bpf", false, map[string]string{
			landlockC: "the kernel is built without CONFIG_SECURITY_LANDLOCK, so no lsm= boot parameter turns Landlock on: boot a kernel built with it",
		}},
		{"a RHEL 10 family kernel with Landlock in force", "6.12.0-55.9.1.el10_0.x86_64", rhel, 6, "lockdown,capability,yama,selinux,bpf,landlock", true, map[string]string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := fit()
			require.Empty(t, unmet(f.check()), "the fit host meets every condition before the change")

			if !tt.built {
				setConfig(f, "CONFIG_SECURITY_LANDLOCK", "")
			}
			setRelease(f, tt.release)
			f.root["etc/os-release"] = &fstest.MapFile{Data: []byte(tt.os)}
			f.root["sys/kernel/security/lsm"] = &fstest.MapFile{Data: []byte(tt.lsm + "\n")}
			f.kernel.abi = tt.abi
			assert.Equal(t, tt.want, unmet(f.check()))
		})
	}
}

func TestCheck_ReadsTheDistributionFromUsrLibWhereEtcHasNoOSRelease(t *testing.T) {
	f := fit()
	delete(f.root, "etc/os-release")
	f.root["usr/lib/os-release"] = &fstest.MapFile{Data: []byte("ID=ubuntu\nVERSION_ID=\"24.04\"\n")}
	setRelease(f, "6.8.0-88-generic")
	assert.Contains(t, unmet(f.check())["Linux 6.12 or later"], "linux-generic-hwe-24.04")

	delete(f.root, "usr/lib/os-release")
	assert.Contains(t, unmet(f.check())["Linux 6.12 or later"], "such as the default kernel of a distribution naru supports",
		"without an os-release the check names no distribution's package")
}

func TestCheck_DigestAtPullMeetsTheImageCacheWithAWarningWhereFSVerityFails(t *testing.T) {
	f := fit()
	f.kernel.verity = false
	require.Contains(t, unmet(f.check()), cacheCond, "control: the default mode fails without fs-verity")
	f.kernel.verityDirs = nil

	results := hostcheck.Check(f.root, f.kernel, stateDir, hostcheck.DigestAtPull)

	assert.Len(t, results, 14)
	assert.Empty(t, unmet(results))
	last := results[len(results)-1]
	assert.Equal(t, hostcheck.DigestAtPullCondition(stateDir), last.Condition)
	assert.True(t, last.Met())
	assert.Contains(t, last.Warning, "no check covers a read")
	assert.Contains(t, last.Warning, "ADR 0171 item 4")
	assert.Empty(t, f.kernel.verityDirs, "no fs-verity file is tried under digest-at-pull")
	for _, r := range results[:len(results)-1] {
		assert.Empty(t, r.Warning, r.Condition)
	}
}
