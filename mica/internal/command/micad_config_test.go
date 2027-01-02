package command_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const micadGuest = `{
  "kernels": {"naru": {"path": "/usr/lib/mica/guest/kernels/naru/vmlinux", "sha256": "1111111111111111111111111111111111111111111111111111111111111111"}},
  "default_kernel": "naru",
  "guest_initrd": {"path": "/usr/lib/mica/guest/guest-initrd.cpio", "sha256": "2222222222222222222222222222222222222222222222222222222222222222"},
  "converter_initrd": {"path": "/usr/lib/mica/guest/converter-initrd.cpio", "sha256": "3333333333333333333333333333333333333333333333333333333333333333"}
}`

const firecrackerManifest = `{"version": "v1.17.0", "path": "/usr/lib/mica/vmm/firecracker/firecracker", "sha256": "4444444444444444444444444444444444444444444444444444444444444444"}`

func writeIn(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	return p
}

// The template the micad package ships renders over the guest manifest and the VMM the
// mica-vmm-firecracker package names into micad's configuration, carrying their paths and digests.
func TestGenMicadConfig_RendersThePackagedTemplate(t *testing.T) {
	dir := t.TempDir()
	guest := writeIn(t, dir, "guest.json", micadGuest)
	writeIn(t, dir, "vmm/firecracker/vmm.json", firecrackerManifest)
	out := filepath.Join(dir, "run", "micad.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(out), 0o755))

	got, err := run(t, "gen", "micad-config", "--template", "../../../packaging/micad.json.tmpl", "--guest", guest,
		"--vmm-dir", filepath.Join(dir, "vmm"), "--out", out)
	require.NoError(t, err, got)
	assert.Equal(t, "wrote "+out+"\n", got)

	fi, err := os.Stat(out)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	raw, err := os.ReadFile(out)
	require.NoError(t, err)
	var cfg struct {
		Firecracker struct {
			Binary        string                                   `json:"binary"`
			BinarySHA256  string                                   `json:"binary_sha256"`
			Kernels       map[string]struct{ Path, SHA256 string } `json:"kernels"`
			DefaultKernel string                                   `json:"default_kernel"`
			Initrd        string                                   `json:"initrd"`
			InitrdSHA256  string                                   `json:"initrd_sha256"`
		} `json:"firecracker"`
		Conversion struct {
			Kernel       string `json:"kernel"`
			KernelSHA256 string `json:"kernel_sha256"`
			Initrd       string `json:"initrd"`
		} `json:"conversion"`
	}
	require.NoError(t, json.Unmarshal(raw, &cfg))
	assert.Equal(t, "/usr/lib/mica/vmm/firecracker/firecracker", cfg.Firecracker.Binary)
	assert.Equal(t, "4444444444444444444444444444444444444444444444444444444444444444", cfg.Firecracker.BinarySHA256)
	assert.Equal(t, "naru", cfg.Firecracker.DefaultKernel)
	assert.Equal(t, "/usr/lib/mica/guest/kernels/naru/vmlinux", cfg.Firecracker.Kernels["naru"].Path)
	assert.Equal(t, "/usr/lib/mica/guest/guest-initrd.cpio", cfg.Firecracker.Initrd)
	assert.Equal(t, "2222222222222222222222222222222222222222222222222222222222222222", cfg.Firecracker.InitrdSHA256)
	assert.Equal(t, "/usr/lib/mica/guest/kernels/naru/vmlinux", cfg.Conversion.Kernel)
	assert.Equal(t, "1111111111111111111111111111111111111111111111111111111111111111", cfg.Conversion.KernelSHA256)
	assert.Equal(t, "/usr/lib/mica/guest/converter-initrd.cpio", cfg.Conversion.Initrd)
}

// A template that names a key the manifest lacks, or that renders something other than JSON, writes
// nothing and leaves the configuration of the last start as it was. The control is the same
// template with the key the manifest has, written as JSON, which replaces the file.
func TestGenMicadConfig_Refuses(t *testing.T) {
	dir := t.TempDir()
	guest := writeIn(t, dir, "guest.json", micadGuest)
	control := writeIn(t, dir, "control.tmpl", `{"kernel": {{json .default_kernel}}}`)
	out := writeIn(t, dir, "micad.json", "last start")
	got, err := run(t, "gen", "micad-config", "--template", control, "--guest", guest, "--out", out)
	require.NoError(t, err, got)
	raw, err := os.ReadFile(out)
	require.NoError(t, err)
	require.JSONEq(t, `{"kernel": "naru"}`, string(raw))

	for name, tc := range map[string]struct{ template, want string }{
		"missing key": {`{"kernel": {{json .no_such_key}}}`, `map has no entry for key "no_such_key"`},
		"not JSON":    {`{"kernel": {{.default_kernel}}}`, "is not JSON"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			guest := writeIn(t, dir, "guest.json", micadGuest)
			tmpl := writeIn(t, dir, "micad.json.tmpl", tc.template)
			out := writeIn(t, dir, "micad.json", "last start")

			got, err := run(t, "gen", "micad-config", "--template", tmpl, "--guest", guest, "--out", out)
			require.Error(t, err)
			assert.Contains(t, got, tc.want)
			raw, err := os.ReadFile(out)
			require.NoError(t, err)
			assert.Equal(t, "last start", string(raw))
		})
	}
}

