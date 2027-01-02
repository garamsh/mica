//go:build e2e_real

package e2e_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/runtimeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// node is a running micad, the built binary, with the selected Driver over the pinned inputs,
// a state directory on an ext4 with fs-verity, and the fixture registry it trusts.
type node struct {
	t        *testing.T
	work     string
	stateDir string
	registry *registry
	client   v1alpha2.RuntimeServiceClient
	cgroups  []string
	// alternateKernelSHA is the digest of the file the kernel name "alternate" maps to.
	alternateKernelSHA string

	// credentialsFile is the registry.credentials_file the node's configuration names, or "".
	credentialsFile string

	// micad is the daemon binary startDaemon runs.
	micad string

	// bootIDFile is the file the daemon sees as the host's boot identity, or "" when it sees the
	// host's own.
	bootIDFile string

	socket     string
	configFile string
	logFile    *os.File
	// cmd is the daemon process now running or last run, and exited carries its end.
	cmd    *exec.Cmd
	exited chan error
}

// startNode brings a node up and returns it once its runtime API answers. The test's cleanup
// stops it and everything it started, and removes what it made.
func startNode(t *testing.T) *node {
	t.Helper()
	return startNodeWith(t)
}

// nodeOption changes a node's configuration before the daemon starts. It runs once the fixture
// registry is up and before the configuration is written.
type nodeOption func(n *node, config map[string]any)

// withRegistryCredential gives the node a registry.credentials_file that holds this username and
// password for the fixture registry, and keeps its path so that the test can rewrite it.
func withRegistryCredential(user, password string) nodeOption {
	return func(n *node, config map[string]any) {
		n.credentialsFile = filepath.Join(n.work, "registry-credentials.json")
		n.writeRegistryCredential(user, password)
		config["registry"] = map[string]any{"credentials_file": n.credentialsFile}
	}
}

// writeRegistryCredential replaces the content of the node's credentials file with one username and
// password for the fixture registry. The new file is closed to group and others and takes the
// old one's place whole, so a read never sees half of it.
func (n *node) writeRegistryCredential(user, password string) {
	n.t.Helper()
	raw, err := json.Marshal(map[string]any{n.registry.host: map[string]string{"username": user, "password": password}})
	require.NoError(n.t, err)
	next := n.credentialsFile + ".next"
	require.NoError(n.t, os.WriteFile(next, raw, 0o600))
	require.NoError(n.t, os.Chmod(next, 0o600))
	require.NoError(n.t, os.Rename(next, n.credentialsFile))
}

