package confine_test

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/garamsh/mica/host/internal/devices/confine"
)

// What holds a device reader is the kernel's, so these tests run real processes, as root and with a
// cgroup of their own. TestMain runs the test binary again to get both, by the first that works:
// already root; passwordless sudo, which the GitHub-hosted runner has; a user namespace with the
// IDs of /etc/subuid, in a cgroup beside this process's own, which a systemd user session may make.
// Where none works the tests fail, and none is skipped.
const (
	// programsEnv is the directory with the built probe.
	programsEnv = "MICA_CONFINE_PROGRAMS"
	// cgroupEnv is the cgroup the tests may use, whose controllers are on.
	cgroupEnv = "MICA_CONFINE_CGROUP"
	// holderEnv makes the test binary a program that starts a reader and waits to be killed.
	holderEnv = "MICA_CONFINE_HOLDER"
)

const readerUser = 4242

func TestMain(m *testing.M) {
	if program := os.Getenv(holderEnv); program != "" {
		hold(program)
	}
	if os.Getenv(cgroupEnv) != "" && os.Geteuid() == 0 {
		os.Exit(m.Run())
	}
	code, err := runPrivileged()
	if err != nil {
		fmt.Fprintln(os.Stderr, "run the tests with what they need:", err)
		os.Exit(1)
	}
	os.Exit(code)
}

// hold starts a reader that ignores the end of its connection, says its number and waits.
func hold(program string) {
	fail := func(err error) {
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
	}
	s, err := confine.New(confine.Config{Program: program, Cgroup: os.Getenv(cgroupEnv), User: readerUser})
	fail(err)
	p, err := s.Start("held", 64<<20)
	fail(err)
	_, err = fmt.Fprintln(p.Conn, "deaf")
	fail(err)
	_, err = io.ReadFull(p.Conn, make([]byte, 3))
	fail(err)
	fmt.Println("pid", p.PID())
	select {}
}

func runPrivileged() (int, error) {
	dir, err := os.MkdirTemp("", "mica-confine")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(dir)
	if err := os.Chmod(dir, 0o755); err != nil {
		return 0, err
	}
	build := exec.Command("go", "build", "-o", filepath.Join(dir, "probe"), "./testdata/probe")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		return 0, fmt.Errorf("build the probe: %w: %s", err, out)
	}
	// A test binary is built in a directory only its builder may enter.
	self, err := os.Executable()
	if err != nil {
		return 0, err
	}
	binary := filepath.Join(dir, "confine.test")
	if out, err := exec.Command("cp", self, binary).CombinedOutput(); err != nil {
		return 0, fmt.Errorf("copy the test binary: %w: %s", err, out)
	}

	sudo := os.Geteuid() != 0 && exec.Command("sudo", "-n", "true").Run() == nil
	env := func(cgroup string) []string {
		return []string{"env", programsEnv + "=" + dir, cgroupEnv + "=" + cgroup, binary}
	}
	name := fmt.Sprintf("mica-confine-test-%d", os.Getpid())
	if os.Geteuid() == 0 || sudo {
		cgroup := filepath.Join("/sys/fs/cgroup", name)
		argv := append(env(cgroup), os.Args[1:]...)
		remove := []string{"rmdir", cgroup}
		if sudo {
			argv, remove = append([]string{"sudo", "-n"}, argv...), append([]string{"sudo", "-n"}, remove...)
		}
		// New makes the directory.
		defer func() { _ = exec.Command(remove[0], remove[1:]...).Run() }()
		return run(exec.Command(argv[0], argv[1:]...))
	}

	cgroup, own, err := delegated(name)
	if err != nil {
		return 0, err
	}
	defer func() {
		for _, d := range []string{own, filepath.Join(cgroup, "readers"), cgroup} {
			_ = os.Remove(d)
		}
	}()
	in, err := os.Open(own)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	argv := append([]string{"--user", "--map-users=auto", "--map-groups=auto", "--setuid=0", "--setgid=0"}, env(filepath.Join(cgroup, "readers"))...)
	cmd := exec.Command("unshare", append(argv, os.Args[1:]...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(in.Fd())}
	return run(cmd)
}

func run(cmd *exec.Cmd) (int, error) {
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err := cmd.Run()
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		return max(1, exit.ExitCode()), nil
	}
	return 0, err
}

// delegated makes a cgroup beside this process's own that the namespace's root may use, though the
// directory is another user's there, and one in it for the tests themselves: a process is moved
// only between cgroups below one its mover may write to.
func delegated(name string) (cgroup, own string, err error) {
	raw, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", "", err
	}
	_, path, ok := strings.Cut(strings.TrimSpace(string(raw)), "0::/")
	if !ok {
		return "", "", fmt.Errorf("this process is in no cgroup v2: %q", raw)
	}
	cgroup = filepath.Join("/sys/fs/cgroup", filepath.Dir(path), name)
	own = filepath.Join(cgroup, "tests")
	readers := filepath.Join(cgroup, "readers")
	for _, d := range []string{cgroup, own, readers} {
		if err := os.Mkdir(d, 0o755); err != nil {
			return "", "", err
		}
	}
	if err := os.WriteFile(filepath.Join(cgroup, "cgroup.subtree_control"), []byte("+memory +pids"), 0o644); err != nil {
		return "", "", err
	}
	// A test of a limit that is not there must not take the memory of the host.
	if err := os.WriteFile(filepath.Join(cgroup, "memory.max"), []byte("512M"), 0o644); err != nil {
		return "", "", err
	}
	for path, mode := range map[string]os.FileMode{
		filepath.Join(cgroup, "cgroup.procs"): 0o666, readers: 0o777,
		filepath.Join(readers, "cgroup.subtree_control"): 0o666, filepath.Join(readers, "cgroup.procs"): 0o666,
	} {
		if err := os.Chmod(path, mode); err != nil {
			return "", "", err
		}
	}
	return cgroup, own, nil
}
