// Package confinetest gives tests that start confined processes what the kernel asks for: root and a
// cgroup of their own. It gets both where the tests run as root already or have passwordless sudo,
// which the GitHub-hosted runner has. Elsewhere such tests are skipped, and in CI, where CI is set,
// that is a failure.
package confinetest

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/garamsh/mica/host/internal/devices/confine"
)

// MemoryBytes is the most memory the confined processes of a test have together.
const MemoryBytes = 1 << 30

const (
	// programsEnv is the directory with the built programs.
	programsEnv = "MICA_CONFINE_PROGRAMS"
	// cgroupEnv is the cgroup the tests may use.
	cgroupEnv = "MICA_CONFINE_CGROUP"
)

// Users are who confined processes run as.
var Users = confine.Users{First: 4242, Count: 4}

// Main is a package's TestMain. It builds the programs, each a name and its package, and runs the test
// binary again with what the tests need, or as it is where that is not to be had.
func Main(m *testing.M, programs map[string]string) {
	if Privileged() {
		os.Exit(m.Run())
	}
	sudo := os.Geteuid() != 0
	if sudo && exec.Command("sudo", "-n", "true").Run() != nil {
		if os.Getenv("CI") != "" {
			fmt.Fprintln(os.Stderr, "the tests need root or passwordless sudo")
			os.Exit(1)
		}
		os.Exit(m.Run())
	}
	code, err := again(sudo, programs)
	if err != nil {
		fmt.Fprintln(os.Stderr, "run the tests with what they need:", err)
		os.Exit(1)
	}
	os.Exit(code)
}

// Privileged says whether the tests have what they need.
func Privileged() bool { return os.Getenv(cgroupEnv) != "" && os.Geteuid() == 0 }

// Cgroup is the tests' cgroup.
func Cgroup() string { return os.Getenv(cgroupEnv) }

// Program puts a program Main built in a directory of its own, as the file as, and answers its path. It
// skips the test where the tests are not privileged.
func Program(t *testing.T, name, as string) string {
	t.Helper()
	if !Privileged() {
		t.Skip("needs root or passwordless sudo")
	}
	raw, err := os.ReadFile(filepath.Join(os.Getenv(programsEnv), name))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, as)
	if err := errors.Join(os.Chmod(dir, 0o755), os.WriteFile(path, raw, 0o755)); err != nil {
		t.Fatal(err)
	}
	return path
}

func again(sudo bool, programs map[string]string) (int, error) {
	dir, err := os.MkdirTemp("", "mica-confine")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(dir)
	if err := os.Chmod(dir, 0o755); err != nil {
		return 0, err
	}
	for name, pkg := range programs {
		build := exec.Command("go", "build", "-o", filepath.Join(dir, name), pkg)
		build.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := build.CombinedOutput(); err != nil {
			return 0, fmt.Errorf("build %s: %w: %s", pkg, err, out)
		}
	}
	// A test binary is built in a directory only its builder may enter.
	self, err := os.Executable()
	if err != nil {
		return 0, err
	}
	binary := filepath.Join(dir, "tests")
	if out, err := exec.Command("cp", self, binary).CombinedOutput(); err != nil {
		return 0, fmt.Errorf("copy the test binary: %w: %s", err, out)
	}

	cgroup := filepath.Join("/sys/fs/cgroup", fmt.Sprintf("mica-confine-test-%d", os.Getpid()))
	argv := append([]string{"env", programsEnv + "=" + dir, cgroupEnv + "=" + cgroup, binary}, os.Args[1:]...)
	remove := []string{"rmdir", cgroup}
	if sudo {
		argv, remove = append([]string{"sudo", "-n"}, argv...), append([]string{"sudo", "-n"}, remove...)
	}
	// confine.New makes the directory.
	defer func() { _ = exec.Command(remove[0], remove[1:]...).Run() }()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err = cmd.Run()
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		return max(1, exit.ExitCode()), nil
	}
	return 0, err
}