// Each subdirectory of --vmm-dir is a VMM by its name, and one installed beside another is offered
// beside it, so a template can name either. A --vmm-dir that does not exist is a host with no VMM
// package: the packaged template, which names Firecracker's, then fails naming the key. Without
// --vmm-dir the template is executed over the guest manifest alone, as before ADR 0090.
func TestGenMicadConfig_OffersEachInstalledVMMByItsDirectory(t *testing.T) {
	dir := t.TempDir()
	guest := writeIn(t, dir, "guest.json", micadGuest)
	writeIn(t, dir, "vmm/firecracker/vmm.json", firecrackerManifest)
	writeIn(t, dir, "vmm/cloud_hypervisor/vmm.json",
		`{"version": "v54.0", "path": "/usr/lib/mica/vmm/cloud_hypervisor/cloud-hypervisor", "sha256": "5555555555555555555555555555555555555555555555555555555555555555"}`)
	writeIn(t, dir, "vmm/README", "a file beside the directories is not a VMM")
	tmpl := writeIn(t, dir, "micad.json.tmpl",
		`{"fc": {{json .vmm.firecracker.path}}, "ch": {{json .vmm.cloud_hypervisor.sha256}}, "v": {{json .vmm.cloud_hypervisor.version}}, "k": {{json .default_kernel}}}`)
	out := filepath.Join(dir, "micad.json")

	got, err := run(t, "gen", "micad-config", "--template", tmpl, "--guest", guest, "--vmm-dir", filepath.Join(dir, "vmm"), "--out", out)
	require.NoError(t, err, got)
	raw, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.JSONEq(t, `{"fc": "/usr/lib/mica/vmm/firecracker/firecracker",
		"ch": "5555555555555555555555555555555555555555555555555555555555555555", "v": "v54.0", "k": "naru"}`, string(raw))

	got, err = run(t, "gen", "micad-config", "--template", "../../../packaging/micad.json.tmpl", "--guest", guest,
		"--vmm-dir", filepath.Join(dir, "none"), "--out", out)
	require.Error(t, err)
	assert.Contains(t, got, `map has no entry for key "firecracker"`)

	plain := writeIn(t, dir, "plain.tmpl", `{"k": {{json .default_kernel}}}`)
	got, err = run(t, "gen", "micad-config", "--template", plain, "--guest", guest, "--out", out)
	require.NoError(t, err, got)
	got, err = run(t, "gen", "micad-config", "--template", tmpl, "--guest", guest, "--out", out)
	require.Error(t, err)
	assert.Contains(t, got, `map has no entry for key "vmm"`)
}

