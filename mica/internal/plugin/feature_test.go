package plugin_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/mvmctl/internal/plugin"
)

// nodeLike is devcontainer-feature.json shaped as the official node Feature's.
const nodeLike = `{
  "id": "node", "version": "1.6.3",
  "options": {"version": {"type": "string", "default": "lts"}, "installYarnUsingApt": {"type": "boolean", "default": true}},
  "containerEnv": {"NVM_DIR": "/usr/local/share/nvm", "PATH": "/usr/local/share/nvm/current/bin:${PATH}"},
  "installsAfter": ["ghcr.io/devcontainers/features/common-utils"]
}`

func feature(t *testing.T, ref, meta string) plugin.Feature {
	t.Helper()
	m, err := plugin.ParseMetadata([]byte(meta))
	require.NoError(t, err)
	return plugin.Feature{Ref: ref, Metadata: m, Files: map[string][]byte{"install.sh": []byte("#!/bin/sh\n")}}
}

func TestParseMetadata_RefusesWhatALayerCannotCarry(t *testing.T) {
	_, err := plugin.ParseMetadata([]byte(`{"id":"x","version":"1","entrypoint":"/start.sh","postStartCommand":"x","privileged":true}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "entrypoint, privileged, postStartCommand")
	_, err = plugin.ParseMetadata([]byte(`{"id":"x","version":"1","privileged":false,"init":false}`))
	require.NoError(t, err)
	_, err = plugin.ParseMetadata([]byte(`{"id":"x"}`))
	require.Error(t, err)
}

func TestOptionValues(t *testing.T) {
	f := feature(t, "./node", nodeLike)
	o, err := plugin.OptionValues(f.Metadata, map[string]string{"version": "22"})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"version": "22", "installYarnUsingApt": "true"}, o)
	_, err = plugin.OptionValues(f.Metadata, map[string]string{"nope": "1"})
	require.ErrorContains(t, err, `no option "nope"`)
}

func TestOptionEnvName(t *testing.T) {
	assert.Equal(t, "INSTALLYARNUSINGAPT", plugin.OptionEnvName("installYarnUsingApt"))
	assert.Equal(t, "NODE_GYP_DEPS", plugin.OptionEnvName("node-gyp.deps"))
	assert.Equal(t, "_PYTHON", plugin.OptionEnvName("3python"))
}

func TestEnvFile_QuotesOptionsAndExpandsContainerEnv(t *testing.T) {
	b, err := plugin.EnvFile([]map[string]string{{"PATH": "/opt/x/bin:${PATH}", "Q": `a"b`}}, map[string]string{"version": "it's $HOME"})
	require.NoError(t, err)
	assert.Equal(t, "export PATH=\"/opt/x/bin:${PATH}\"\nexport Q=\"a\\\"b\"\nexport VERSION='it'\\''s $HOME'\n", string(b))
	_, err = plugin.EnvFile([]map[string]string{{"A B": "x"}}, nil)
	require.Error(t, err)
}

func TestResolve_OrdersByDependsOnAndInstallsAfter(t *testing.T) {
	root := feature(t, "ghcr.io/devcontainers/features/node:1", `{"id":"node","version":"1.6.3",
	  "dependsOn":{"ghcr.io/x/b:1":{"flag":true}},"installsAfter":["ghcr.io/x/a"]}`)
	fetched := map[string]plugin.Feature{
		"ghcr.io/x/b:1": feature(t, "ghcr.io/x/b:1", `{"id":"b","version":"1.0.0","options":{"flag":{"type":"boolean","default":false}},
		  "dependsOn":{"ghcr.io/x/a:2":{}}}`),
		"ghcr.io/x/a:2": feature(t, "ghcr.io/x/a:2", `{"id":"a","version":"2.0.0","installsAfter":["ghcr.io/x/b"]}`),
	}
	fetch := func(_ context.Context, ref string) (plugin.Feature, error) {
		f, ok := fetched[ref]
		if !ok {
			return plugin.Feature{}, fmt.Errorf("no %s", ref)
		}
		return f, nil
	}
	_, err := plugin.Resolve(t.Context(), root, nil, fetch)
	require.ErrorContains(t, err, "cycle", "a installs after b, which depends on a")

	a := fetched["ghcr.io/x/a:2"]
	a.Metadata.InstallsAfter = nil
	fetched["ghcr.io/x/a:2"] = a
	steps, err := plugin.Resolve(t.Context(), root, nil, fetch)
	require.NoError(t, err)
	var ids []string
	for _, s := range steps {
		ids = append(ids, s.Feature.Metadata.ID)
	}
	assert.Equal(t, []string{"a", "b", "node"}, ids)
	assert.Equal(t, map[string]string{"flag": "true"}, steps[1].Options)
	assert.Equal(t, "ghcr.io/x/b:1", steps[1].Record().Ref)
}

func TestReadTar_RefusesAPathOutsideTheFeature(t *testing.T) {
	_, err := plugin.ReadTar("ref", "", tarOf(t, map[string]string{"../install.sh": "x", "devcontainer-feature.json": "{}"}))
	require.ErrorContains(t, err, "../install.sh")
	f, err := plugin.ReadTar("ref", "sha256:00", tarOf(t, map[string]string{"./install.sh": "x", "./devcontainer-feature.json": `{"id":"n","version":"1"}`}))
	require.NoError(t, err)
	assert.Equal(t, "n", f.Metadata.ID)
	assert.Contains(t, f.Files, "install.sh")
}
