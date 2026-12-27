package check_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/tooling/packages/internal/check"
	"github.com/garamsh/mica/tooling/packages/internal/pkgfile"
	"github.com/garamsh/mica/tooling/packages/internal/standin"
)

const tag = "v0.1.0-rc.1"

// build runs packaging/build.sh, as make packages does, on stand-in programs, guest files and VMMs
// for the tag, and returns the directory it wrote the packages to.
func build(t *testing.T) string {
	t.Helper()
	out, b, err := buildTag(t, tag)
	require.NoError(t, err, "%s", b)
	return out
}

// buildTag runs packaging/build.sh for version and returns the directory it wrote to and what it
// printed.
func buildTag(t *testing.T, version string) (string, []byte, error) {
	t.Helper()
	return buildIn(t, version, t.TempDir(), func() {})
}

// buildIn writes the stand-in inputs into in, runs change, and then runs packaging/build.sh for
// version on them.
func buildIn(t *testing.T, version, in string, change func()) (string, []byte, error) {
	t.Helper()
	require.NoError(t, standin.Inputs(in))
	change()
	out := t.TempDir()
	b, err := standin.Build(version, in, out)
	return out, b, err
}

func write(t *testing.T, name, content string, mode os.FileMode) {
	t.Helper()
	require.NoError(t, standin.Write(name, content, mode))
}

func TestDir_AcceptsEveryPackageTheBuildWrites(t *testing.T) {
	lines, err := check.Dir(build(t), tag, nil)
	require.NoError(t, err)
	require.Len(t, lines, 6)
	for i, name := range []string{"mica", "mica-guest", "micad", "mica-vmm-firecracker", "mica-vmm-cloud-hypervisor", "mica-node"} {
		require.True(t, strings.HasPrefix(lines[i], name+" 0.1.0~rc.1: "), lines[i])
		require.True(t, strings.HasSuffix(lines[i], ", in the .deb, the .rpm and the Arch package"), lines[i])
	}
}

func TestBuild_WritesAReleaseInEveryFormatAndRefusesAPreReleasePacmanWouldSortAfterIt(t *testing.T) {
	// A release's packages pass the check too: every format writes the version with no pre-release.
	out, b, err := buildTag(t, "v1.2.3")
	require.NoError(t, err, "%s", b)
	_, err = check.Dir(out, "v1.2.3", nil)
	require.NoError(t, err)
	for _, name := range []string{"micad_1.2.3_amd64.deb", "micad-1.2.3-1.x86_64.rpm", "micad-1.2.3-1-x86_64.pkg.tar.zst"} {
		require.FileExists(t, filepath.Join(out, name))
	}

	// pacman's vercmp sorts 1.2.31 after 1.2.3, so a pre-release that starts with a digit would
	// sort after its release; the control above builds the release and tag builds "rc.1".
	_, b, err = buildTag(t, "v1.2.3-1")
	require.Error(t, err)
	require.Contains(t, string(b), "packages: the version v1.2.3-1 is not v and a semantic version with no build metadata and no pre-release that starts with a digit")
}

func TestDir_RefusesAUnitSystemdWarnsAbout(t *testing.T) {
	built := build(t)
	// The control: the same packages, unchanged, pass.
	_, err := check.Dir(built, tag, nil)
	require.NoError(t, err)

	deb := filepath.Join(built, "micad_0.1.0~rc.1_amd64.deb")
	rewriteDebFile(t, deb, "./usr/lib/systemd/system/micad.service", func(s string) string { return s + "Bogus=1\n" })
	_, err = check.Dir(built, tag, nil)
	require.ErrorContains(t, err, "systemd-analyze verify micad.service")
	// systemd 255 (Ubuntu 24.04) says "Unknown key name", later releases "Unknown key".
	require.Regexp(t, `Unknown key (name )?'Bogus'`, err.Error())
}

func TestDir_RefusesAContainerdDropInThatRunsAnotherShimForAHandler(t *testing.T) {
	built := build(t)
	_, err := check.Dir(built, tag, nil)
	require.NoError(t, err, "the control: the drop-in as built names the package's shim for both handlers")

	deb := filepath.Join(built, "mica-node_0.1.0~rc.1_amd64.deb")
	rewriteDebFile(t, deb, "./etc/containerd/conf.d/20-mica.toml", func(s string) string {
		return strings.Replace(s, `runtime_path = "/usr/bin/containerd-shim-mica-v2"`, `runtime_path = "/usr/local/bin/containerd-shim-mica-v2"`, 1)
	})
	_, err = check.Dir(built, tag, nil)
	require.ErrorContains(t, err, `mica-node: /etc/containerd/conf.d/20-mica.toml has no line runtime_path = "/usr/bin/containerd-shim-mica-v2" in [plugins."io.containerd.cri.v1.runtime".containerd.runtimes.mica-light]`)
	require.NotContains(t, err.Error(), "runtimes.mica-computer]", "the other handler's lines are as built")
}

