//go:build e2e_real

package e2e_test

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The inputs `make test-e2e` builds or fetches and names to the tests. A missing one fails the
// run: a test that cannot reach the real thing is not a pass.
const (
	envMicad           = "MICA_E2E_MICAD"
	envSupervisor      = "MICA_E2E_SUPERVISOR"
	envConverterInitrd = "MICA_E2E_CONVERTER_INITRD"
	envConverterSHA    = "MICA_E2E_CONVERTER_INITRD_SHA256"
	envDriver          = "MICA_E2E_DRIVER"
	envFirecracker     = "MICA_FIRECRACKER"
	envFirecrackerSHA  = "MICA_FIRECRACKER_SHA256"
	envCloudHypervisor = "MICA_CLOUD_HYPERVISOR"
	envCloudHypSHA     = "MICA_CLOUD_HYPERVISOR_SHA256"
	envKernel          = "MICA_KERNEL"
	envKernelSHA       = "MICA_KERNEL_SHA256"
	envGuestInitrd     = "MICA_INITRD"
	envGuestInitrdSHA  = "MICA_INITRD_SHA256"
	envFsckErofs       = "FSCK_EROFS"
	envMkfsErofs       = "MKFS_EROFS"
	// The release before, for a restore across a VMM change: a micad that holds an earlier version
	// of the Driver's VMM, that version's binary, its digest and the version itself.
	envPreviousMicad   = "MICA_E2E_PREVIOUS_MICAD"
	envPreviousVMM     = "MICA_E2E_PREVIOUS_VMM"
	envPreviousVMMSHA  = "MICA_E2E_PREVIOUS_VMM_SHA256"
	envPreviousVersion = "MICA_E2E_PREVIOUS_VMM_VERSION"
	// The mica CLI, which writes a packaged node's configuration.
	envMica = "MICA_E2E_MICA"
	// The program that runs computers on one host without Kubernetes.
	envHost = "MICA_E2E_MICA_HOST"
	// The program that reads what a VM's devices send, and the tests of host/internal/node as a program.
	envDeviceReader = "MICA_E2E_DEVICE_READER"
	envNodeTest     = "MICA_E2E_NODE_TEST"
)

// vmm is what differs between the Drivers the tests run under: the name the node's configuration
// selects and keys the Driver's section by, and the inputs naming its binary and that binary's
// digest. The kernel and the initrds are the same for both.
type vmm struct{ driver, section, binaryEnv, binarySHAEnv string }

var vmms = map[string]vmm{
	"firecracker":      {"firecracker", "firecracker", envFirecracker, envFirecrackerSHA},
	"cloud-hypervisor": {"cloud-hypervisor", "cloud_hypervisor", envCloudHypervisor, envCloudHypSHA},
}

// driver is the Driver the tests run under, chosen by MICA_E2E_DRIVER; it is the one input that
// selects it. A name that is not one of the two is refused in TestMain, never defaulted.
var driver vmm

var requiredInputs = []string{
	envMicad, envSupervisor, envConverterInitrd, envDriver,
	envKernel, envKernelSHA, envGuestInitrd, envGuestInitrdSHA, envConverterSHA, envFsckErofs, envMkfsErofs,
	envContainerd, envCrictl, envShim, envNodeAgent,
	envPreviousMicad, envPreviousVMM, envPreviousVMMSHA, envPreviousVersion, envMica,
	envDeviceReader, envNodeTest, envHost,
}

// TestMain checks the inputs, then runs the tests as root. The daemon starts supervisors, makes
// cgroups and mounts, which only root does; a user who is not root runs the tests again under
// passwordless sudo, as the other real tests of the repository do.
func TestMain(m *testing.M) {
	var missing []string
	inputs := requiredInputs
	if v, ok := vmms[os.Getenv(envDriver)]; ok {
		driver = v
		inputs = append(inputs[:len(inputs):len(inputs)], v.binaryEnv, v.binarySHAEnv)
	} else if os.Getenv(envDriver) != "" {
		fmt.Fprintf(os.Stderr, "%s is %q, not firecracker or cloud-hypervisor\n", envDriver, os.Getenv(envDriver))
		os.Exit(1)
	}
	for _, name := range inputs {
		if os.Getenv(name) == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		fmt.Fprintf(os.Stderr, "the end-to-end tests need %s; run them through `make test-e2e`\n", strings.Join(missing, ", "))
		os.Exit(1)
	}
	if os.Geteuid() != 0 {
		os.Exit(reexecUnderSudo())
	}
	os.Exit(m.Run())
}

// reexecUnderSudo runs this test binary again as root, with the same environment and arguments,
// and returns its exit code.
func reexecUnderSudo() int {
	if err := exec.Command("sudo", "-n", "true").Run(); err != nil {
		fmt.Fprintln(os.Stderr, "the end-to-end tests run as root, and this user is not root and has no passwordless sudo:", err)
		return 1
	}
	cmd := exec.Command("sudo", append(append([]string{"-n", "env"}, os.Environ()...), os.Args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			return exit.ExitCode()
		}
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}
