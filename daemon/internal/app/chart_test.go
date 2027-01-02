package app_test

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/garamsh/mica/daemon/internal/app"
)

// chartDir is the install bundle's Helm chart, whose node agent Pod runs one micad per handler.
var chartDir = filepath.Join("..", "..", "..", "deploy", "helm", "mica")

// The files of the node agent's image that a handler's configuration is rendered over: the ones the
// mica-guest and mica-vmm-* packages install, which the image extracts (packaging/bundle/node.Dockerfile).
const (
	imageGuest  = "/usr/lib/mica/guest/guest.json"
	imageVMMDir = "/usr/lib/mica/vmm"
)

// object is the part of a rendered object the test reads.
type object struct {
	Kind     string                `yaml:"kind"`
	Metadata struct{ Name string } `yaml:"metadata"`
	Data     map[string]string     `yaml:"data"`
	Spec     struct {
		Template struct {
			Spec struct {
				InitContainers []container `yaml:"initContainers"`
				Containers     []container `yaml:"containers"`
			} `yaml:"spec"`
		} `yaml:"template"`
	} `yaml:"spec"`
}

type container struct {
	Name    string   `yaml:"name"`
	Command []string `yaml:"command"`
}

// renderNode renders the chart's node agent objects with the values files given.
func renderNode(t *testing.T, values ...string) map[string]object {
	t.Helper()
	args := []string{"template", "mica", chartDir, "--namespace", "mica-system", "--kube-version", "1.36.0", "--show-only", "templates/node.yaml"}
	for _, v := range values {
		args = append(args, "--values", v)
	}
	cmd := exec.Command("helm", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	require.NoError(t, err, "helm template: %s", stderr.String())
	objs := map[string]object{}
	dec := yaml.NewDecoder(bytes.NewReader(out))
	for {
		var o object
		err := dec.Decode(&o)
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		objs[o.Kind+"/"+o.Metadata.Name] = o
	}
	return objs
}

// flag is the value of --name=value in args, failing the test when it is absent.
func flag(t *testing.T, args []string, name string) string {
	t.Helper()
	for _, a := range args {
		if v, ok := strings.CutPrefix(a, "--"+name+"="); ok {
			return v
		}
	}
	require.Failf(t, "no flag", "--%s in %q", name, args)
	return ""
}

// Each handler's micad in the chart's node agent Pod starts from the configuration its init
// container renders: the chart's template for the handler, executed over the image's guest.json
// and vmm.json files as mica gen micad-config executes it, is one micad's own check takes, with
// the chart's default values and with those of our test cluster (garamsh/mica#1286).
func TestChart_EachHandlersRenderedConfigurationIsOneMicadStartsFrom(t *testing.T) {
	for _, values := range [][]string{nil, {filepath.Join(chartDir, "ci", "test-cluster-values.yaml")}} {
		objs := renderNode(t, values...)
		cm, ok := objs["ConfigMap/micad-config"]
		require.True(t, ok, "the chart renders the ConfigMap micad-config")
		pod := objs["DaemonSet/mica-node"].Spec.Template.Spec
		inits := map[string]container{}
		for _, c := range pod.InitContainers {
			inits[c.Name] = c
		}
		var handlers int
		for _, c := range pod.Containers {
			if c.Name == "mica-node" {
				continue
			}
			handlers++
			t.Run(strings.Join(append([]string{c.Name}, values...), " "), func(t *testing.T) {
				require.Len(t, c.Command, 3, "micad -config <file>")
				require.Equal(t, []string{"micad", "-config"}, c.Command[:2])

				gen, ok := inits[c.Name+"-config"]
				require.True(t, ok, "the init container %s-config renders the handler's configuration", c.Name)
				require.Equal(t, []string{"mica", "gen", "micad-config"}, gen.Command[:3])
				assert.Equal(t, imageGuest, flag(t, gen.Command, "guest"))
				assert.Equal(t, imageVMMDir, flag(t, gen.Command, "vmm-dir"))
				assert.Equal(t, c.Command[2], flag(t, gen.Command, "out"), "micad reads the file the init container writes")
				tmpl, ok := cm.Data[strings.TrimPrefix(flag(t, gen.Command, "template"), "/etc/mica/")]
				require.True(t, ok, "the template %s is a key of micad-config, mounted at /etc/mica", flag(t, gen.Command, "template"))

				out := renderPackageTemplate(t, tmpl)
				cfg, err := app.ParseConfig(out)
				require.NoError(t, err, string(out))
				vmm := cfg.Firecracker
				if cfg.Driver == app.DriverCloudHypervisor {
					vmm = cfg.CloudHypervisor
				}
				require.NotNil(t, vmm, "driver %s", cfg.Driver)
				assert.Equal(t, packageVMMs[cfg.Driver], vmm.BinarySHA256, "the VMM's digest is the image's vmm.json's")
				assert.Equal(t, "1111111111111111111111111111111111111111111111111111111111111111", vmm.Kernels["naru"].SHA256, "the kernel's digest is the image's guest.json's")
			})
		}
		require.Equal(t, 2, handlers, "one micad per handler")
	}
}

// The chart's VMM cgroups and VMM UIDs are each handler's own, so two micads on one node never
// share a VMM's cgroup or user.
func TestChart_HandlersShareNoVMMCgroupOrUIDs(t *testing.T) {
	cm := renderNode(t)["ConfigMap/micad-config"]
	light, computer := cm.Data["mica-light.json.tmpl"], cm.Data["mica-computer.json.tmpl"]
	require.NotEmpty(t, light)
	require.NotEmpty(t, computer)
	a, err := app.ParseConfig(renderPackageTemplate(t, light))
	require.NoError(t, err)
	b, err := app.ParseConfig(renderPackageTemplate(t, computer))
	require.NoError(t, err)

	assert.NotEqual(t, a.Supervision.VMMCgroup, b.Supervision.VMMCgroup)
	aFirst, aEnd := a.VMMUIDRange.First, a.VMMUIDRange.First+a.VMMUIDRange.Count
	bFirst, bEnd := b.VMMUIDRange.First, b.VMMUIDRange.First+b.VMMUIDRange.Count
	assert.True(t, aEnd <= bFirst || bEnd <= aFirst, "the VMM UID ranges [%d, %d) and [%d, %d) overlap", aFirst, aEnd, bFirst, bEnd)
}

// Each handler's VMs share memory with the node only where the operator says how much, in a
// directory of the handler's own: a micad refuses one another micad has marked.
func TestChart_EachHandlerSharesMemoryInItsOwnDirectory(t *testing.T) {
	values := filepath.Join(t.TempDir(), "values.yaml")
	require.NoError(t, os.WriteFile(values, []byte("node: {devices: {sharedMemoryBytes: 4294967296}}\n"), 0o600))
	shared := func(handler string, values ...string) *app.SharedMemoryConfig {
		cfg, err := app.ParseConfig(renderPackageTemplate(t, renderNode(t, values...)["ConfigMap/micad-config"].Data[handler+".json.tmpl"]))
		require.NoError(t, err)
		return cfg.SharedMemory
	}
	for _, handler := range []string{"mica-light", "mica-computer"} {
		assert.Nil(t, shared(handler), "%s shares no memory by default", handler)
		assert.Equal(t, &app.SharedMemoryConfig{Directory: "/run/mica-memory/" + handler, MaxBytes: 4 << 30}, shared(handler, values))
	}
}
