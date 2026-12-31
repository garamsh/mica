package cloudhypervisor_test

import (
	"context"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/cloudhypervisor"
	"github.com/garamsh/mica/daemon/internal/diskdevice"
	"github.com/garamsh/mica/daemon/internal/machine"
)

// wantArgs is the command line of the spec of node.spec on x86_64.
var wantArgs = []string{
	"--api-socket", "path=/run/api.sock",
	"--log-file", "/run/cloud-hypervisor.log",
	"--kernel", "/boot/kernel",
	"--initramfs", "/boot/initrd",
	"--cmdline", "console=ttyS0 reboot=k panic=1 i8042.noaux i8042.nomux i8042.nopnp i8042.dumbkbd memhp_default_state=online memory_hotplug.online_policy=auto-movable mica.end=poweroff",
	"--cpus", "boot=2,max=2",
	"--memory", "size=256M",
	"--serial", "tty",
	"--console", "off",
	"--event-monitor", "fd=7",
	"--vsock", "cid=3,socket=/run/vsock.sock",
	"--disk", "path=/disk/0,readonly=on,image_type=raw,id=disk0", "path=/disk/1,readonly=off,image_type=raw,id=disk_4813494d137e1631bba301d5acab6e7bb7aa74ce1185d456565ef51d737677b2",
	"--net", "id=net0,fd=[3],mac=02:00:00:00:00:01",
}

func TestDescribe_StatesTheProcessAndWhatItNeedsOpen(t *testing.T) {
	n := newNode(t)
	p, err := n.driver.Describe(context.Background(), "m1", n.spec())
	require.NoError(t, err)

	assert.Equal(t, n.cfg.Binary, p.Executable)
	assert.Equal(t, wantArgs, cloudhypervisor.Args(n.spec(), "amd64"),
		"the VMM names its files by their paths in its root; its own log goes to a file of its own, so vmm.log holds the console; the serial port is the VMM's standard output and input")
	assert.Len(t, p.Args, len(wantArgs))
	assert.NotContains(t, strings.Join(p.Args, " "), n.run, "no argument names a host path")
	assert.NotContains(t, p.Args, "--seccomp", "the VMM's own filter stays on (driver.md)")
	assert.True(t, p.TapByDescriptor, "the tap is the VMM's descriptor 3")
	assert.Equal(t, []string{"/dev/kvm", "/dev/urandom"}, p.DeviceNodes, "kvm and the rng source; the tap is a descriptor, so no /dev/net/tun")
	// The kernel and the initrd are read-only, then the Machine's devices as
	// given, each at its fixed path. The kernel and the initrd carry their pins.
	assert.Equal(t, []machine.File{
		{Host: n.cfg.Kernels[0].Path, In: "/boot/kernel", ReadOnly: true, SHA256: n.cfg.Kernels[0].SHA256},
		{Host: n.cfg.Initrd, In: "/boot/initrd", ReadOnly: true, SHA256: n.cfg.InitrdSHA256},
		{Host: "/images/erofs", In: "/disk/0", ReadOnly: true},
		{Host: "/disks/root.img", In: "/disk/1"},
	}, p.BootFiles)
	assert.Equal(t, n.cfg.BinarySHA256, p.ExecutableSHA256)
	assert.Equal(t, machine.ProcessOverhead{MemoryBytes: 128 << 20, Tasks: 2 + 16 + 64, CPUs: 0.25}, p.Overhead)
}

func TestDescribe_ConfiguresEachPartOfTheVMFromTheSpec(t *testing.T) {
	n := newNode(t)
	spec := n.spec()
	spec.Resources = machine.Resources{VCPUs: 4, MemoryBytes: 512 << 20}
	spec.Devices = []machine.BlockDevice{{Path: "/images/erofs", ReadOnly: true}}
	spec.Network = machine.NetworkDevice{}
	p, err := n.driver.Describe(context.Background(), "m1", spec)
	require.NoError(t, err)

	joined := strings.Join(p.Args, " ")
	assert.Contains(t, joined, "--cpus boot=4,max=4 ")
	assert.Contains(t, joined, "--memory size=512M ")
	assert.Contains(t, joined, "--disk path=/disk/0,readonly=on,image_type=raw,id=disk0")
	assert.NotContains(t, joined, "/disk/1")
	assert.NotContains(t, joined, "--net", "a converter has no network device")
	assert.False(t, p.TapByDescriptor, "and no tap to pass")
	assert.Equal(t, uint32(4+16+64), p.Overhead.Tasks)
}

