package tests_test

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// chartDir is the install bundle's Helm chart (#1112).
var chartDir = filepath.Join("..", "..", "deploy", "helm", "mica")

// TestChart_CRDsAreCopiesOfLibWorkspaceapi holds the chart's copies of MICA's CRDs and of the
// ModelProvider reader ClusterRole to lib/workspaceapi's, which a chart cannot read outside itself.
func TestChart_CRDsAreCopiesOfLibWorkspaceapi(t *testing.T) {
	lib := filepath.Join("..", "..", "lib", "workspaceapi")
	pairs := map[string]string{filepath.Join(chartDir, "files", "modelproviders-reader.yaml"): filepath.Join(lib, "modelproviders-reader.yaml")}
	crds, err := filepath.Glob(filepath.Join(lib, "*.yaml"))
	require.NoError(t, err)
	for _, src := range crds {
		b, err := os.ReadFile(src)
		require.NoError(t, err)
		var obj struct{ Kind string }
		require.NoError(t, yaml.Unmarshal(b, &obj), src)
		if obj.Kind == "CustomResourceDefinition" {
			pairs[filepath.Join(chartDir, "files", "crds", filepath.Base(src))] = src
		}
	}
	copies, err := filepath.Glob(filepath.Join(chartDir, "files", "crds", "*.yaml"))
	require.NoError(t, err)
	require.Len(t, copies, len(pairs)-1, "the chart holds a copy of each CRD of lib/workspaceapi and no other")
	for dst, src := range pairs {
		assertSameFile(t, src, dst)
	}
}

// TestChart_AgentSandboxIsTheModulesChartUnchanged holds the vendored agent-sandbox chart to the
// one in the agent-sandbox module controller/go.mod pins.
func TestChart_AgentSandboxIsTheModulesChartUnchanged(t *testing.T) {
	module := agentSandboxModule(t)
	src := filepath.Join(module, "helm")
	dst := filepath.Join(chartDir, "charts", "agent-sandbox")
	seen := map[string]bool{}
	require.NoError(t, filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(src, path)
		require.NoError(t, err)
		seen[rel] = true
		assertSameFile(t, path, filepath.Join(dst, rel))
		return nil
	}))
	assertSameFile(t, filepath.Join(module, "LICENSE"), filepath.Join(dst, "LICENSE"))
	seen["LICENSE"] = true
	require.NoError(t, filepath.WalkDir(dst, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dst, path)
		require.NoError(t, err)
		assert.True(t, seen[rel], "%s is in the vendored chart but not in the module's", rel)
		return nil
	}))
	values := readYAML(t, filepath.Join(chartDir, "values.yaml"))
	version := regexp.MustCompile(`@(v[^/]+)$`).FindStringSubmatch(module)
	require.NotNil(t, version, "the module directory %s names its version", module)
	assert.Equal(t, version[1], values["agent-sandbox"].(map[string]any)["image"].(map[string]any)["tag"], "the controller image is the pinned module's release")
}

// TestChart_GatewayIsThePinnedSluiceRelease holds the gateway image's default tag to the sluice
// release MICA pins (ADR 0151), which host/go.mod names, with the image's digest after it.
func TestChart_GatewayIsThePinnedSluiceRelease(t *testing.T) {
	gomod, err := os.ReadFile(filepath.Join("..", "..", "host", "go.mod"))
	require.NoError(t, err)
	m := regexp.MustCompile(`(?m)^\s*github\.com/garamsh/sluice/egressapi (\S+)`).FindSubmatch(gomod)
	require.NotNil(t, m, "host/go.mod requires sluice's egressapi")
	values := readYAML(t, filepath.Join(chartDir, "values.yaml"))
	tag, ok := values["gateway"].(map[string]any)["image"].(map[string]any)["tag"].(string)
	require.True(t, ok, "gateway.image.tag is a string")
	version, digest, _ := strings.Cut(tag, "@")
	assert.Equal(t, string(m[1]), version)
	assert.Regexp(t, `^sha256:[0-9a-f]{64}$`, digest)
}

// agentSandboxModule is the directory of the agent-sandbox module this module requires.
func agentSandboxModule(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "sigs.k8s.io/agent-sandbox").Output()
	require.NoError(t, err, "find the agent-sandbox module")
	return strings.TrimSpace(string(out))
}

func assertSameFile(t *testing.T, src, dst string) {
	t.Helper()
	want, err := os.ReadFile(src)
	require.NoError(t, err)
	got, err := os.ReadFile(dst)
	if !assert.NoError(t, err, "the chart's copy of %s", src) {
		return
	}
	assert.Equal(t, string(want), string(got), "%s is not a copy of %s; copy it again", dst, src)
}

func readYAML(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, yaml.Unmarshal(b, &out), path)
	return out
}