// startNodeWith is startNode with changes to the node's configuration.
func startNodeWith(t *testing.T, options ...nodeOption) *node {
	t.Helper()
	work, err := os.MkdirTemp("", "mica-e2e-")
	require.NoError(t, err)
	// The VMMs run as users of the node's UID range, which pass through this directory.
	require.NoError(t, os.Chmod(work, 0o755))
	n := &node{t: t, work: work, micad: os.Getenv(envMicad)}
	t.Cleanup(n.remove)

	n.stateDir = n.mountVerityExt4()
	n.registry = startRegistry(t, work)

	inputs := filepath.Join(work, "inputs")
	require.NoError(t, os.Mkdir(inputs, 0o755))
	stage := func(env string, mode os.FileMode) string {
		return copyFile(t, os.Getenv(env), filepath.Join(inputs, filepath.Base(os.Getenv(env))), mode)
	}
	binary := stage(driver.binaryEnv, 0o755)
	kernel := stage(envKernel, 0o644)
	alternate, alternateSHA := alternateKernel(t, kernel, filepath.Join(inputs, "alternate-vmlinux"))
	n.alternateKernelSHA = alternateSHA
	supervisor := stage(envSupervisor, 0o755)
	guestInitrd := copyFile(t, os.Getenv(envGuestInitrd), filepath.Join(inputs, "guest-initrd.cpio"), 0o644)
	converterInitrd := copyFile(t, os.Getenv(envConverterInitrd), filepath.Join(inputs, "converter-initrd.cpio"), 0o644)

	// One cgroup each for the supervisors, the Machines' VMMs and the converter VMs' VMMs, named
	// for this node's directory so that no two nodes meet.
	base := "/sys/fs/cgroup/" + filepath.Base(work)
	supervisors := base + "-supervisors"
	require.NoError(t, os.Mkdir(supervisors, 0o755))
	n.cgroups = []string{supervisors, base, base + "-conversion"}

	n.socket = filepath.Join(work, "micad.sock")
	config := map[string]any{
		"socket":    map[string]any{"path": n.socket, "mode": "0600"},
		"state_dir": n.stateDir,
		"driver":    driver.driver,
		"disk":      map[string]any{"mkfs": mkfsExt4()},
		driver.section: map[string]any{
			"binary": binary, "binary_sha256": os.Getenv(driver.binarySHAEnv),
			// Two names for two files with their own digests, the second the CI kernel with the
			// version it reports changed: the tests tell the default from the other, and a guest
			// tells which it booted.
			"kernels": map[string]any{
				"default":   map[string]any{"path": kernel, "sha256": os.Getenv(envKernelSHA)},
				"alternate": map[string]any{"path": alternate, "sha256": alternateSHA},
			},
			"default_kernel": "default",
			"initrd":         guestInitrd, "initrd_sha256": os.Getenv(envGuestInitrdSHA),
		},
		"conversion": map[string]any{
			"kernel": kernel, "kernel_sha256": os.Getenv(envKernelSHA),
			"initrd": converterInitrd, "initrd_sha256": os.Getenv(envConverterSHA),
			"converter": "e2e-converter",
			"vcpus":     2, "memory_bytes": 512 << 20,
			"output_bytes": 256 << 20, "name_set_bytes": 1 << 20,
			"limit": "5m",
		},
		"supervision":   map[string]any{"binary": supervisor, "cgroup": supervisors, "vmm_cgroup": base},
		"vmm_uid_range": map[string]any{"first": 100000, "count": 1000},
		// Without a network section the node names a tap that was never made, and the VMM is
		// refused it. The prefix is one a runner does not route.
		"network": map[string]any{
			"ipv4_prefix": "10.77.0.0/24", "ipv4_gateway": "10.77.0.1", "resolvers": []string{"10.77.0.1"},
		},
		"pull_timeout": "8m",
		"boot_timeout": "2m",
		"call_timeout": "10m",
	}
	for _, option := range options {
		option(n, config)
	}
	raw, err := json.Marshal(config)
	require.NoError(t, err)
	n.configFile = filepath.Join(work, "micad.json")
	require.NoError(t, os.WriteFile(n.configFile, raw, 0o600))

	n.logFile, err = os.Create(filepath.Join(work, "micad.log"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = n.logFile.Close() })
	t.Cleanup(n.stop)
	n.startDaemon()

	// The tests ran on the Driver they were told to: a node that served another would pass them
	// without having exercised the one under test.
	info, err := n.client.GetRuntimeInfo(context.Background(), &v1alpha2.GetRuntimeInfoRequest{})
	require.NoError(t, err)
	require.Len(t, info.GetDrivers(), 1)
	require.Equal(t, driver.driver, info.GetDrivers()[0].GetDriver().GetName(), "the Driver the node runs")
	return n
}