// A ceiling above the resources is the VM's maximum vCPUs and a virtio-mem
// region the size of the difference, rounded up to the 128 MiB the VMM takes;
// with no ceiling, or one equal to the resources, there is no region to plug
// (ADR 0029).
func TestArgs_ConfigureTheCeilingAsMaxVCPUsAndAVirtioMemRegion(t *testing.T) {
	n := newNode(t)
	tests := []struct {
		name         string
		ceiling      machine.Resources
		goarch       string
		cpus, memory string
	}{
		{"a ceiling above both", machine.Resources{VCPUs: 8, MemoryBytes: 1 << 30}, "amd64",
			"boot=2,max=8", "size=256M,hotplug_method=virtio-mem,hotplug_size=768M"},
		{"a ceiling above the vCPUs only", machine.Resources{VCPUs: 8}, "amd64",
			"boot=2,max=8", "size=256M"},
		{"a ceiling above the memory only", machine.Resources{MemoryBytes: 512 << 20}, "amd64",
			"boot=2,max=2", "size=256M,hotplug_method=virtio-mem,hotplug_size=256M"},
		{"a memory ceiling 64 MiB above the resources, a region of 128 MiB", machine.Resources{MemoryBytes: 320 << 20}, "amd64",
			"boot=2,max=2", "size=256M,hotplug_method=virtio-mem,hotplug_size=128M"},
		{"a memory ceiling 130 MiB above the resources, a region of 256 MiB", machine.Resources{MemoryBytes: 386 << 20}, "amd64",
			"boot=2,max=2", "size=256M,hotplug_method=virtio-mem,hotplug_size=256M"},
		{"a ceiling equal to the resources", machine.Resources{VCPUs: 2, MemoryBytes: 256 << 20}, "amd64",
			"boot=2,max=2", "size=256M"},
		{"no ceiling", machine.Resources{}, "amd64", "boot=2,max=2", "size=256M"},
		{"a ceiling on aarch64, which cannot resize", machine.Resources{VCPUs: 8, MemoryBytes: 1 << 30}, "arm64",
			"boot=2", "size=256M"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := n.spec()
			spec.Ceiling = tt.ceiling
			got := cloudhypervisor.Args(spec, tt.goarch)
			assert.Equal(t, tt.cpus, argAfter(t, got, "--cpus"))
			assert.Equal(t, tt.memory, argAfter(t, got, "--memory"))
		})
	}
}

func argAfter(t *testing.T, args []string, flag string) string {
	t.Helper()
	for i, a := range args {
		if a == flag {
			return args[i+1]
		}
	}
	t.Fatalf("no %s in %v", flag, args)
	return ""
}

// The VMM's limits follow the ceiling, as its vCPU threads do (ADR 0029).
func TestDescribe_BoundsTheVMMsTasksByTheCeilingsVCPUs(t *testing.T) {
	n := newNode(t)
	spec := n.spec()
	p, err := n.driver.Describe(context.Background(), "m1", spec)
	require.NoError(t, err)
	assert.Equal(t, uint32(2+16+64), p.Overhead.Tasks, "control: no ceiling, the resources' vCPUs")

	spec.Ceiling = machine.Resources{VCPUs: 8}
	p, err = n.driver.Describe(context.Background(), "m1", spec)
	require.NoError(t, err)
	assert.Equal(t, uint32(8+16+64), p.Overhead.Tasks)
}