func TestDir_RefusesAK3sTemplateWhoseHandlerDoesNotPassTheProbesAnnotation(t *testing.T) {
	built := build(t)
	_, err := check.Dir(built, tag, nil)
	require.NoError(t, err, "the control: the template as built passes the annotation for both handlers")

	deb := filepath.Join(built, "mica-node_0.1.0~rc.1_amd64.deb")
	rewriteDebFile(t, deb, "./usr/share/mica-node/k3s/config-v3.toml.tmpl", func(s string) string {
		return strings.Replace(s, `  pod_annotations = ["sandbox.garam.sh/probes"]`+"\n", "", 1)
	})
	_, err = check.Dir(built, tag, nil)
	require.ErrorContains(t, err, `mica-node: /usr/share/mica-node/k3s/config-v3.toml.tmpl has no line pod_annotations = ["sandbox.garam.sh/probes"] in [plugins."io.containerd.cri.v1.runtime".containerd.runtimes.mica-light]`)
	require.NotContains(t, err.Error(), "runtimes.mica-computer]", "the other handler's lines are as built")
}

func TestDir_RefusesAnRPMWhoseLicenceIsNotTheOneADR0085Names(t *testing.T) {
	built := build(t)
	_, err := check.Dir(built, tag, nil)
	require.NoError(t, err, "the control: the packages as built")

	// The License tag's string, replaced in place by one of the same length, so the header's
	// offsets stay right.
	rpm := filepath.Join(built, "micad-0.1.0~rc.1-1.x86_64.rpm")
	b, err := os.ReadFile(rpm)
	require.NoError(t, err)
	old := []byte("LicenseRef-Proprietary")
	require.Equal(t, 1, bytes.Count(b, old), "the .rpm holds the licence once")
	other := append([]byte("Apache-2.0"), make([]byte, len(old)-len("Apache-2.0"))...)
	require.NoError(t, os.WriteFile(rpm, bytes.Replace(b, old, other, 1), 0o644))
	_, err = check.Dir(built, tag, nil)
	require.EqualError(t, err, `micad 0.1.0~rc.1-1: the .rpm's licence is "Apache-2.0", not "LicenseRef-Proprietary"`)
}

func TestDir_RefusesADirectoryWithoutEveryPackage(t *testing.T) {
	built := build(t)
	_, err := check.Dir(built, tag, nil)
	require.NoError(t, err, "the control: the directory as built")
	require.NoError(t, os.Remove(filepath.Join(built, "mica-guest-0.1.0~rc.1-1.x86_64.rpm")))
	_, err = check.Dir(built, tag, nil)
	require.EqualError(t, err, "mica-guest-0.1.0~rc.1-1.x86_64.rpm is missing")
}

// rewriteDebFile replaces the file member of the .deb's data.tar.gz with edit of its contents, so
// a test can change what one package installs.
func rewriteDebFile(t *testing.T, deb, member string, edit func(string) string) {
	t.Helper()
	b, err := os.ReadFile(deb)
	require.NoError(t, err)
	const magic = "!<arch>\n"
	require.True(t, bytes.HasPrefix(b, []byte(magic)))
	var out bytes.Buffer
	out.WriteString(magic)
	found := false
	for rest := b[len(magic):]; len(rest) > 0; {
		name := strings.TrimSpace(string(rest[:16]))
		var size int
		_, err := fmt.Sscan(string(rest[48:58]), &size)
		require.NoError(t, err)
		body := rest[60 : 60+size]
		rest = rest[min(len(rest), 60+size+size%2):]
		if name == "data.tar.gz" {
			body, found = rewriteTar(t, body, member, edit), true
		}
		fmt.Fprintf(&out, "%-16s%-12s%-6s%-6s%-8s%-10d`\n", name, "0", "0", "0", "100644", len(body))
		out.Write(body)
		if len(body)%2 == 1 {
			out.WriteByte('\n')
		}
	}
	require.True(t, found, "no data.tar.gz in %s", deb)
	require.NoError(t, os.WriteFile(deb, out.Bytes(), 0o644))
}