// A VMM directory without a manifest, or with one that names no version, a path that is not
// absolute or a digest that is not one, writes nothing, nor does a guest manifest that has the key
// --vmm-dir gives.
func TestGenMicadConfig_RefusesAVMMItCannotRead(t *testing.T) {
	for name, tc := range map[string]struct{ guest, manifest, want string }{
		"no manifest":     {micadGuest, "", "vmm.json: no such file or directory"},
		"not a manifest":  {micadGuest, `{"path": "/x", "sha256": "` + strings.Repeat("4", 64) + `", "version": "v1", "extra": 1}`, `unknown field "extra"`},
		"no version":      {micadGuest, `{"path": "/x", "sha256": "` + strings.Repeat("4", 64) + `"}`, "names no version"},
		"relative path":   {micadGuest, `{"version": "v1", "path": "x", "sha256": "` + strings.Repeat("4", 64) + `"}`, `the path "x" is not absolute and clean`},
		"unclean path":    {micadGuest, `{"version": "v1", "path": "/a/../x", "sha256": "` + strings.Repeat("4", 64) + `"}`, `the path "/a/../x" is not absolute and clean`},
		"bad digest":      {micadGuest, `{"version": "v1", "path": "/x", "sha256": "` + strings.Repeat("A", 64) + `"}`, "is not 64 lowercase hex digits"},
		"guest names vmm": {`{"default_kernel": "naru", "vmm": {}}`, firecrackerManifest, "has the key vmm, which --vmm-dir gives"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			guest := writeIn(t, dir, "guest.json", tc.guest)
			require.NoError(t, os.MkdirAll(filepath.Join(dir, "vmm/firecracker"), 0o755))
			if tc.manifest != "" {
				writeIn(t, dir, "vmm/firecracker/vmm.json", tc.manifest)
			}
			tmpl := writeIn(t, dir, "micad.json.tmpl", `{"k": {{json .default_kernel}}}`)
			out := writeIn(t, dir, "micad.json", "last start")

			got, err := run(t, "gen", "micad-config", "--template", tmpl, "--guest", guest, "--vmm-dir", filepath.Join(dir, "vmm"), "--out", out)
			require.Error(t, err)
			assert.Contains(t, got, tc.want)
			raw, err := os.ReadFile(out)
			require.NoError(t, err)
			assert.Equal(t, "last start", string(raw))
		})
	}
}

func TestGenMicadConfig_NeedsEveryFlag(t *testing.T) {
	_, err := run(t, "gen", "micad-config", "--template", "t", "--guest", "g")
	require.EqualError(t, err, "--out is required")
}

// The restores a package's vmm.json lists reach the section that names its
// binary, so a template from before them still has the node restore with them,
// and a section that states its own keeps it.
func TestGenMicadConfig_GivesASectionItsPackagesRestores(t *testing.T) {
	dir := t.TempDir()
	guest := writeIn(t, dir, "guest.json", micadGuest)
	sum := strings.Repeat("6", 64)
	writeIn(t, dir, "vmm/firecracker/vmm.json", `{"version": "v1.17.0", "path": "/vmm/firecracker", "sha256": "`+sum+`",
		"restores": [{"version": "v1.16.2", "path": "/vmm/restores/v1.16.2/firecracker", "sha256": "`+sum+`"}]}`)
	out := filepath.Join(dir, "micad.json")
	render := func(template string) (string, string) {
		tmpl := writeIn(t, dir, "micad.json.tmpl", template)
		got, err := run(t, "gen", "micad-config", "--template", tmpl, "--guest", guest, "--vmm-dir", filepath.Join(dir, "vmm"), "--out", out)
		require.NoError(t, err, got)
		raw, err := os.ReadFile(out)
		require.NoError(t, err)
		return string(raw), got
	}
	written, said := render(`{"driver": "firecracker", "firecracker": {"binary": {{json .vmm.firecracker.path}}}}`)
	assert.JSONEq(t, `{"driver": "firecracker", "firecracker": {"binary": "/vmm/firecracker",
		"restores": [{"version": "1.16.2", "binary": "/vmm/restores/v1.16.2/firecracker", "binary_sha256": "`+sum+`"}]}}`, written)
	assert.NotContains(t, said, "restores none")

	own := `{"firecracker": {"binary": "/vmm/firecracker", "restores": []}}`
	written, said = render(own)
	assert.Equal(t, own, written)
	assert.NotContains(t, said, "restores none")

	another := `{"firecracker": {"binary": "/opt/firecracker"}}`
	written, said = render(another)
	assert.Equal(t, another, written)
	assert.Contains(t, said, "firecracker names the binary /opt/firecracker and not the package's /vmm/firecracker, so it restores none")
}