// startDaemon starts the daemon on the node's configuration and returns once its runtime API
// answers, which it does after the daemon has reattached to the Machines that are running.
func (n *node) startDaemon() {
	n.t.Helper()
	// The daemon, its supervisors and their virtiofsd keep only the capabilities micad.service
	// bounds them to, so a call that needs one the unit leaves out fails here as on a host.
	args := []string{"--bounding-set", unitBoundingSet(n.t), "--", n.micad, "-config", n.configFile}
	if n.bootIDFile != "" {
		// A mount namespace of the daemon's own in which only /proc is private, so that the bind
		// reaches no other process while every other mount propagates as it does without it. The
		// supervisors the daemon starts inherit the namespace.
		args = append([]string{"unshare", "--mount", "--propagation", "unchanged", "sh", "-c",
			`mount --make-private /proc && mount --bind "$1" /proc/sys/kernel/random/boot_id && shift && exec "$@"`,
			"sh", n.bootIDFile, "setpriv"}, args...)
	} else {
		args = append([]string{"setpriv"}, args...)
	}
	cmd := exec.Command(args[0], args[1:]...)
	// The daemon trusts the fixture registry's authority and no other.
	cmd.Env = append(os.Environ(), "SSL_CERT_FILE="+n.registry.caFile)
	cmd.Stdout, cmd.Stderr = n.logFile, n.logFile
	require.NoError(n.t, cmd.Start())
	exited := make(chan error, 1)
	// Closed after the one error it carries, so a receiver that comes after dial took the error
	// (stopDaemon) returns at once instead of waiting for a second one.
	go func() { exited <- cmd.Wait(); close(exited) }()
	n.cmd, n.exited = cmd, exited
	n.client = n.dial(n.socket, exited)
	// The bound took: the daemon's bounding set is narrower than this test's, which is root's.
	require.NotEqual(n.t, statusOf(n.t, os.Getpid())["CapBnd"], statusOf(n.t, cmd.Process.Pid)["CapBnd"], "the daemon's bounding set")
	if n.bootIDFile != "" {
		// The bind took: the daemon reads the boot identity the test set, not the host's.
		seen, err := os.ReadFile(fmt.Sprintf("/proc/%d/root/proc/sys/kernel/random/boot_id", cmd.Process.Pid))
		require.NoError(n.t, err)
		want, err := os.ReadFile(n.bootIDFile)
		require.NoError(n.t, err)
		require.Equal(n.t, string(want), string(seen), "the boot identity the daemon reads")
	}
}

// unitBoundingSet returns the CapabilityBoundingSet of packaging/systemd/micad.service as setpriv's
// --bounding-set takes it: every capability dropped, then each the unit names added again.
func unitBoundingSet(t *testing.T) string {
	t.Helper()
	unit, err := os.ReadFile(filepath.Join("..", "packaging", "systemd", "micad.service"))
	require.NoError(t, err)
	for line := range strings.SplitSeq(string(unit), "\n") {
		names, ok := strings.CutPrefix(line, "CapabilityBoundingSet=")
		if !ok {
			continue
		}
		set := []string{"-all"}
		for name := range strings.FieldsSeq(names) {
			c, ok := strings.CutPrefix(name, "CAP_")
			require.True(t, ok, "%q in the unit's CapabilityBoundingSet is not a capability's name", name)
			set = append(set, "+"+strings.ToLower(c))
		}
		return strings.Join(set, ",")
	}
	t.Fatal("micad.service sets no CapabilityBoundingSet")
	return ""
}

// restartDaemon ends the daemon the way a service manager does and starts it again. The
// supervisors and the VMMs under them are not the daemon's to end, and run meanwhile.
func (n *node) restartDaemon() {
	n.t.Helper()
	n.stopDaemon()
	n.startDaemon()
}

// dial connects to the runtime API once the daemon serves it, and fails if the daemon exits first.
func (n *node) dial(socket string, exited <-chan error) v1alpha2.RuntimeServiceClient {
	n.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-exited:
			n.t.Fatalf("micad exited before it served: %v\n%s", err, n.log())
		default:
		}
		if _, err := os.Stat(socket); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			conn, err := runtimeapi.Dial(ctx, socket)
			cancel()
			if err == nil {
				n.t.Cleanup(func() { _ = conn.Close() })
				return v1alpha2.NewRuntimeServiceClient(conn)
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	n.t.Fatalf("micad did not serve %s within 60s\n%s", socket, n.log())
	return nil
}

// log is what the daemon wrote, which a failing test prints.
func (n *node) log() string {
	b, err := os.ReadFile(filepath.Join(n.work, "micad.log"))
	if err != nil {
		return "no daemon log: " + err.Error()
	}
	return "micad log:\n" + string(b)
}

// stopDaemon ends the daemon with SIGTERM, and with a kill if it has not ended in 30 seconds.
func (n *node) stopDaemon() {
	_ = n.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-n.exited:
	case <-time.After(30 * time.Second):
		_ = n.cmd.Process.Kill()
		<-n.exited
	}
}

// stop ends the daemon, then every process left in the cgroups it used, and prints the daemon's
// log when the test failed.
func (n *node) stop() {
	if n.t.Failed() {
		n.t.Log(n.log())
		n.t.Log(n.conversionLogs())
	}
	n.stopDaemon()
	for _, cgroup := range n.cgroups {
		killCgroup(cgroup)
	}
}