func rewriteTar(t *testing.T, gz []byte, member string, edit func(string) string) []byte {
	t.Helper()
	z, err := gzip.NewReader(bytes.NewReader(gz))
	require.NoError(t, err)
	r := tar.NewReader(z)
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	w := tar.NewWriter(zw)
	edited := false
	for {
		h, err := r.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		data, err := io.ReadAll(r)
		require.NoError(t, err)
		if h.Name == member {
			data, edited = []byte(edit(string(data))), true
			h.Size = int64(len(data))
		}
		require.NoError(t, w.WriteHeader(h))
		_, err = w.Write(data)
		require.NoError(t, err)
	}
	require.True(t, edited, "no %s in data.tar.gz", member)
	require.NoError(t, w.Close())
	require.NoError(t, zw.Close())
	return b.Bytes()
}

func TestDir_RefusesAnArchPackageThatIsNotTheDebInAnotherFormat(t *testing.T) {
	built := build(t)
	_, err := check.Dir(built, tag, nil)
	require.NoError(t, err, "the control: the packages as built")

	const micad = "micad-0.1.0rc.1-1-x86_64.pkg.tar.zst"
	for _, c := range []struct {
		member string
		edit   func(string) string
		want   string
	}{
		{".PKGINFO", func(s string) string {
			return strings.Replace(s, "license = LicenseRef-Proprietary\n", "license = Apache-2.0\n", 1)
		}, `micad 0.1.0rc.1-1: the Arch package's licence is "Apache-2.0", not "LicenseRef-Proprietary"`},
		{".PKGINFO", func(s string) string {
			return strings.Replace(s, "depend = mica=0.1.0rc.1-1\n", "depend = mica\n", 1)
		}, `micad 0.1.0rc.1-1: depends on ["mica" "mica-guest=0.1.0rc.1-1" "mica-vmm-firecracker=0.1.0rc.1-1" "e2fsprogs"], ` +
			`not ["mica=0.1.0rc.1-1" "mica-guest=0.1.0rc.1-1" "mica-vmm-firecracker=0.1.0rc.1-1" "e2fsprogs"]`},
		{".INSTALL", func(s string) string {
			return strings.Replace(s, "function post_upgrade() {\n", "function post_upgrade() {\nexit 0\n", 1)
		}, "micad: the Arch package's post-upgrade script is not the post-install script"},
		{".INSTALL", func(s string) string {
			return strings.Replace(s, "function pre_remove() {\n", "function pre_remove() {\nexit 0\n", 1)
		}, "micad: the .deb's and the Arch package's scripts differ"},
		{"usr/share/mica/micad.json.tmpl", func(s string) string { return s + " " },
			"micad: the Arch package's /usr/share/mica/micad.json.tmpl is not the .deb's"},
	} {
		dir := t.TempDir()
		require.NoError(t, exec.Command("cp", "-a", built+"/.", dir).Run())
		rewriteArch(t, filepath.Join(dir, micad), c.member, c.edit)
		_, err := check.Dir(dir, tag, nil)
		require.EqualError(t, err, c.want, "%s edited", c.member)
	}
}

