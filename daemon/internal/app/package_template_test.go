package app_test

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
	"text/template"

	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/daemon/internal/app"
)

// packageGuest is what mvmctl gen mvmd-config executes the template over on a packaged host and in
// the node agent's image: the guest manifest the mvm-guest package installs (ADR 0080) with the key
// vmm it adds from the vmm.json each mvm-vmm-* package installs (ADR 0090).
const packageGuest = `{
  "kernels": {"naru": {"path": "/usr/lib/mvmd/guest/kernels/naru/vmlinux", "sha256": "1111111111111111111111111111111111111111111111111111111111111111"}},
  "default_kernel": "naru",
  "guest_initrd": {"path": "/usr/lib/mvmd/guest/guest-initrd.cpio", "sha256": "2222222222222222222222222222222222222222222222222222222222222222"},
  "converter_initrd": {"path": "/usr/lib/mvmd/guest/converter-initrd.cpio", "sha256": "3333333333333333333333333333333333333333333333333333333333333333"},
  "vmm": {
    "firecracker": {"version": "v1.17.0", "path": "/usr/lib/mvmd/vmm/firecracker/firecracker", "sha256": "4444444444444444444444444444444444444444444444444444444444444444"},
    "cloud_hypervisor": {"version": "v54.0", "path": "/usr/lib/mvmd/vmm/cloud_hypervisor/cloud-hypervisor", "sha256": "5555555555555555555555555555555555555555555555555555555555555555"}
  }
}`

// packageVMMs is each VMM's digest in packageGuest, by the Driver that boots it.
var packageVMMs = map[string]string{
	app.DriverFirecracker:     "4444444444444444444444444444444444444444444444444444444444444444",
	app.DriverCloudHypervisor: "5555555555555555555555555555555555555555555555555555555555555555",
}

// renderPackageTemplate executes the template over packageGuest the way mvmctl gen mvmd-config
// executes it.
func renderPackageTemplate(t *testing.T, raw string) []byte {
	t.Helper()
	tmpl, err := template.New("mvmd.json.tmpl").Option("missingkey=error").Funcs(template.FuncMap{
		"json": func(v any) (string, error) {
			b, err := json.Marshal(v)
			return string(b), err
		},
	}).Parse(raw)
	require.NoError(t, err)
	var guest map[string]any
	require.NoError(t, json.Unmarshal([]byte(packageGuest), &guest))
	var out bytes.Buffer
	require.NoError(t, tmpl.Execute(&out, guest))
	return out.Bytes()
}

// The example template the mvmd package ships, rendered over the guest manifest the way
// mvmctl gen mvmd-config renders it, is a configuration mvmd starts from.
func TestConfig_ParsesThePackagedTemplate(t *testing.T) {
	raw, err := os.ReadFile("../../../packaging/mvmd.json.tmpl")
	require.NoError(t, err)
	out := renderPackageTemplate(t, string(raw))

	cfg, err := app.ParseConfig(out)
	require.NoError(t, err, string(out))
	require.Equal(t, app.DriverFirecracker, cfg.Driver)
	require.Equal(t, "/usr/lib/mvmd/vmm/firecracker/firecracker", cfg.Firecracker.Binary)
	require.Equal(t, "4444444444444444444444444444444444444444444444444444444444444444", cfg.Firecracker.BinarySHA256)
	require.Equal(t, "/sys/fs/cgroup/mvmd-supervisors", cfg.Supervision.Cgroup)
}
