package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	libplugin "github.com/garamsh/mica/lib/plugin"
)

// Options are what a build is asked for beyond its Feature.
type Options struct {
	// Bases are the base images, each repository@sha256:<digest>; one plugin is built on each.
	Bases []string
	// Layout is the OCI image layout directory the plugins are added to.
	Layout string
	// Mkfs is the mkfs.erofs program.
	Mkfs     string
	Services []string
	// Listens are the addresses the services listen on, as the config blob's.
	Listens  []string
	Requires libplugin.Requirements
}

// Build installs steps, whose last is the plugin's Feature, on each base and adds a plugin of each
// to the layout, returning their manifests.
func Build(ctx context.Context, b Builder, steps []Step, o Options) ([]ocispec.Descriptor, error) {
	root := steps[len(steps)-1]
	drivers, err := Drivers(root.Feature.Metadata, o.Services)
	if err != nil {
		return nil, err
	}
	restart, err := Restart(root.Feature.Metadata, o.Services)
	if err != nil {
		return nil, err
	}
	var records []libplugin.Feature
	engine := false
	for _, s := range steps {
		records = append(records, s.Record())
		engine = engine || s.Feature.Metadata.Customizations.Mica.Engine
	}
	env := MergeEnv(steps)
	var out []ocispec.Descriptor
	for _, image := range o.Bases {
		tmp, err := os.MkdirTemp("", "mica-plugin-")
		if err != nil {
			return out, err
		}
		desc, err := buildOn(ctx, b, steps, o, image, tmp, env, records, root, drivers, restart, engine)
		_ = os.RemoveAll(tmp)
		if err != nil {
			return out, fmt.Errorf("%s: %w", image, err)
		}
		out = append(out, desc)
	}
	return out, nil
}

func buildOn(ctx context.Context, b Builder, steps []Step, o Options, image, tmp string, env map[string]string,
	records []libplugin.Feature, root Step, drivers json.RawMessage, restart map[string]libplugin.RestartPolicy, engine bool) (ocispec.Descriptor, error) {
	built, err := b.Run(ctx, image, steps, filepath.Join(tmp, "layer.tar"))
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	in, err := os.Open(filepath.Join(tmp, "layer.tar"))
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	defer func() { _ = in.Close() }()
	usr, err := os.Create(filepath.Join(tmp, "usr.tar"))
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	defer func() { _ = usr.Close() }()
	etc, err := os.Create(filepath.Join(tmp, "etc.tar"))
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	defer func() { _ = etc.Close() }()
	profile := "mica-plugin-" + root.Feature.Metadata.ID + ".sh"
	etcHolds, err := Split(in, built.Diff.Kept, env, profile, usr, etc)
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	layers := []Layer{{MediaType: libplugin.MediaTypeUsrLayer, Path: filepath.Join(tmp, "usr.erofs")}}
	if err := Mkfs(ctx, o.Mkfs, usr.Name(), layers[0].Path); err != nil {
		return ocispec.Descriptor{}, err
	}
	if etcHolds {
		l := Layer{MediaType: libplugin.MediaTypeEtcLayer, Path: filepath.Join(tmp, "etc.erofs")}
		if err := Mkfs(ctx, o.Mkfs, etc.Name(), l.Path); err != nil {
			return ocispec.Descriptor{}, err
		}
		layers = append(layers, l)
	}
	cfg := libplugin.Config{
		Name: root.Feature.Metadata.ID, Version: root.Feature.Metadata.Version, Base: built.Base,
		Env: env, Drivers: drivers, Services: o.Services, Restart: restart, Listens: o.Listens, Engine: engine, Requires: o.Requires, Feature: root.Record(), Installed: records,
	}
	return AddToLayout(ctx, o.Layout, cfg, layers)
}