// conversionLogs is the tail of what each converter VM left in the state directory: the
// supervisor's log in the VM's state directory, and vmm.log in its run directory, which holds the
// VMM's output and the guest's serial console. They say whether the guest never listened or the
// converter's initrd failed.
func (n *node) conversionLogs() string {
	const tail = 20000
	var b strings.Builder
	dirs, _ := filepath.Glob(filepath.Join(n.stateDir, "conversions", "*"))
	machines, _ := filepath.Glob(filepath.Join(n.stateDir, "machines", "*"))
	dirs = append(dirs, machines...)
	if len(dirs) == 0 {
		return "no VM state directory under " + n.stateDir
	}
	for _, dir := range dirs {
		for _, name := range []string{"supervisor.log", filepath.Join("run", "vmm.log")} {
			path := filepath.Join(dir, name)
			raw, err := os.ReadFile(path)
			if err != nil {
				fmt.Fprintf(&b, "%s: %v\n", path, err)
				continue
			}
			if len(raw) > tail {
				raw = raw[len(raw)-tail:]
			}
			fmt.Fprintf(&b, "%s (tail):\n%s\n", path, raw)
		}
	}
	return b.String()
}

// remove unmounts the state directory and deletes what the node made. It runs after stop.
func (n *node) remove() {
	for _, cgroup := range n.cgroups {
		removeCgroup(cgroup)
	}
	mount := filepath.Join(n.work, "mnt")
	if _, err := os.Stat(mount); err == nil {
		for i := range 20 {
			if err := exec.Command("umount", mount).Run(); err == nil {
				break
			}
			time.Sleep(250 * time.Millisecond)
			if i == 19 {
				_ = exec.Command("umount", "-l", mount).Run()
			}
		}
	}
	_ = os.RemoveAll(n.work)
}

// mountVerityExt4 makes an ext4 with the fs-verity feature in a file and mounts it, as the Image
// Store needs, and returns the state directory in it.
func (n *node) mountVerityExt4() string {
	n.t.Helper()
	image := filepath.Join(n.work, "fs.img")
	mount := filepath.Join(n.work, "mnt")
	for _, step := range [][]string{
		{"truncate", "-s", "2G", image},
		{mkfsExt4(), "-q", "-F", "-b", "4096", "-O", "verity", image},
		{"mkdir", mount},
		{"mount", "-o", "loop", image, mount},
	} {
		out, err := exec.Command(step[0], step[1:]...).CombinedOutput()
		require.NoError(n.t, err, "%s: %s", strings.Join(step, " "), out)
	}
	return filepath.Join(mount, "state")
}

// mkfsExt4 returns the path of mkfs.ext4, which sits in a directory of administrators' tools that
// a PATH can omit.
func mkfsExt4() string {
	if p, err := exec.LookPath("mkfs.ext4"); err == nil {
		return p
	}
	for _, p := range []string{"/sbin/mkfs.ext4", "/usr/sbin/mkfs.ext4"} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return "mkfs.ext4"
}

// copyFile copies a file and returns the copy's path.
func copyFile(t *testing.T, from, to string, mode os.FileMode) string {
	t.Helper()
	in, err := os.Open(from)
	require.NoError(t, err)
	defer in.Close()
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	require.NoError(t, err)
	_, err = io.Copy(out, in)
	require.NoError(t, err)
	require.NoError(t, out.Close())
	require.NoError(t, os.Chmod(to, mode))
	return to
}

// alternateKernel writes a copy of the kernel file to `to` in which the version the kernel reports,
// "#1 SMP ..." wherever the file holds it, reads "#2 SMP ...", and returns the copy's path
// and SHA-256. The edit keeps the file's length and touches only that text.
func alternateKernel(t *testing.T, from, to string) (string, string) {
	t.Helper()
	raw, err := os.ReadFile(from)
	require.NoError(t, err)
	require.Positive(t, bytes.Count(raw, []byte("#1 SMP ")), "the kernel file holds its version")
	changed := bytes.ReplaceAll(raw, []byte("#1 SMP "), []byte("#2 SMP "))
	require.Len(t, changed, len(raw))
	require.NoError(t, os.WriteFile(to, changed, 0o644))
	digest := sha256.Sum256(changed)
	require.NotEqual(t, os.Getenv(envKernelSHA), hex.EncodeToString(digest[:]), "the alternate kernel differs from the default")
	return to, hex.EncodeToString(digest[:])
}

