package pkgfile_test

import (
	"archive/tar"
	"bytes"
	"encoding/binary"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/tooling/packages/internal/pkgfile"
)

// config is an nfpm configuration with a dependency of each spelling, a setuid file, a file owned by
// another user, a directory, the three scripts and an Arch package's post-upgrade script.
const config = `name: probe
arch: amd64
platform: linux
version: 1.2.3
release: 4
maintainer: probe <probe@example.com>
description: probe
license: LicenseRef-Proprietary
depends:
  - other = 2.0-1
  - newer >= 1:3.0
  - plain
contents:
  - src: probe
    dst: /usr/bin/probe
    file_info: {mode: 04755}
  - src: probe.conf
    dst: /etc/probe.conf
    file_info: {mode: 0640, owner: nobody, group: nogroup}
  - dst: /var/lib/probe
    type: dir
    file_info: {mode: 0750}
scripts:
  postinstall: postinstall
  preremove: preremove
  postremove: postremove
archlinux:
  scripts:
    postupgrade: postupgrade
`

// buildRPM writes an .rpm of config with the nfpm that tooling/nfpm pins, as packaging/build.sh
// does, and returns its path.
func buildRPM(t *testing.T) string {
	t.Helper()
	return buildPackage(t, "rpm", "probe.rpm")
}

