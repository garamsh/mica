package check_test

import (
	"archive/tar"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/tooling/packages/internal/pkgfile"
)

// scriptCall is one call of a package's scripts by a package manager, and what it asks systemd.
type scriptCall struct {
	by   string
	args []string
	want string
}

// TestScripts_RestartTheUnitOnAnUpgradeAndStopItOnARemovalAsEachPackageManagerCallsThem runs the
// scripts of micad's .deb, as dpkg and rpm call them, and its Arch package's .INSTALL, as pacman calls
// it, with a systemctl and a systemd-sysctl that record what they are asked, and reads what each call
// asked systemd to do. The scripts guard both with the directory systemd runs from, which the test
// points at a directory of its own, and run systemd-sysctl by its path, which the test points at its
// stand-in.
func TestScripts_RestartTheUnitOnAnUpgradeAndStopItOnARemovalAsEachPackageManagerCallsThem(t *testing.T) {
	// micad's post-install script applies its sysctl.d file before it reloads systemd (ADR 0087).
	const (
		install = "sysctl 60-mica.conf\ndaemon-reload\n"
		restart = install + "try-restart micad.service\n"
	)
	runScripts(t, build(t), "micad", []scriptCall{
		{"dpkg", []string{"sh", "postinst", "configure"}, install},
		{"dpkg", []string{"sh", "postinst", "configure", "0.0.9"}, restart},
		{"dpkg", []string{"sh", "prerm", "upgrade", "0.1.1"}, ""},
		{"dpkg", []string{"sh", "prerm", "remove"}, "disable --now micad.service\n"},
		{"dpkg", []string{"sh", "postrm", "remove"}, "daemon-reload\n"},
		{"rpm", []string{"sh", "postinst", "1"}, install},
		{"rpm", []string{"sh", "postinst", "2"}, restart},
		{"rpm", []string{"sh", "prerm", "1"}, ""},
		{"rpm", []string{"sh", "prerm", "0"}, "disable --now micad.service\n"},
		{"pacman", []string{"bash", "-c", `. ./INSTALL; post_install 0.1.0rc.1-1`}, install},
		{"pacman", []string{"bash", "-c", `. ./INSTALL; post_install 12.0.0-1`}, install},
		{"pacman", []string{"bash", "-c", `. ./INSTALL; post_upgrade 0.1.0rc.1-1 0.0.9-1`}, restart},
		{"pacman", []string{"bash", "-c", `. ./INSTALL; pre_remove 0.1.0rc.1-1`}, "disable --now micad.service\n"},
		{"pacman", []string{"bash", "-c", `. ./INSTALL; post_remove 0.1.0rc.1-1`}, "daemon-reload\n"},
	})
}

// A VMM package's upgrade restarts micad.service, which renders its configuration again with the new
// binary's digest and leaves the Machines running; its install restarts nothing, and its removal
// stops nothing, so micad and the Machines whose VMM started from the removed binary go on (ADR 0090).
// The control is micad's own scripts above, whose removal does stop its unit.
func TestScripts_RestartMicadOnAVMMUpgradeAndStopNothingOnItsRemoval(t *testing.T) {
	const restart = "daemon-reload\ntry-restart micad.service\n"
	built := build(t)
	for _, name := range []string{"mica-vmm-firecracker", "mica-vmm-cloud-hypervisor"} {
		t.Run(name, func(t *testing.T) {
			runScripts(t, built, name, []scriptCall{
				{"dpkg", []string{"sh", "postinst", "configure"}, "daemon-reload\n"},
				{"dpkg", []string{"sh", "postinst", "configure", "0.0.9"}, restart},
				{"dpkg", []string{"sh", "prerm", "upgrade", "0.1.1"}, ""},
				{"dpkg", []string{"sh", "prerm", "remove"}, ""},
				{"dpkg", []string{"sh", "postrm", "remove"}, "daemon-reload\n"},
				{"rpm", []string{"sh", "postinst", "1"}, "daemon-reload\n"},
				{"rpm", []string{"sh", "postinst", "2"}, restart},
				{"rpm", []string{"sh", "prerm", "0"}, ""},
				{"pacman", []string{"bash", "-c", `. ./INSTALL; post_install 0.1.0rc.1-1`}, "daemon-reload\n"},
				{"pacman", []string{"bash", "-c", `. ./INSTALL; post_upgrade 0.1.0rc.1-1 0.0.9-1`}, restart},
				{"pacman", []string{"bash", "-c", `. ./INSTALL; pre_remove 0.1.0rc.1-1`}, ""},
				{"pacman", []string{"bash", "-c", `. ./INSTALL; post_remove 0.1.0rc.1-1`}, "daemon-reload\n"},
			})
		})
	}
}