// killCgroup kills every process in the cgroup and the cgroups under it.
func killCgroup(path string) {
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.WriteFile(filepath.Join(p, "cgroup.kill"), []byte("1"), 0o644)
		}
		return nil
	})
}

// removeCgroup removes the cgroup and the ones under it, deepest first, retrying while the kernel
// releases the processes that were killed.
func removeCgroup(path string) {
	var dirs []string
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			dirs = append(dirs, p)
		}
		return nil
	})
	for _, dir := range slices.Backward(dirs) {
		for range 40 {
			err := os.Remove(dir)
			if err == nil || errors.Is(err, fs.ErrNotExist) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
}

// pull publishes an image of the layers to the fixture registry and pulls it through the runtime
// API, the call a client makes, and returns its reference.
func (n *node) pull(t *testing.T, name string, layers ...[]byte) ref {
	t.Helper()
	return n.pullWith(t, name, []string{"/bin/hello"}, layers...)
}

// pullBootable pulls an image whose entrypoint is the static program of testdata/entry, which
// prints a line and stays running, in a layer below the given ones.
func (n *node) pullBootable(t *testing.T, name string, layers ...[]byte) ref {
	t.Helper()
	return n.pullEntry(t, name, nil, layers...)
}

// pullEntry is pullBootable with arguments to the entrypoint, which testdata/entry reads as the
// command of an exec: "exit N" makes the entrypoint end by itself with code N.
func (n *node) pullEntry(t *testing.T, name string, args []string, layers ...[]byte) ref {
	t.Helper()
	program, err := entryProgram()
	require.NoError(t, err)
	base := layer(dir("bin"), executable("bin/entry", string(program)))
	return n.pullWith(t, name, append([]string{"/bin/entry"}, args...), append([][]byte{base}, layers...)...)
}

// pullEntryAs is pullEntry for an image whose configuration names a user, in the OCI form.
func (n *node) pullEntryAs(t *testing.T, name, user string, args []string, layers ...[]byte) ref {
	t.Helper()
	program, err := entryProgram()
	require.NoError(t, err)
	base := layer(dir("bin"), executable("bin/entry", string(program)))
	r := n.registry.publishAs(name, user, append([]string{"/bin/entry"}, args...), append([][]byte{base}, layers...)...)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	_, err = n.client.PullImage(ctx, &v1alpha2.PullImageRequest{Image: &v1alpha2.ImageRef{Repository: r.Repository, Digest: r.Digest}})
	require.NoError(t, err, "pull %s@%s", r.Repository, r.Digest)
	return r
}

// pullEntryIn is pullEntry for an image whose configuration names a working directory.
func (n *node) pullEntryIn(t *testing.T, name, workingDir string, args []string, layers ...[]byte) ref {
	t.Helper()
	program, err := entryProgram()
	require.NoError(t, err)
	base := layer(dir("bin"), executable("bin/entry", string(program)))
	r := n.registry.publishConfigured(name, "", workingDir, append([]string{"/bin/entry"}, args...), append([][]byte{base}, layers...)...)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	_, err = n.client.PullImage(ctx, &v1alpha2.PullImageRequest{Image: &v1alpha2.ImageRef{Repository: r.Repository, Digest: r.Digest}})
	require.NoError(t, err, "pull %s@%s", r.Repository, r.Digest)
	return r
}

// arm arms the node's fencing deadline, which Start refuses to go without.
func (n *node) arm(t *testing.T) {
	t.Helper()
	n.renew(t, time.Hour, 1)
}

// renew renews the node's fencing deadline and returns the status the call answers.
func (n *node) renew(t *testing.T, length time.Duration, number uint64) *v1alpha2.DeadlineStatus {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	renewed, err := n.client.RenewDeadline(ctx, &v1alpha2.RenewDeadlineRequest{Length: durationpb.New(length), RenewalNumber: number})
	require.NoError(t, err)
	return renewed.Status
}

// errFirstLineIn is what the sink of entrypointOutput returns to stop the read.
var errFirstLineIn = errors.New("the first line is in")

// entrypointOutput reads what the Machine's entrypoint has written so far, from the start of its
// output until the first line is in.
func (n *node) entrypointOutput(t *testing.T, ctx context.Context, machine string) string {
	t.Helper()
	return n.firstLineOf(t, ctx, machine, "entrypoint")
}

// firstLineOf reads what the command execID of the Machine has written so far, from the start of
// its output until the first line is in.
func (n *node) firstLineOf(t *testing.T, ctx context.Context, machine, execID string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var out strings.Builder
	_, err := v1alpha2.ReadExecOutput(ctx, n.client, machine, execID, 0, func(c *v1alpha2.OutputChunk) error {
		out.Write(c.GetData())
		if strings.Contains(out.String(), "\n") {
			return errFirstLineIn
		}
		return nil
	})
	require.ErrorIs(t, err, errFirstLineIn, "the output of %s so far: %q", execID, out.String())
	return out.String()
}

// entryProgram builds testdata/entry once as a static binary for the guest's architecture.
var entryProgram = sync.OnceValues(func() ([]byte, error) {
	out, err := os.MkdirTemp("", "mica-e2e-entry-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(out)
	binary := filepath.Join(out, "entry")
	cmd := exec.Command(filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-o", binary, "./testdata/entry")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if combined, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("build testdata/entry: %v\n%s", err, combined)
	}
	return os.ReadFile(binary)
})

func (n *node) pullWith(t *testing.T, name string, entrypoint []string, layers ...[]byte) ref {
	t.Helper()
	r := n.registry.publish(name, entrypoint, layers...)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	_, err := n.client.PullImage(ctx, &v1alpha2.PullImageRequest{Image: &v1alpha2.ImageRef{Repository: r.Repository, Digest: r.Digest}})
	require.NoError(t, err, "pull %s@%s", r.Repository, r.Digest)
	return r
}

// erofsOf returns the path of the EROFS file the cache holds for the image pulled by the digest,
// read from the cache's OCI layout: the index entry annotated with the digest, its manifest, and
// the manifest's one layer.
func (n *node) erofsOf(t *testing.T, digest string) string {
	t.Helper()
	images := filepath.Join(n.stateDir, "images")
	var index struct {
		Manifests []struct {
			Digest      string            `json:"digest"`
			Annotations map[string]string `json:"annotations"`
		} `json:"manifests"`
	}
	readJSON(t, filepath.Join(images, "index.json"), &index)
	for _, entry := range index.Manifests {
		if entry.Annotations["io.mica.image.digest"] != digest {
			continue
		}
		var manifest struct {
			Layers []struct {
				Digest string `json:"digest"`
			} `json:"layers"`
		}
		readJSON(t, blobPath(images, entry.Digest), &manifest)
		require.Len(t, manifest.Layers, 1, "the cache's manifest for %s holds one layer", digest)
		return blobPath(images, manifest.Layers[0].Digest)
	}
	t.Fatalf("the cache's index lists no image pulled as %s", digest)
	return ""
}

func blobPath(images, digest string) string {
	return filepath.Join(images, "blobs", "sha256", strings.TrimPrefix(digest, "sha256:"))
}

func readJSON(t *testing.T, path string, into any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, into), "decode %s", path)
}

// tree returns what the EROFS file holds, read by extracting it with the pinned fsck.erofs, as
// root: a whiteout left in the image would extract as a character device, and shows as a special
// file in the tree, never as an absent one. A directory is "name/", a regular file "name=content",
// and anything else "name!mode".
func tree(t *testing.T, erofs string) []string {
	t.Helper()
	target := filepath.Join(t.TempDir(), "extracted")
	require.NoError(t, os.Mkdir(target, 0o755))
	var stderr bytes.Buffer
	cmd := exec.Command(os.Getenv(envFsckErofs), "--extract="+target, erofs)
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Run(), "fsck.erofs: %s", stderr.String())

	var entries []string
	require.NoError(t, filepath.WalkDir(target, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(target, p)
		if err != nil || rel == "." {
			return err
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		switch {
		case info.IsDir():
			entries = append(entries, rel+"/")
		case info.Mode().IsRegular():
			content, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			entries = append(entries, fmt.Sprintf("%s=%s", rel, content))
		default:
			entries = append(entries, fmt.Sprintf("%s!%s", rel, info.Mode().Type()))
		}
		return nil
	}))
	return entries
}