// Each VMM package's vmm.json names the binary it installs, by its path and SHA-256, and the
// package's licence is the upstream one (ADR 0090). The control is the packages as built.
func TestDir_RefusesAVMMPackageWhoseManifestOrLicenceIsNotItsVMMs(t *testing.T) {
	built := build(t)
	_, err := check.Dir(built, tag, nil)
	require.NoError(t, err, "the control: the packages as built")

	const fc = "mica-vmm-firecracker_0.1.0~rc.1_amd64.deb"
	const manifest = "./usr/lib/mica/vmm/firecracker/vmm.json"
	const differs = "mica-vmm-firecracker: the Arch package's /usr/lib/mica/vmm/firecracker/vmm.json is not the .deb's\n"
	for _, c := range []struct {
		edit func(string) string
		want string
	}{
		{func(s string) string {
			return regexp.MustCompile(`"sha256": "[0-9a-f]{64}"`).ReplaceAllString(s, `"sha256": "`+strings.Repeat("0", 64)+`"`)
		},
			differs + "mica-vmm-firecracker: /usr/lib/mica/vmm/firecracker/vmm.json names /usr/lib/mica/vmm/firecracker/firecracker with SHA-256 " +
				strings.Repeat("0", 64) + ", and it has "},
		{func(s string) string {
			return strings.Replace(s, "/usr/lib/mica/vmm/firecracker/firecracker", "/usr/local/bin/firecracker", 1)
		}, differs + "mica-vmm-firecracker: /usr/lib/mica/vmm/firecracker/vmm.json names /usr/local/bin/firecracker, which is not the binary the package installs in /usr/lib/mica/vmm/firecracker"},
		{func(s string) string { return strings.Replace(s, `"v1.17.0"`, `"1.17.0"`, 1) },
			differs + `mica-vmm-firecracker: /usr/lib/mica/vmm/firecracker/vmm.json names the version "1.17.0", not an upstream tag`},
	} {
		dir := t.TempDir()
		require.NoError(t, exec.Command("cp", "-a", built+"/.", dir).Run())
		rewriteDebFile(t, filepath.Join(dir, fc), manifest, c.edit)
		_, err := check.Dir(dir, tag, nil)
		require.ErrorContains(t, err, c.want)
	}

	dir := t.TempDir()
	require.NoError(t, exec.Command("cp", "-a", built+"/.", dir).Run())
	rewriteArch(t, filepath.Join(dir, "mica-vmm-cloud-hypervisor-0.1.0rc.1-1-x86_64.pkg.tar.zst"), ".PKGINFO", func(s string) string {
		return strings.Replace(s, "license = Apache-2.0 AND BSD-3-Clause\n", "license = LicenseRef-Proprietary\n", 1)
	})
	_, err = check.Dir(dir, tag, nil)
	require.EqualError(t, err, `mica-vmm-cloud-hypervisor 0.1.0rc.1-1: the Arch package's licence is "LicenseRef-Proprietary", not "Apache-2.0 AND BSD-3-Clause"`)

	// A VMM package whose upgrade would not restart micad leaves micad's configuration naming the
	// digest of the binary it replaced.
	dir = t.TempDir()
	require.NoError(t, exec.Command("cp", "-a", built+"/.", dir).Run())
	rewriteArch(t, filepath.Join(dir, "mica-vmm-firecracker-0.1.0rc.1-1-x86_64.pkg.tar.zst"), ".INSTALL", func(s string) string {
		return strings.Replace(s, "restarts='micad.service'\n", "restarts=''\n", 1)
	})
	_, err = check.Dir(dir, tag, nil)
	require.ErrorContains(t, err, `the post-install script does not restart the other units ["micad.service"]`)
}

func TestBuild_RefusesAVMMVersionThatIsNotATag(t *testing.T) {
	in := t.TempDir()
	out, b, err := buildIn(t, tag, in, func() { write(t, filepath.Join(in, "vmm/firecracker/version"), "1.17.0\n", 0o644) })
	require.Error(t, err, "%s", out)
	require.Contains(t, string(b), `packages: vmm/firecracker/version holds "1.17.0", not a tag`)
}

func TestDir_RefusesADirectoryWithoutAnArchPackage(t *testing.T) {
	built := build(t)
	_, err := check.Dir(built, tag, nil)
	require.NoError(t, err, "the control: the directory as built")
	require.NoError(t, os.Remove(filepath.Join(built, "mica-0.1.0rc.1-1-x86_64.pkg.tar.zst")))
	_, err = check.Dir(built, tag, nil)
	require.EqualError(t, err, "mica-0.1.0rc.1-1-x86_64.pkg.tar.zst is missing")
}

// rewriteArch replaces the regular file member of the Arch package pkg, a zstd-compressed tar, with
// edit of its contents.
func rewriteArch(t *testing.T, pkg, member string, edit func(string) string) {
	t.Helper()
	f, err := os.Open(pkg)
	require.NoError(t, err)
	defer f.Close()
	z, err := zstd.NewReader(f)
	require.NoError(t, err)
	defer z.Close()
	r := tar.NewReader(z)
	var b bytes.Buffer
	zw, err := zstd.NewWriter(&b)
	require.NoError(t, err)
	w := tar.NewWriter(zw)
	edited := false
	for {
		h, err := r.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		data, err := io.ReadAll(r)
		require.NoError(t, err)
		if h.Name == member {
			data, edited = []byte(edit(string(data))), true
			h.Size = int64(len(data))
		}
		require.NoError(t, w.WriteHeader(h))
		_, err = w.Write(data)
		require.NoError(t, err)
	}
	require.True(t, edited, "no %s in %s", member, pkg)
	require.NoError(t, w.Close())
	require.NoError(t, zw.Close())
	require.NoError(t, os.WriteFile(pkg, b.Bytes(), 0o644))
}

