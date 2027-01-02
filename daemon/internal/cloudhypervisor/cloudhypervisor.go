// Package cloudhypervisor is the VMM Driver for Cloud Hypervisor v54.2
// (driver.md). It describes the process the supervisor starts, which carries
// the whole VM configuration on its command line, and drives the started VMM
// through its API socket in the Machine's run directory.
package cloudhypervisor

import (
	"fmt"
	"runtime"

	"github.com/garamsh/mica/daemon/internal/guestaccess"
	"github.com/garamsh/mica/daemon/internal/hostcpu"
	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/vmmboot"
	"github.com/garamsh/mica/daemon/internal/vmmconfig"
	"github.com/garamsh/mica/lib/release"
)

// Version is the one Cloud Hypervisor release this Driver is written against.
// Boot refuses a VMM that reports another.
const Version = release.CloudHypervisorVersion

// unrecordedVersion is the version every release shipped until a Machine's
// record held its VMM's (ADR 0211). It does not follow Version.
const unrecordedVersion = "54.0"

// logName is Cloud Hypervisor's own log in the run directory, which keeps
// the supervisor's capture of its output (vmm.log) to the guest's console.
const logName = "cloud-hypervisor.log"

// RunDirs names a Machine's run directory, where the API and vsock sockets are.
type RunDirs = vmmconfig.RunDirs

// Config is what the node says about Cloud Hypervisor and the guest it boots
// (ADR 0010, ADR 0015). The digests are SHA-256, in hex.
type Config struct {
	Binary       string
	BinarySHA256 string
	// Kernels are the guest kernels the node offers; a boot is given the one
	// it uses in BootSpec.Kernel (ADR 0045). Each is verified at New.
	Kernels      []machine.KernelFile
	Initrd       string
	InitrdSHA256 string
	Dirs         RunDirs
	// Restores are the VMMs of other versions the node restores a snapshot
	// with (ADR 0234).
	Restores []vmmconfig.Executable
}

func (c Config) files() vmmconfig.Files {
	return vmmconfig.Files{Version: Version, Restores: c.Restores, Binary: c.Binary, BinarySHA256: c.BinarySHA256, Kernels: c.Kernels, Initrd: c.Initrd, InitrdSHA256: c.InitrdSHA256}
}

// Validate refuses a configuration that names no absolute path or no SHA-256
// digest where one is due. It reads no file.
func (c Config) Validate() error { return vmmconfig.Validate("cloud-hypervisor", c.files()) }

// Driver implements machine.Driver for Cloud Hypervisor.
type Driver struct {
	guestaccess.Access
	cfg      Config
	cpuModel string
	// goarch is the architecture the VMM runs on; what a resize needs depends on it.
	goarch string
}

// New returns the Driver. It refuses a binary, a kernel or an initrd whose digest is not
// the configured one, so a node fails at start and not at its first boot.
func New(cfg Config) (*Driver, error) {
	if err := vmmconfig.Check("cloud-hypervisor", cfg.files(), cfg.Dirs); err != nil {
		return nil, err
	}
	model, err := hostcpu.Model()
	if err != nil {
		return nil, err
	}
	return &Driver{Access: guestaccess.Access{Dirs: cfg.Dirs}, cfg: cfg, cpuModel: model, goarch: runtime.GOARCH}, nil
}

// Info implements machine.Driver. The optional capabilities reported are the
// console, snapshot, disk hot-plug, disk resize and host directory, and on x86_64 resize: v54.0's vCPU and
// memory hot-plug are x86_64's, and elsewhere Resize refuses (unsupported).
func (d *Driver) Info() machine.DriverInfo {
	caps := []machine.Capability{machine.CapabilityConsole, machine.CapabilitySnapshot, machine.CapabilityDiskHotplug, machine.CapabilityDiskResize, machine.CapabilityHostDirectory}
	if resizeCapable(d.goarch) {
		caps = append(caps, machine.CapabilityCPUResize, machine.CapabilityMemoryResize)
	}
	return machine.DriverInfo{Restores: d.cfg.files().RestoredVersions(), Name: release.CloudHypervisor, Version: Version, UnrecordedVersion: unrecordedVersion, CPUModel: d.cpuModel, SharedMemoryFrom: sharedMemoryFrom, GuestAgentDigest: d.cfg.InitrdSHA256, Capabilities: caps,
		Limits: machine.DriverLimits{MaxVCPUs: vmmboot.MaxVCPUs, MaxCommandLine: machine.MaxClientCommandLine(osParams(d.goarch))}}
}

// Observe implements machine.Driver. It raises no event; see docs/architecture/driver.md.
func (d *Driver) Observe(func(machine.DriverEvent)) {}

func (d *Driver) api(id machine.MachineID) (*client, error) {
	sock, err := vmmconfig.RunPath(d.cfg.Dirs, id, vmmconfig.APISocket)
	if err != nil {
		return nil, err
	}
	return newClient(sock), nil
}

// unsupported is the refusal of an operation this Driver does not implement:
// the capability it needs is not reported.
func unsupported(what string) error {
	return fmt.Errorf("%w: the Cloud Hypervisor Driver does not implement %s", machine.ErrUnsupported, what)
}
