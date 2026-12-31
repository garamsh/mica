package cloudhypervisor

import (
	"context"
	"fmt"
	"runtime"

	"github.com/garamsh/mica/daemon/internal/diskdevice"
	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/vmmboot"
	"github.com/garamsh/mica/daemon/internal/vmmconfig"
)

const (
	// overheadTasks is the VMM's tasks beside its vCPUs and its disks: 11 were
	// measured of v54.2 with a network device and vsock.
	overheadTasks = 16
	// diskTasks is the tasks of the most disks that the VMM can have, whenever
	// they are attached: each of the 32 devices of its PCI bus
	// (pci/src/bus.rs) as a disk, with the thread of its queue and one io_uring
	// worker. Where the VMM cannot start a disk's thread it stops answering, and
	// the VM with it.
	diskTasks = 32 * 2
	// tapDescriptor is the descriptor the supervisor passes the tap as.
	tapDescriptor = 3
	// netID names the network device, so that a restore's net_fds says which
	// device takes the new tap.
	netID = "net0"
	// eventDescriptor is the descriptor the supervisor passes the write end of
	// the VMM's event pipe as: the one above the console's (ADR 0026).
	eventDescriptor = 7
)

// rebootingEvent is what the VMM's event monitor writes when the guest has
// reset, however it did: v54.0 writes each event as indented JSON, and the
// event of a reset is {"source": "vm", "event": "rebooting"}. The supervisor
// ends the VMM when it reads this (ADR 0026).
var rebootingEvent = []byte(`"event": "rebooting"`)

// cmdline is the kernel command line: the serial console the VMM carries to the
// run directory's log, and the guest parameters that make a panic reset the
// guest through the keyboard controller (ADR 0026). x86_64's serial port is
// ttyS0 and aarch64's PL011 is ttyAMA0 (docs/device_model.md). The i8042
// parameters, x86_64's, are the Firecracker Driver's. On x86_64 the guest onlines
// hot-plugged memory to ZONE_MOVABLE within the auto-movable policy's ratio, so
// that a resize can unplug it again (ADR 0029). The guest ends its Machine by
// power off on both architectures: the VMM ends on a guest shutdown and only
// reboots on a reset, which the supervisor ends (ADR 0026, ADR 0032).
func cmdline(goarch string) string {
	if goarch == "arm64" {
		return osParams(goarch) + " mica.end=poweroff"
	}
	return osParams(goarch) + " memhp_default_state=online memory_hotplug.online_policy=auto-movable mica.end=poweroff"
}

// osCmdline is the kernel command line of an OS-form boot: the serial console
// and the reset parameters of cmdline, which the i8042 ones follow on x86_64,
// then the client's line. It carries neither the hot-plug policy, since a
// resize needs the Guest Agent, nor mica.end, which only the agent reads
// (ADR 0059).
func osCmdline(goarch, client string) string {
	return machine.OSCommandLine(osParams(goarch), client)
}

// osParams is the Driver's part of an OS-form boot's command line.
func osParams(goarch string) string {
	if goarch == "arm64" {
		return "console=ttyAMA0 " + vmmboot.ResetParams(goarch)
	}
	return "console=ttyS0 " + vmmboot.ResetParams(goarch)
}

// kernelCmdline is the command line a boot gives the guest.
func kernelCmdline(goarch string, spec machine.BootSpec) string {
	if spec.OSForm() {
		return osCmdline(goarch, spec.CommandLine)
	}
	return cmdline(goarch)
}

// Describe implements machine.Driver. It states the process, whose arguments
// are the VM's whole configuration, and what it needs open, with the digests of
// the pinned binary and kernel for the supervisor to check; it reads neither
// file. It keeps nothing: Boot is given the boot description again.
func (d *Driver) Describe(_ context.Context, _ machine.MachineID, spec machine.BootSpec) (machine.ProcessDescription, error) {
	if err := validate(spec); err != nil {
		return machine.ProcessDescription{}, err
	}
	if err := vmmboot.CheckCommandLine(kernelCmdline(d.goarch, spec)); err != nil {
		return machine.ProcessDescription{}, err
	}
	boot := []machine.File{
		{Host: spec.Kernel.Path, In: machine.InKernel, ReadOnly: true, SHA256: spec.Kernel.SHA256},
		vmmboot.Initrd(spec, d.cfg.Initrd, d.cfg.InitrdSHA256),
	}
	return d.process(spec, args(spec, d.goarch), boot)
}

// initrd is the initrd file of a description, the same at boot and on restore.
func (d *Driver) initrd() machine.File {
	return machine.File{Host: d.cfg.Initrd, In: machine.InInitrd, ReadOnly: true, SHA256: d.cfg.InitrdSHA256}
}

// process is the description of the VMM process with the arguments and the boot
// files of a start or of a restore, and the Machine's devices after them.
func (d *Driver) process(spec machine.BootSpec, args []string, boot []machine.File) (machine.ProcessDescription, error) {
	vmm, err := d.cfg.files().Executable(spec.VMMVersion)
	if err != nil {
		return machine.ProcessDescription{}, err
	}
	return machine.ProcessDescription{
		Executable:       vmm.Binary,
		ExecutableSHA256: vmm.SHA256,
		Args:             args,
		BootFiles:        append(boot, machine.DeviceFiles(spec.Devices)...),
		ReadFiles:        vmmboot.CPUCacheFiles(runtime.GOARCH),
		// /dev/urandom is the source of the virtio-rng device Cloud Hypervisor
		// adds by default; without it the VM does not boot.
		DeviceNodes:     []string{"/dev/kvm", "/dev/urandom"},
		TapByDescriptor: spec.Network.Tap != "",
		EndOn:           machine.PipeTrigger{FD: eventDescriptor, Match: rebootingEvent},
		Overhead: machine.ProcessOverhead{
			MemoryBytes: vmmboot.OverheadMemory,
			Tasks:       ceiling(spec).VCPUs + overheadTasks + diskTasks,
			CPUs:        vmmboot.OverheadCPUs,
		},
	}, nil
}

