package plugin_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	libplugin "github.com/garamsh/mica/lib/plugin"
	"github.com/garamsh/mica/mica/internal/plugin"
)

// machines is a builder VM whose Feature writes the one file layer holds, usr/bin/x.
type machines struct {
	layer   []byte
	created int
}

func (m *machines) Create(context.Context, string, plugin.Spec) error { m.created++; return nil }

func (m *machines) Delete(context.Context, string) error { return nil }

func (m *machines) WriteFile(context.Context, string, string, []byte) error { return nil }

func (m *machines) Exec(_ context.Context, _ string, argv []string, _ time.Duration) (plugin.ExecResult, error) {
	script := argv[2]
	switch {
	case strings.Contains(script, "/etc/os-release"):
		return plugin.ExecResult{Stdout: []byte("debian\n12\nx86_64\n")}, nil
	case strings.Contains(script, "sha256sum"):
		return plugin.ExecResult{Stdout: fmt.Appendf(nil, "%x  layer.tar\n", sha256.Sum256(m.layer))}, nil
	}
	return plugin.ExecResult{}, nil
}

func (m *machines) ReadFile(_ context.Context, _, guestPath string, w io.Writer) error {
	entry := func(kind, path string) string {
		return strings.Join([]string{kind, "755", "0", "0", "1", "1", path, ""}, "\x00") + "\x00"
	}
	content := []byte(entry("d", "/") + entry("d", "/usr") + entry("d", "/usr/bin"))
	switch filepath.Base(guestPath) {
	case "after":
		content = append(content, entry("f", "/usr/bin/x")...)
	case "layer.tar":
		content = m.layer
	}
	_, err := w.Write(content)
	return err
}

func TestBuild_WritesTheRestartPoliciesToTheConfigAndRefusesAnUnknownService(t *testing.T) {
	layer, err := io.ReadAll(tarOf(t, map[string]string{"usr/": "", "usr/bin/": "", "usr/bin/x": "x"}))
	require.NoError(t, err)
	dir := t.TempDir()
	mkfs := filepath.Join(dir, "mkfs")
	require.NoError(t, os.WriteFile(mkfs, []byte("#!/bin/sh\nfor output; do :; done\ncat > \"$output\"\n"), 0o700)) //nolint:gosec // a program has to be executable
	build := func(api *machines, layout, restart string) ([]ocispec.Descriptor, error) {
		m, err := plugin.ParseMetadata([]byte(`{"id": "screen", "version": "1", "customizations": {"mica": {"restart": ` + restart + `}}}`))
		require.NoError(t, err)
		return plugin.Build(t.Context(), plugin.Builder{API: api}, []plugin.Step{{Feature: plugin.Feature{Metadata: m, Files: map[string][]byte{"install.sh": nil}}}},
			plugin.Options{Bases: []string{"r/base@sha256:" + strings.Repeat("0", 64)}, Layout: layout, Mkfs: mkfs, Services: []string{"/usr/bin/x :1"}})
	}

	layout := filepath.Join(dir, "layout")
	built, err := build(&machines{layer: layer}, layout, `{"x": "always"}`)
	require.NoError(t, err)
	require.Len(t, built, 1)
	blob := func(d ocispec.Descriptor, into any) {
		raw, err := os.ReadFile(filepath.Join(layout, "blobs", "sha256", d.Digest.Encoded()))
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(raw, into))
	}
	var manifest ocispec.Manifest
	blob(built[0], &manifest)
	var config libplugin.Config
	blob(manifest.Config, &config)
	assert.Equal(t, map[string]libplugin.RestartPolicy{"x": libplugin.RestartAlways}, config.Restart)

	refused := &machines{layer: layer}
	_, err = build(refused, filepath.Join(dir, "refused"), `{"y": "always"}`)
	require.ErrorContains(t, err, `the service "y", which no --service`)
	assert.Zero(t, refused.created, "a builder VM was created for a build that is refused")
}
