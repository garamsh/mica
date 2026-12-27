// Package firecracker is the VMM Driver for Firecracker v1.17.0 (driver.md).
// It describes the process the supervisor starts and drives the started VMM
// through its API socket in the Machine's run directory.
package firecracker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/garamsh/mica/daemon/internal/guestaccess"
	"github.com/garamsh/mica/daemon/internal/hostcpu"
	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/vmmboot"
	"github.com/garamsh/mica/daemon/internal/vmmconfig"
	"github.com/garamsh/mica/lib/release"
)

// Version is the one Firecracker release this Driver is written against. Boot
// refuses a VMM that reports another.
const Version = release.FirecrackerVersion

// unrecordedVersion is the version every release shipped until a Machine's
// record held its VMM's (ADR 0211). It does not follow Version.
const unrecordedVersion = "1.17.0"

// logName is Firecracker's own log in the run directory, which keeps the
// supervisor's capture of its output (vmm.log) to the guest's console.
const logName = "firecracker.log"

// RunDirs names a Machine's run directory, where the API and vsock sockets are.
type RunDirs = vmmconfig.RunDirs

// Config is what the node says about Firecracker and the guest it boots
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
	// Userfaultfd is the node's userfaultfd device, which UserfaultfdDevice
	// finds, or empty where there is none. With it a restore serves the guest's
	// memory from the snapshot's chunks as the guest touches it (ADR 0177);
	// without it the VMM maps the unpacked memory file.
	Userfaultfd string
}

// userfaultfdDevice is where Linux 6.1 and later offer userfaultfd to a process
// that may open the node, as Firecracker v1.17.0 creates it
// (docs/snapshotting/handling-page-faults-on-snapshot-resume.md).
const userfaultfdDevice = "/dev/userfaultfd"

// UserfaultfdDevice returns the node's userfaultfd device, or empty when the
// kernel offers none.
func UserfaultfdDevice() string {
	if isCharDevice(userfaultfdDevice) {
		return userfaultfdDevice
	}
	return ""
}

func isCharDevice(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func (c Config) files() vmmconfig.Files {
	return vmmconfig.Files{Version: Version, Restores: c.Restores, Binary: c.Binary, BinarySHA256: c.BinarySHA256, Kernels: c.Kernels, Initrd: c.Initrd, InitrdSHA256: c.InitrdSHA256}
}

// Validate refuses a configuration that names no absolute path or no SHA-256
// digest where one is due. It reads no file.
func (c Config) Validate() error { return vmmconfig.Validate("firecracker", c.files()) }

// Driver implements machine.Driver for Firecracker.
type Driver struct {
	guestaccess.Access

	// stored is, for a Machine a lazy restore is described for and not yet
	// loaded, the bytes of the chunks its snapshot stores.
	mu     sync.Mutex
	stored map[machine.MachineID]uint64

	cfg      Config
	cpuModel string
	// goarch is the architecture the VMM runs on; whether Shutdown can send Ctrl-Alt-Del depends on it.
	goarch string
}

// New returns the Driver. It refuses a binary, a kernel or an initrd whose digest is not
// the configured one, so a node fails at start and not at its first boot.
func New(cfg Config) (*Driver, error) {
	if err := vmmconfig.Check("firecracker", cfg.files(), cfg.Dirs); err != nil {
		return nil, err
	}
	if cfg.Userfaultfd != "" && !isCharDevice(cfg.Userfaultfd) {
		return nil, fmt.Errorf("firecracker: the userfaultfd device %s is not a character device", cfg.Userfaultfd)
	}
	model, err := hostcpu.Model()
	if err != nil {
		return nil, err
	}
	return &Driver{Access: guestaccess.Access{Dirs: cfg.Dirs}, cfg: cfg, cpuModel: model, goarch: runtime.GOARCH}, nil
}

// Info implements machine.Driver. The optional capabilities reported are the
// console, snapshot, which covers restore, and disk hot-plug. Resize is not
// one: v1.17.0 has no resize this Driver can reach (Resize says why). On a node
// with userfaultfd the memory file is the one state file a restore reads
// chunk by chunk.
func (d *Driver) Info() machine.DriverInfo {
	info := machine.DriverInfo{Restores: d.cfg.files().RestoredVersions(), Name: release.Firecracker, Version: Version, UnrecordedVersion: unrecordedVersion, CPUModel: d.cpuModel, GuestAgentDigest: d.cfg.InitrdSHA256,
		Limits:       machine.DriverLimits{MaxVCPUs: vmmboot.MaxVCPUs, MaxCommandLine: machine.MaxClientCommandLine(bootParams(d.goarch))},
		Capabilities: []machine.Capability{machine.CapabilityConsole, machine.CapabilitySnapshot, machine.CapabilityDiskHotplug}}
	if d.cfg.Userfaultfd != "" {
		info.IndexedState = []string{memoryName}
	}
	return info
}

// Observe implements machine.Driver. It raises no event; see docs/architecture/driver.md.
func (d *Driver) Observe(func(machine.DriverEvent)) {}

// inSnapshot is the path of a snapshot file in a restored VMM's root.
func inSnapshot(name string) string { return filepath.Join(machine.InSnapshotDir, name) }

func (d *Driver) api(id machine.MachineID) (*client, error) {
	sock, err := vmmconfig.RunPath(d.cfg.Dirs, id, vmmconfig.APISocket)
	if err != nil {
		return nil, err
	}
	return newClient(sock), nil
}

// Resize implements machine.Driver and always refuses: Firecracker v1.17.0
// takes the vCPU count before boot only, and changes memory only through a
// virtio-mem region or a balloon that is configured before boot, neither of
// which Boot configures. The Driver does not report the capability, so the
// lifecycle refuses a resize of a hot Machine before it gets here.
func (d *Driver) Resize(context.Context, machine.MachineID, machine.Resources) error {
	return fmt.Errorf("%w: Firecracker v1.17.0 sets the vCPU count before boot only "+
		"(PUT and PATCH /machine-config are \"Pre-boot only\" in firecracker.yaml), and resizes memory "+
		"only through a virtio-mem region (docs/memory-hotplug.md) or a balloon (PUT /balloon, \"before machine startup\"), "+
		"which a Machine's boot does not configure", machine.ErrUnsupported)
}