// args is the command line that configures the VM. Paths are those in the VMM's
// root, and the guest's serial console is the VMM's standard output and input
// with no virtio console beside it. The event monitor writes to the pipe the
// supervisor passes as a descriptor. The network device is the tap the
// supervisor passes as a descriptor: the API takes it by name only.
func args(spec machine.BootSpec, goarch string) []string {
	a := []string{
		"--api-socket", "path=" + vmmconfig.InRun(vmmconfig.APISocket),
		"--log-file", vmmconfig.InRun(logName),
		"--kernel", machine.InKernel,
		"--initramfs", machine.InInitrd,
		"--cmdline", kernelCmdline(goarch, spec),
		"--cpus", cpusArg(spec, goarch),
		"--memory", memoryArg(spec, goarch),
		"--serial", "tty",
		"--console", "off",
		"--event-monitor", fmt.Sprintf("fd=%d", eventDescriptor),
		"--vsock", fmt.Sprintf("cid=%d,socket=%s", vmmconfig.GuestCID, vmmconfig.InRun(vmmconfig.VsockSocket)),
	}
	if len(spec.Devices) > 0 {
		a = append(a, "--disk")
	}
	for i, dev := range spec.Devices {
		ro := "off"
		if dev.ReadOnly {
			ro = "on"
		}
		a = append(a, fmt.Sprintf("path=%s,readonly=%s,image_type=raw,id=%s", machine.InDisk(i), ro, diskdevice.Name(i, dev.Disk)))
	}
	if spec.HostDirectory != nil {
		// The virtiofsd's socket is the supervisor's, in the run directory (ADR 0110).
		a = append(a, "--fs", fmt.Sprintf("tag=%s,socket=%s", machine.HostDirectoryTag, vmmconfig.InRun(machine.HostDirectorySocket)))
	}
	if spec.Network.Tap != "" {
		a = append(a, "--net", fmt.Sprintf("id=%s,fd=[%d],mac=%s", netID, tapDescriptor, spec.Network.MAC))
	}
	return a
}

// ceiling is the figures the VM is configured to grow to: the Machine's
// ceiling, each figure it leaves unset being the resources (ADR 0029).
func ceiling(spec machine.BootSpec) machine.Resources {
	return spec.Ceiling.OrElse(spec.Resources)
}

// cpusArg is the --cpus value: the vCPUs booted and, where a resize is
// possible, the most it can bring up. aarch64 has no resize (Info), so its VM
// is configured as it was before ceilings.
func cpusArg(spec machine.BootSpec, goarch string) string {
	a := fmt.Sprintf("boot=%d", spec.Resources.VCPUs)
	if resizeCapable(goarch) {
		a += fmt.Sprintf(",max=%d", ceiling(spec).VCPUs)
	}
	return a
}

// virtioMemAlign is what v54.0 requires of a virtio-mem region's size: a
// multiple of 128 MiB, the memory block of Linux. A region of any other size
// fails the device's creation, and the VMM ends before its VM runs
// (virtio-devices/src/mem.rs, VIRTIO_MEM_ALIGN_SIZE, v54.0).
const virtioMemAlign = 128 * vmmboot.MiB

// memoryArg is the --memory value: the memory at boot and, when a resize is
// possible and the ceiling is above it, a virtio-mem region at least the size
// of the difference, which a resize plugs into and out of. The region is the
// difference rounded up to virtioMemAlign: the lifecycle refuses a target above
// the ceiling, so the rest of the region is never plugged (ADR 0029, Errata). A
// ceiling equal to the resources adds no device.
func memoryArg(spec machine.BootSpec, goarch string) string {
	a := fmt.Sprintf("size=%dM", spec.Resources.MemoryBytes/vmmboot.MiB)
	if spec.HostDirectory != nil {
		// A vhost-user device reads and writes the guest's memory from another
		// process, which needs it shared.
		a += ",shared=on"
	}
	if extra := ceiling(spec).MemoryBytes - spec.Resources.MemoryBytes; extra > 0 && resizeCapable(goarch) {
		region := (extra + virtioMemAlign - 1) / virtioMemAlign * virtioMemAlign
		a += fmt.Sprintf(",hotplug_method=virtio-mem,hotplug_size=%dM", region/vmmboot.MiB)
	}
	return a
}

// validate refuses what v54.0 or the kernel would, before a process exists for
// it: what no VMM runs, and a ceiling that is not above the resources or not
// within what a Machine may hold.
func validate(spec machine.BootSpec) error {
	if err := vmmboot.Validate(spec); err != nil {
		return err
	}
	switch {
	case ceiling(spec).VCPUs < spec.Resources.VCPUs || ceiling(spec).VCPUs > vmmboot.MaxVCPUs:
		return fmt.Errorf("a ceiling of %d vCPUs is outside %d to %d", ceiling(spec).VCPUs, spec.Resources.VCPUs, vmmboot.MaxVCPUs)
	case ceiling(spec).MemoryBytes < spec.Resources.MemoryBytes || ceiling(spec).MemoryBytes%vmmboot.MiB != 0:
		return fmt.Errorf("a ceiling of %d bytes of memory is below the resources or not a whole number of MiB", ceiling(spec).MemoryBytes)
	}
	return nil
}