func TestDescribe_RefusesWhatTheVMMWould(t *testing.T) {
	tests := []struct {
		name   string
		change func(*machine.BootSpec)
		want   string
	}{
		{"no vCPU", func(s *machine.BootSpec) { s.Resources.VCPUs = 0 }, "vCPUs"},
		{"more vCPUs than a Machine has", func(s *machine.BootSpec) { s.Resources.VCPUs = 33 }, "vCPUs"},
		{"memory that is not whole MiB", func(s *machine.BootSpec) { s.Resources.MemoryBytes = 256<<20 + 1 }, "MiB"},
		{"no memory", func(s *machine.BootSpec) { s.Resources.MemoryBytes = 0 }, "MiB"},
		{"a ceiling below the vCPUs", func(s *machine.BootSpec) { s.Ceiling = machine.Resources{VCPUs: 1} }, "ceiling"},
		{"a ceiling of more vCPUs than a Machine has", func(s *machine.BootSpec) { s.Ceiling = machine.Resources{VCPUs: 33} }, "ceiling"},
		{"a ceiling of memory below the resources", func(s *machine.BootSpec) { s.Ceiling = machine.Resources{MemoryBytes: 128 << 20} }, "ceiling"},
		{"a ceiling of memory that is not whole MiB", func(s *machine.BootSpec) { s.Ceiling = machine.Resources{MemoryBytes: 512<<20 + 1} }, "ceiling"},
		{"no block device", func(s *machine.BootSpec) { s.Devices = nil }, "block device"},
		{"a relative device path", func(s *machine.BootSpec) { s.Devices[0].Path = "erofs" }, "not absolute"},
		{"a tap name over the 15 bytes an interface name holds", func(s *machine.BootSpec) { s.Network.Tap = "tap-0123456789ab" }, "interface name"},
		{"a relative run directory", func(s *machine.BootSpec) { s.RunDir = "run" }, "absolute"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := newNode(t)
			_, err := n.driver.Describe(context.Background(), "m1", n.spec())
			require.NoError(t, err, "control: the unchanged description is accepted")

			spec := n.spec()
			tt.change(&spec)
			_, err = n.driver.Describe(context.Background(), "m1", spec)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

// The digests are checked by the supervisor, on the file it presents to the
// VMM, and not here: a file this Driver hashed by its path could be replaced
// before the supervisor opened the path (ADR 0019). So the description carries
// the pins and Describe reads neither file.
func TestDescribe_StatesThePinsForTheSupervisorAndReadsNeitherFile(t *testing.T) {
	n := newNode(t)
	pinnedKernel, pinnedInitrd, pinnedBinary := n.cfg.Kernels[0].SHA256, n.cfg.InitrdSHA256, n.cfg.BinarySHA256
	for _, path := range []string{n.cfg.Kernels[0].Path, n.cfg.Initrd, n.cfg.Binary} {
		require.NoError(t, os.WriteFile(path, []byte("another file"), 0o644))
	}

	p, err := n.driver.Describe(context.Background(), "m1", n.spec())
	require.NoError(t, err, "a file that is no longer the pinned one is the supervisor's to refuse, as it opens it")

	assert.Equal(t, pinnedBinary, p.ExecutableSHA256, "the pin, not the digest of what the file holds now")
	assert.Equal(t, pinnedKernel, p.BootFiles[0].SHA256)
	assert.Equal(t, pinnedInitrd, p.BootFiles[1].SHA256, "the initrd is the guest's init, pinned as the kernel is")
	for _, f := range p.BootFiles[:2] {
		assert.NotEqual(t, sum([]byte("another file")), f.SHA256)
	}
}

func TestArgs_DifferOnAarch64ByTheSerialPortAndNoCeiling(t *testing.T) {
	n := newNode(t)
	want := append([]string(nil), wantArgs...)
	want[9] = "console=ttyAMA0 reboot=k panic=1 mica.end=poweroff"
	want[11] = "boot=2"
	assert.Equal(t, want, cloudhypervisor.Args(n.spec(), "arm64"))
}

func TestCmdline_NamesTheSerialPortOfTheArchitectureTheMovableHotplugPolicyOnX8664AndPowerOffAsTheEnd(t *testing.T) {
	assert.Equal(t, "console=ttyS0 reboot=k panic=1 i8042.noaux i8042.nomux i8042.nopnp i8042.dumbkbd memhp_default_state=online memory_hotplug.online_policy=auto-movable mica.end=poweroff", cloudhypervisor.Cmdline("amd64"))
	assert.Equal(t, "console=ttyAMA0 reboot=k panic=1 mica.end=poweroff", cloudhypervisor.Cmdline("arm64"))
}

func TestDescribe_TheSupervisorEndsTheVMMWhenTheEventMonitorSaysTheGuestReset(t *testing.T) {
	n := newNode(t)
	p, err := n.driver.Describe(context.Background(), "m1", n.spec())
	require.NoError(t, err)
	assert.Equal(t, machine.PipeTrigger{FD: 7, Match: []byte(`"event": "rebooting"`)}, p.EndOn)
	i := slices.Index(p.Args, "--event-monitor")
	require.NotEqual(t, -1, i)
	assert.Equal(t, "fd=7", p.Args[i+1], "the monitor writes to the descriptor the pipe is passed as")
}

func TestCPUReadFiles_AreNamedOnAarch64Only(t *testing.T) {
	assert.Empty(t, cloudhypervisor.CPUReadFiles("amd64"))
	assert.Equal(t, []string{"/sys/devices/system/cpu/cpu0/cache"}, cloudhypervisor.CPUReadFiles("arm64"))
}

// Info reports the limit Describe enforces, for the resources and for the
// ceiling: the figure itself is accepted and the next one is refused.
func TestInfo_ReportsTheMostVCPUsDescribeAccepts(t *testing.T) {
	n := newNode(t)
	most := n.driver.Info().Limits.MaxVCPUs
	require.NotZero(t, most)

	spec := n.spec()
	spec.Resources.VCPUs = most
	_, err := n.driver.Describe(context.Background(), "m1", spec)
	require.NoError(t, err, "control: the reported limit is accepted as resources")
	spec = n.spec()
	spec.Ceiling = machine.Resources{VCPUs: most}
	_, err = n.driver.Describe(context.Background(), "m1", spec)
	require.NoError(t, err, "control: the reported limit is accepted as ceiling")

	spec = n.spec()
	spec.Resources.VCPUs = most + 1
	_, err = n.driver.Describe(context.Background(), "m1", spec)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "vCPUs")
	spec = n.spec()
	spec.Ceiling = machine.Resources{VCPUs: most + 1}
	_, err = n.driver.Describe(context.Background(), "m1", spec)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ceiling")
}

// A boot is given the kernel it uses, and the description names that one and
// not another the node offers (ADR 0045).
func TestDescribe_NamesTheKernelTheBootSpecCarries(t *testing.T) {
	n := newNode(t)
	for _, k := range n.cfg.Kernels {
		spec := n.spec()
		spec.Kernel = k
		p, err := n.driver.Describe(context.Background(), "m1", spec)
		require.NoError(t, err)
		assert.Contains(t, p.BootFiles, machine.File{Host: k.Path, In: "/boot/kernel", ReadOnly: true, SHA256: k.SHA256})
	}
}

// osSpec is an OS-form boot: a boot set's kernel and initrd, a client's command
// line, and two attached disks, the first read-only.
func (n *node) osSpec() machine.BootSpec {
	spec := n.spec()
	spec.Initrd = machine.KernelFile{Path: "/boot-sets/os-initrd", SHA256: strings.Repeat("d", 64)}
	spec.CommandLine = "root=/dev/vda ro quiet"
	spec.Devices = []machine.BlockDevice{
		{Disk: "data", Path: "/disks/data.img", ReadOnly: true},
		{Disk: "scratch", Path: "/disks/scratch.img"},
	}
	return spec
}

func TestDescribe_AnOSFormBootNamesItsOwnInitrdAndItsDisksInOrderAndTheDriversParametersBeforeTheClientsLine(t *testing.T) {
	n := newNode(t)
	cloudhypervisor.SetGOARCH(n.driver, "amd64")
	spec := n.osSpec()
	p, err := n.driver.Describe(context.Background(), "m1", spec)
	require.NoError(t, err)

	assert.Equal(t, []machine.File{
		{Host: spec.Kernel.Path, In: "/boot/kernel", ReadOnly: true, SHA256: spec.Kernel.SHA256},
		{Host: "/boot-sets/os-initrd", In: "/boot/initrd", ReadOnly: true, SHA256: spec.Initrd.SHA256},
		{Host: "/disks/data.img", In: "/disk/0", ReadOnly: true},
		{Host: "/disks/scratch.img", In: "/disk/1"},
	}, p.BootFiles, "the boot set's initrd and pin replace the configured initrd")

	data, scratch := diskdevice.Name(0, "data"), diskdevice.Name(1, "scratch")
	assert.Equal(t, []string{
		"--api-socket", "path=/run/api.sock",
		"--log-file", "/run/cloud-hypervisor.log",
		"--kernel", "/boot/kernel",
		"--initramfs", "/boot/initrd",
		"--cmdline", "console=ttyS0 reboot=k panic=1 i8042.noaux i8042.nomux i8042.nopnp i8042.dumbkbd root=/dev/vda ro quiet",
		"--cpus", "boot=2,max=2",
		"--memory", "size=256M",
		"--serial", "tty",
		"--console", "off",
		"--event-monitor", "fd=7",
		"--vsock", "cid=3,socket=/run/vsock.sock",
		"--disk", "path=/disk/0,readonly=on,image_type=raw,id=" + data, "path=/disk/1,readonly=off,image_type=raw,id=" + scratch,
		"--net", "id=net0,fd=[3],mac=02:00:00:00:00:01",
	}, p.Args)

	image, err := n.driver.Describe(context.Background(), "m1", n.spec())
	require.NoError(t, err)
	assert.Equal(t, wantArgs, image.Args, "control: an image-form boot keeps the configured initrd and its own line")
}

func TestOSCmdline_NamesTheSerialPortOfTheArchitectureAndNoGuestAgentParameter(t *testing.T) {
	assert.Equal(t, "console=ttyAMA0 reboot=k panic=1 root=/dev/vda", cloudhypervisor.OSCmdline("arm64", "root=/dev/vda"))
	assert.Equal(t, "console=ttyAMA0 reboot=k panic=1", cloudhypervisor.OSCmdline("arm64", ""))
	assert.Equal(t, "console=ttyS0 reboot=k panic=1 i8042.noaux i8042.nomux i8042.nopnp i8042.dumbkbd", cloudhypervisor.OSCmdline("amd64", ""))
}

func TestDescribe_AnOSFormMachineWithNoDiskIsDescribedWithoutADiskArgumentAndAnImageFormOneIsRefused(t *testing.T) {
	n := newNode(t)
	spec := n.osSpec()
	spec.Devices = nil
	p, err := n.driver.Describe(context.Background(), "m1", spec)
	require.NoError(t, err)
	assert.NotContains(t, p.Args, "--disk", "the option takes a value")

	image := n.spec()
	image.Devices = nil
	_, err = n.driver.Describe(context.Background(), "m1", image)
	require.Error(t, err, "control: an image-form Machine boots with at least one device")
}

func TestDescribe_RefusesACommandLineThatWithTheDriversParametersExceedsWhatTheKernelTakes(t *testing.T) {
	n := newNode(t)
	spec := n.osSpec()
	params := cloudhypervisor.OSCmdline(runtime.GOARCH, "")
	spec.CommandLine = strings.Repeat("a", machine.MaxKernelCommandLine-len(params)-1)
	_, err := n.driver.Describe(context.Background(), "m1", spec)
	require.NoError(t, err, "control: the longest line the kernel takes")

	spec.CommandLine += "a"
	_, err = n.driver.Describe(context.Background(), "m1", spec)
	require.ErrorContains(t, err, "command line")
}

// Info reports the longest client line Describe accepts, so that Create can refuse a longer one
// before it is stored.
func TestInfo_ReportsTheLongestCommandLineDescribeAccepts(t *testing.T) {
	n := newNode(t)
	most := int(n.driver.Info().Limits.MaxCommandLine)
	require.NotZero(t, most)

	spec := n.osSpec()
	spec.CommandLine = strings.Repeat("a", most)
	_, err := n.driver.Describe(context.Background(), "m1", spec)
	require.NoError(t, err, "control: the reported length is accepted")

	spec.CommandLine += "a"
	_, err = n.driver.Describe(context.Background(), "m1", spec)
	require.ErrorContains(t, err, "command line")
}

// A boot with a host directory has a virtio-fs device on the virtiofsd's socket
// in the run directory and shared guest memory; one without has neither (ADR 0110).
func TestArgs_HostDirectory(t *testing.T) {
	spec := machine.BootSpec{Resources: machine.Resources{VCPUs: 1, MemoryBytes: 256 << 20}}
	plain := strings.Join(cloudhypervisor.Args(spec, "amd64"), " ")
	assert.NotContains(t, plain, "--fs")
	assert.NotContains(t, plain, "shared=on")

	spec.HostDirectory = &machine.HostDirectory{Path: "/srv/a", MountPath: "/work", UID: 1001, GID: 1001}
	shared := cloudhypervisor.Args(spec, "amd64")
	i := slices.Index(shared, "--fs")
	require.GreaterOrEqual(t, i, 0)
	assert.Equal(t, "tag=host,socket=/run/virtiofsd.sock", shared[i+1])
	assert.Contains(t, shared, "size=256M,shared=on")
}