// buildPackage writes a package of config in the format packager names with the nfpm that
// tooling/nfpm pins, as packaging/build.sh does, and returns its path.
func buildPackage(t *testing.T, packager, target string) string {
	t.Helper()
	dir := t.TempDir()
	build := exec.Command("go", "build", "-o", filepath.Join(dir, "nfpm"), "github.com/goreleaser/nfpm/v2/cmd/nfpm")
	build.Dir = "../../../nfpm"
	// nfpm builds with the Go its own module names, as in packaging/build.sh.
	mod, err := os.ReadFile(filepath.Join(build.Dir, "go.mod"))
	require.NoError(t, err)
	version := regexp.MustCompile(`(?m)^go (\S+)$`).FindSubmatch(mod)
	require.NotNil(t, version, "tooling/nfpm/go.mod has a go line")
	build.Env = append(os.Environ(), "GOWORK=off", "GOTOOLCHAIN=go"+string(version[1]))
	out, err := build.CombinedOutput()
	require.NoError(t, err, "%s", out)
	for name, content := range map[string]string{
		"nfpm.yaml": config, "probe": "#!/bin/sh\n", "probe.conf": "probe\n",
		"postinstall": "echo installed\n", "preremove": "echo removing\n", "postremove": "echo removed\n",
		"postupgrade": "echo upgraded\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	}
	pack := exec.Command("./nfpm", "package", "--config", "nfpm.yaml", "--packager", packager, "--target", target)
	pack.Dir = dir
	out, err = pack.CombinedOutput()
	require.NoError(t, err, "%s", out)
	return filepath.Join(dir, target)
}

// headerStart returns where the header of the rpm b starts: it is the second header structure, after
// the 96-byte lead and the signature header.
func headerStart(t *testing.T, b []byte) int {
	t.Helper()
	magic := []byte{0x8e, 0xad, 0xe8, 0x01}
	require.Equal(t, 96, bytes.Index(b, magic), "the signature header follows the lead")
	i := bytes.Index(b[96+16:], magic)
	require.Positive(t, i, "no header after the signature header")
	return 96 + 16 + i
}

func TestRead_ReadsWhatNfpmWroteIntoAnRPM(t *testing.T) {
	p, err := pkgfile.Read(buildRPM(t))
	require.NoError(t, err)
	require.Equal(t, pkgfile.Package{
		Name:    "probe",
		Version: "1.2.3-4",
		Depends: []string{"other = 2.0-1", "newer >= 1:3.0", "plain"},
		Files: map[string]pkgfile.File{
			"/usr/bin/probe":  {Mode: fs.ModeSetuid | 0o755, Owner: "root", Group: "root"},
			"/etc/probe.conf": {Mode: 0o640, Owner: "nobody", Group: "nogroup"},
		},
		Scripts: map[string]string{
			pkgfile.PostInstall: "echo installed\n", pkgfile.PreRemove: "echo removing\n", pkgfile.PostRemove: "echo removed\n",
		},
		License: "LicenseRef-Proprietary",
	}, p)
}

func TestRead_RefusesAnRPMCutShortOfItsHeader(t *testing.T) {
	name := buildRPM(t)
	whole, err := pkgfile.Read(name)
	require.NoError(t, err, "the control: the rpm as nfpm wrote it")
	b, err := os.ReadFile(name)
	require.NoError(t, err)

	start := headerStart(t, b)
	count, size := binary.BigEndian.Uint32(b[start+8:]), binary.BigEndian.Uint32(b[start+12:])
	end := start + 16 + 16*int(count) + int(size)
	require.Less(t, end, len(b), "the payload follows the header")

	cut := filepath.Join(t.TempDir(), "cut.rpm")
	for n := range end {
		require.NoError(t, os.WriteFile(cut, b[:n], 0o644))
		_, err := pkgfile.Read(cut)
		require.Error(t, err, "cut after %d of the header's %d bytes", n, end)
	}
	require.NoError(t, os.WriteFile(cut, b[:end], 0o644))
	p, err := pkgfile.Read(cut)
	require.NoError(t, err, "the payload is not read")
	require.Equal(t, whole, p)
}

func TestRead_RefusesAnRPMWithoutItsMagic(t *testing.T) {
	name := buildRPM(t)
	b, err := os.ReadFile(name)
	require.NoError(t, err)
	_, err = pkgfile.Read(name)
	require.NoError(t, err, "the control: the rpm as nfpm wrote it")

	for _, c := range []struct {
		at   int
		want string
	}{
		{0, "not an rpm: no lead"},
		{96, "signature header: no header magic"},
		{headerStart(t, b), "header: no header magic"},
	} {
		bad := bytes.Clone(b)
		bad[c.at] ^= 0xff
		cut := filepath.Join(t.TempDir(), "bad.rpm")
		require.NoError(t, os.WriteFile(cut, bad, 0o644))
		_, err := pkgfile.Read(cut)
		require.EqualError(t, err, cut+": "+c.want)
	}
}

func TestRead_RefusesAnRPMWhoseEntriesDoNotFitItsData(t *testing.T) {
	name := buildRPM(t)
	b, err := os.ReadFile(name)
	require.NoError(t, err)
	_, err = pkgfile.Read(name)
	require.NoError(t, err, "the control: the rpm as nfpm wrote it")

	start := headerStart(t, b)
	// entry returns where the index entry of tag is: tag, type, offset and count, 4 bytes each.
	entry := func(tag uint32) int {
		for i := range int(binary.BigEndian.Uint32(b[start+8:])) {
			if e := start + 16 + 16*i; binary.BigEndian.Uint32(b[e:]) == tag {
				return e
			}
		}
		require.Failf(t, "no entry", "the header has no tag %d", tag)
		return 0
	}
	for _, c := range []struct {
		tag, field, value uint32
		want              string
	}{
		{1000, 8, 1 << 30, "header: tag 1000 starts past the data"},
		{1117, 12, 1 << 20, "header: tag 1117 runs past the data"},
		{1030, 12, 1 << 20, "header: tag 1030 runs past the data"},
		{1030, 12, 1, "header: 3 file name(s) but a file tag of 1 entries"},
	} {
		bad := bytes.Clone(b)
		binary.BigEndian.PutUint32(bad[entry(c.tag)+int(c.field):], c.value)
		cut := filepath.Join(t.TempDir(), "bad.rpm")
		require.NoError(t, os.WriteFile(cut, bad, 0o644))
		_, err := pkgfile.Read(cut)
		require.EqualError(t, err, cut+": "+c.want)
	}

	// The first file's directory index, in the data, points past the directories.
	bad := bytes.Clone(b)
	data := start + 16 + 16*int(binary.BigEndian.Uint32(b[start+8:]))
	binary.BigEndian.PutUint32(bad[data+int(binary.BigEndian.Uint32(b[entry(1116)+8:])):], 1<<20)
	cut := filepath.Join(t.TempDir(), "bad.rpm")
	require.NoError(t, os.WriteFile(cut, bad, 0o644))
	_, err = pkgfile.Read(cut)
	require.ErrorContains(t, err, "names directory 1048576 of ")
}

func TestRead_ReadsWhatNfpmWroteIntoAnArchPackage(t *testing.T) {
	p, err := pkgfile.Read(buildPackage(t, "archlinux", "probe"+pkgfile.ArchExt))
	require.NoError(t, err)
	require.Equal(t, pkgfile.Package{
		Name:    "probe",
		Version: "1.2.3-4",
		// An Arch package spells a dependency as its configuration does.
		Depends: []string{"other = 2.0-1", "newer >= 1:3.0", "plain"},
		Files: map[string]pkgfile.File{
			"/usr/bin/probe": {Mode: fs.ModeSetuid | 0o755, Owner: "root", Group: "root", Data: []byte("#!/bin/sh\n")},
			// nfpm's archlinux packager records no owner for a regular file (arch/arch.go,
			// createFilesInTar), so pacman extracts it as root, whatever the configuration says.
			"/etc/probe.conf": {Mode: 0o640, Owner: "root", Group: "root", Data: []byte("probe\n")},
		},
		Scripts: map[string]string{
			pkgfile.PostInstall: "echo installed\n", pkgfile.PreRemove: "echo removing\n", pkgfile.PostRemove: "echo removed\n",
			pkgfile.PostUpgrade: "echo upgraded\n",
		},
		License: "LicenseRef-Proprietary",
	}, p)
}

func TestRead_RefusesAnArchPackageWithoutItsPackageInfoOrWithAScriptItCannotSplit(t *testing.T) {
	name := buildPackage(t, "archlinux", "probe"+pkgfile.ArchExt)
	_, err := pkgfile.Read(name)
	require.NoError(t, err, "the control: the package as nfpm wrote it")
	members := readArch(t, name)
	require.Contains(t, members, ".PKGINFO")
	require.Contains(t, members, ".INSTALL")

	for _, c := range []struct {
		member, content, want string
	}{
		{".PKGINFO", "", "no .PKGINFO names the package"},
		{".PKGINFO", "# Generated by nfpm\npkgname = probe\n", ".PKGINFO names no package or no version"},
		{".INSTALL", "echo outside\nfunction post_install() {\necho installed\n\n}\n\n", ".INSTALL: does not start with a function"},
		{".INSTALL", "function post_install() {\necho installed\n", ".INSTALL: the function post_install does not end with a line holding }"},
		{".INSTALL", "function post_install() {\na\n\n}\n\nfunction post_install() {\nb\n\n}\n\n", ".INSTALL: the function post_install is defined twice"},
	} {
		edited := maps.Clone(members)
		if c.content == "" {
			delete(edited, c.member)
		} else {
			edited[c.member] = c.content
		}
		bad := filepath.Join(t.TempDir(), "bad"+pkgfile.ArchExt)
		writeArch(t, bad, edited)
		_, err := pkgfile.Read(bad)
		require.EqualError(t, err, bad+": "+c.want)
	}
}

// readArch returns the regular file members of the Arch package name by their names.
func readArch(t *testing.T, name string) map[string]string {
	t.Helper()
	f, err := os.Open(name)
	require.NoError(t, err)
	defer f.Close()
	z, err := zstd.NewReader(f)
	require.NoError(t, err)
	defer z.Close()
	members := map[string]string{}
	r := tar.NewReader(z)
	for {
		h, err := r.Next()
		if err == io.EOF {
			return members
		}
		require.NoError(t, err)
		if h.Typeflag == tar.TypeReg {
			b, err := io.ReadAll(r)
			require.NoError(t, err)
			members[h.Name] = string(b)
		}
	}
}

// writeArch writes members as the regular files of a zstd-compressed tar at name.
func writeArch(t *testing.T, name string, members map[string]string) {
	t.Helper()
	var b bytes.Buffer
	zw, err := zstd.NewWriter(&b)
	require.NoError(t, err)
	w := tar.NewWriter(zw)
	for _, m := range slices.Sorted(maps.Keys(members)) {
		require.NoError(t, w.WriteHeader(&tar.Header{Name: m, Mode: 0o644, Size: int64(len(members[m])), Typeflag: tar.TypeReg}))
		_, err := w.Write([]byte(members[m]))
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	require.NoError(t, zw.Close())
	require.NoError(t, os.WriteFile(name, b.Bytes(), 0o644))
}