// runScripts runs the scripts of the package name in built as each call says, and fails unless each
// asks systemd what the call wants.
func runScripts(t *testing.T, built, name string, calls []scriptCall) {
	t.Helper()
	deb, err := pkgfile.Read(filepath.Join(built, name+"_0.1.0~rc.1_amd64.deb"))
	require.NoError(t, err)
	install := archMember(t, filepath.Join(built, name+"-0.1.0rc.1-1-x86_64.pkg.tar.zst"), ".INSTALL")

	dir := t.TempDir()
	booted := filepath.Join(dir, "systemd")
	require.NoError(t, os.Mkdir(booted, 0o755))
	stubs := filepath.Join(dir, "bin")
	log := filepath.Join(dir, "systemctl.log")
	write(t, filepath.Join(stubs, "systemctl"), "#!/bin/sh\necho \"$*\" >>\""+log+"\"\n", 0o755)
	write(t, filepath.Join(stubs, "systemd-sysctl"), "#!/bin/sh\necho \"sysctl $*\" >>\""+log+"\"\n", 0o755)
	// point returns script with its guard pointed at the test's directory and systemd-sysctl at the
	// stand-in, and fails unless the script has the guard, so the run below cannot pass for a script
	// that never reaches systemctl.
	point := func(script string) string {
		require.Contains(t, script, "[ -d /run/systemd/system ]")
		script = strings.ReplaceAll(script, "/usr/lib/systemd/systemd-sysctl", filepath.Join(stubs, "systemd-sysctl"))
		return strings.ReplaceAll(script, "/run/systemd/system", booted)
	}
	files := map[string]string{
		"postinst": point(deb.Scripts[pkgfile.PostInstall]), "prerm": point(deb.Scripts[pkgfile.PreRemove]),
		"postrm": point(deb.Scripts[pkgfile.PostRemove]), "INSTALL": point(install),
	}
	for name, content := range files {
		write(t, filepath.Join(dir, name), content, 0o755)
	}

	for _, c := range calls {
		require.NoError(t, os.RemoveAll(log))
		cmd := exec.Command(c.args[0], c.args[1:]...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "PATH="+stubs+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s %q: %s", c.by, c.args, out)
		got, err := os.ReadFile(log)
		if os.IsNotExist(err) {
			got, err = nil, nil
		}
		require.NoError(t, err)
		require.Equal(t, c.want, string(got), "%s %q", c.by, c.args)
	}
}

// archMember returns the regular file member of the Arch package pkg.
func archMember(t *testing.T, pkg, member string) string {
	t.Helper()
	f, err := os.Open(pkg)
	require.NoError(t, err)
	defer f.Close()
	z, err := zstd.NewReader(f)
	require.NoError(t, err)
	defer z.Close()
	r := tar.NewReader(z)
	for {
		h, err := r.Next()
		require.NoError(t, err, "no %s in %s", member, pkg)
		if h.Name == member {
			b, err := io.ReadAll(r)
			require.NoError(t, err)
			return string(b)
		}
	}
}