// A release that restores saved VMs with an earlier VMM version installs that version's binary in
// the VMM's package and names it in vmm.json (ADR 0234). The control is the manifest as built.
func TestDir_ChecksTheEarlierVMMVersionsAPackageRestores(t *testing.T) {
	in := t.TempDir()
	versions := map[string][]string{"firecracker": {"1.16.2"}}
	out, b, err := buildIn(t, tag, in, func() {
		write(t, filepath.Join(in, "vmm/firecracker/restores/v1.16.2/firecracker"), "#!/bin/sh\necho earlier\n", 0o755)
	})
	require.NoError(t, err, "%s", b)
	_, err = check.Dir(out, tag, versions)
	require.NoError(t, err, "the control: the packages as built")

	deb := filepath.Join(out, "mica-vmm-firecracker_0.1.0~rc.1_amd64.deb")
	p, err := pkgfile.Read(deb)
	require.NoError(t, err)
	const restored = "/usr/lib/mica/vmm/firecracker/restores/v1.16.2/firecracker"
	require.Contains(t, p.Files, restored)
	var m struct {
		Restores []struct{ Version, Path, SHA256 string }
	}
	require.NoError(t, json.Unmarshal(p.Files["/usr/lib/mica/vmm/firecracker/vmm.json"].Data, &m))
	require.Len(t, m.Restores, 1)
	require.Equal(t, "v1.16.2", m.Restores[0].Version)
	require.Equal(t, restored, m.Restores[0].Path)

	rewriteDebFile(t, deb, "./usr/lib/mica/vmm/firecracker/vmm.json", func(s string) string {
		return strings.Replace(s, m.Restores[0].SHA256, strings.Repeat("0", 64), 1)
	})
	_, err = check.Dir(out, tag, versions)
	require.ErrorContains(t, err, restored+" with SHA-256 "+strings.Repeat("0", 64))
}

// The way make packages takes a release's earlier VMMs, from what tooling/*/fetch.sh wrote through
// packaging/vmm-inputs.sh and packaging/build.sh into the packages, and the check that they carry
// every one (ADR 0234).
func TestDir_RequiresThePackagesToCarryEveryVersionTheReleaseRestores(t *testing.T) {
	fetched := func(t *testing.T, bin, name, version string, restores ...string) string {
		dir := t.TempDir()
		write(t, filepath.Join(dir, bin), "#!/bin/sh\necho "+version+"\n", 0o755)
		write(t, filepath.Join(dir, "inputs.env"), name+"="+filepath.Join(dir, bin)+"\n"+name+"_VERSION="+version+"\n", 0o644)
		notices := []string{"LICENSE", "NOTICE", "THIRD-PARTY"}
		if bin == "cloud-hypervisor" {
			notices = []string{"Apache-2.0.txt", "BSD-3-Clause.txt"}
		}
		for _, n := range notices {
			write(t, filepath.Join(dir, bin+"-notices", n), "stand-in "+n+"\n", 0o644)
		}
		for _, v := range restores {
			write(t, filepath.Join(dir, "restores", v, bin), "#!/bin/sh\necho "+v+"\n", 0o755)
		}
		return dir
	}
	packages := func(t *testing.T, restores ...string) string {
		firecracker := fetched(t, "firecracker", "MICA_FIRECRACKER", "v1.17.0", restores...)
		cloudHypervisor := fetched(t, "cloud-hypervisor", "MICA_CLOUD_HYPERVISOR", "v54.0")
		in := t.TempDir()
		out, b, err := buildIn(t, tag, in, func() {
			b, err := exec.Command("../../../../packaging/vmm-inputs.sh", firecracker, cloudHypervisor, in).CombinedOutput()
			require.NoError(t, err, "%s", b)
		})
		require.NoError(t, err, "%s", b)
		return out
	}
	restored := map[string][]string{"firecracker": {"1.16.1", "1.16.2"}}

	_, err := check.Dir(packages(t, "v1.16.1", "v1.16.2"), tag, restored)
	require.NoError(t, err, "the control: every version the release restores")

	one := packages(t, "v1.16.2")
	_, err = check.Dir(one, tag, restored)
	require.ErrorContains(t, err, `restores the versions ["1.16.2"], and the release restores ["1.16.1" "1.16.2"]`)
	_, err = check.Dir(one, tag, nil)
	require.ErrorContains(t, err, `restores the versions ["1.16.2"], and the release restores []`)
}
