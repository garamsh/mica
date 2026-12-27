package confine_test

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/garamsh/mica/host/internal/devices/confine"
)

// What holds a device reader is the kernel's, so these tests run real processes, as root and with a
// cgroup of their own. TestMain runs the test binary again to get both, where it is root already or has
// passwordless sudo, which the GitHub-hosted runner has. Elsewhere the tests are skipped, and in CI,
// where CI is set, that is a failure.
const (
	// programsEnv is the directory with the built probe.
	programsEnv = "MICA_CONFINE_PROGRAMS"
	// cgroupEnv is the cgroup the tests may use, whose controllers are on.
	cgroupEnv = "MICA_CONFINE_CGROUP"
	// holderEnv makes the test binary a program that starts a reader and waits to be killed.
	holderEnv = "MICA_CONFINE_HOLDER"
)

const readerUser = 4242

// unprivileged says that this process can not get what the tests need.
var unprivileged bool

func TestMain(m *testing.M) {
	if program := os.Getenv(holderEnv); program != "" {
		hold(program)
	}
	if os.Getenv(cgroupEnv) != "" && os.Geteuid() == 0 {
		os.Exit(m.Run())
	}
	sudo := os.Geteuid() != 0
	if sudo && exec.Command("sudo", "-n", "true").Run() != nil {
		if os.Getenv("CI") != "" {
			fmt.Fprintln(os.Stderr, "the tests need root or passwordless sudo")
			os.Exit(1)
		}
		unprivileged = true
		os.Exit(m.Run())
	}
	code, err := runPrivileged(sudo)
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

func runPrivileged(sudo bool) (int, error) {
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

	cgroup := filepath.Join("/sys/fs/cgroup", fmt.Sprintf("mica-confine-test-%d", os.Getpid()))
	argv := append([]string{"env", programsEnv + "=" + dir, cgroupEnv + "=" + cgroup, binary}, os.Args[1:]...)
	remove := []string{"rmdir", cgroup}
	if sudo {
		argv, remove = append([]string{"sudo", "-n"}, argv...), append([]string{"sudo", "-n"}, remove...)
	}
	// New makes the directory.
	defer func() { _ = exec.Command(remove[0], remove[1:]...).Run() }()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err = cmd.Run()
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		return max(1, exit.ExitCode()), nil
	}
	return 0, err
}
