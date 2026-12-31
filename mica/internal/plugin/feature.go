// Package plugin builds a workspace plugin from a devcontainer Feature and publishes it (ADR 0122
// items 1 and 5, ADR 0152): the Feature and its dependsOn closure are installed in a builder
// Machine on the base image, the difference is split into the usr and etc EROFS layers, and the
// result is an OCI image layout that push copies to a registry and may sign.
package plugin

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	libplugin "github.com/garamsh/mica/lib/plugin"
)

// MediaTypeFeatureLayer is the layer of a Feature published as an OCI artifact, a tar of its
// directory.
const MediaTypeFeatureLayer = "application/vnd.devcontainers.layer.v1+tar"

// maxFeatureBytes bounds a Feature's files, read whole into memory.
const maxFeatureBytes = 64 << 20

// lifecycleCommands are the members of devcontainer-feature.json a plugin cannot carry: a layer
// runs nothing when it is turned on.
var lifecycleCommands = []string{"onCreateCommand", "updateContentCommand", "postCreateCommand", "postStartCommand", "postAttachCommand"}

// containerSettings are the members that change how the container runs, which a layer cannot do
// either.
var containerSettings = []string{"entrypoint", "mounts", "privileged", "capAdd", "securityOpt", "init"}

// Metadata is the part of devcontainer-feature.json the build reads; Raw is all of it.
type Metadata struct {
	ID            string                    `json:"id"`
	Version       string                    `json:"version"`
	Options       map[string]Option         `json:"options"`
	ContainerEnv  map[string]string         `json:"containerEnv"`
	DependsOn     map[string]map[string]any `json:"dependsOn"`
	InstallsAfter []string                  `json:"installsAfter"`
	// Customizations is what the specification leaves to each tool, under the tool's name.
	Customizations struct {
		Mica struct {
			Drivers json.RawMessage                    `json:"drivers"`
			Restart map[string]libplugin.RestartPolicy `json:"restart"`
			Engine  bool                               `json:"engine"`
		} `json:"mica"`
	} `json:"customizations"`
	Raw map[string]any `json:"-"`
}

// Option is one option of a Feature: a string or a boolean, with its default.
type Option struct {
	Type    string `json:"type"`
	Default any    `json:"default"`
}

// Feature is a Feature's files and metadata, with where it came from.
type Feature struct {
	Ref      string
	Digest   string
	Metadata Metadata
	// Files maps each slash-separated path below the Feature's directory to its content.
	Files map[string][]byte
}

// ParseMetadata reads devcontainer-feature.json and refuses what a plugin cannot carry, naming it.
func ParseMetadata(b []byte) (Metadata, error) {
	var m Metadata
	if err := json.Unmarshal(b, &m); err != nil {
		return Metadata{}, fmt.Errorf("devcontainer-feature.json: %w", err)
	}
	if err := json.Unmarshal(b, &m.Raw); err != nil {
		return Metadata{}, fmt.Errorf("devcontainer-feature.json: %w", err)
	}
	if m.ID == "" || m.Version == "" {
		return Metadata{}, errors.New("devcontainer-feature.json needs an id and a version")
	}
	var refused []string
	for _, k := range slices.Concat(containerSettings, lifecycleCommands) {
		if v, ok := m.Raw[k]; ok && v != nil && v != false {
			refused = append(refused, k)
		}
	}
	if len(refused) > 0 {
		return Metadata{}, fmt.Errorf("feature %s sets %s, which a plugin layer cannot carry: change the Feature, or keep that step outside the plugin", m.ID, strings.Join(refused, ", "))
	}
	return m, nil
}

// OptionValues is the value of every option of m, the given ones over the defaults; it refuses an
// option m does not declare.
func OptionValues(m Metadata, given map[string]string) (map[string]string, error) {
	out := map[string]string{}
	for id, o := range m.Options {
		switch d := o.Default.(type) {
		case nil:
		case string:
			out[id] = d
		case bool:
			out[id] = strconv.FormatBool(d)
		default:
			out[id] = fmt.Sprint(d)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(given)) {
		if _, ok := m.Options[id]; !ok {
			return nil, fmt.Errorf("feature %s has no option %q", m.ID, id)
		}
		out[id] = given[id]
	}
	return out, nil
}

var (
	nonWord      = regexp.MustCompile(`[^\w_]`)
	leadingDigit = regexp.MustCompile(`^[\d_]+`)
)

// OptionEnvName is the variable an option reaches install.sh as, by the devcontainer
// specification's rule.
func OptionEnvName(id string) string {
	return strings.ToUpper(leadingDigit.ReplaceAllString(nonWord.ReplaceAllString(id, "_"), "_"))
}

// shellQuote quotes v for a POSIX shell, expanding nothing.
func shellQuote(v string) string { return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'" }

// shellExpanding quotes v in double quotes, so a ${VAR} in it expands as containerEnv's values
// do, and nothing else is special.
func shellExpanding(v string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "`", "\\`")
	return `"` + r.Replace(v) + `"`
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// EnvFile is the devcontainer-features.env install.sh is run with: the containerEnv of the Features
// installed before, then the options.
func EnvFile(containerEnv []map[string]string, options map[string]string) ([]byte, error) {
	var b bytes.Buffer
	for _, env := range containerEnv {
		if err := writeExports(&b, env); err != nil {
			return nil, err
		}
	}
	for _, id := range slices.Sorted(maps.Keys(options)) {
		fmt.Fprintf(&b, "export %s=%s\n", OptionEnvName(id), shellQuote(options[id]))
	}
	return b.Bytes(), nil
}

// writeExports writes env as exports whose values expand as containerEnv's do.
func writeExports(b *bytes.Buffer, env map[string]string) error {
	for _, k := range slices.Sorted(maps.Keys(env)) {
		if !envName.MatchString(k) {
			return fmt.Errorf("containerEnv names %q, which is not a variable name", k)
		}
		fmt.Fprintf(b, "export %s=%s\n", k, shellExpanding(env[k]))
	}
	return nil
}

// ReadDir reads a Feature from a directory holding devcontainer-feature.json and install.sh.
func ReadDir(dir string) (Feature, error) {
	files := map[string][]byte{}
	var total int64
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s is not a regular file", p)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if total += int64(len(b)); total > maxFeatureBytes {
			return fmt.Errorf("%s holds more than %d bytes", dir, maxFeatureBytes)
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = b
		return nil
	})
	if err != nil {
		return Feature{}, err
	}
	return newFeature(dir, "", files)
}

// ReadTar reads a Feature from the tar of its directory, an OCI Feature's layer.
func ReadTar(ref, digest string, r io.Reader) (Feature, error) {
	files := map[string][]byte{}
	tr := tar.NewReader(io.LimitReader(r, maxFeatureBytes+1))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Feature{}, fmt.Errorf("%s: %w", ref, err)
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		name := path.Clean(strings.TrimPrefix(h.Name, "./"))
		if !relativeBelow(name) {
			return Feature{}, fmt.Errorf("%s: the layer names %q", ref, h.Name)
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			return Feature{}, fmt.Errorf("%s: %w", ref, err)
		}
		files[name] = b
	}
	return newFeature(ref, digest, files)
}

// relativeBelow reports whether name is a relative path that stays below its root.
func relativeBelow(name string) bool {
	return name != "." && !path.IsAbs(name) && name != ".." && !strings.HasPrefix(name, "../")
}

func newFeature(ref, digest string, files map[string][]byte) (Feature, error) {
	meta, ok := files["devcontainer-feature.json"]
	if !ok {
		return Feature{}, fmt.Errorf("%s holds no devcontainer-feature.json", ref)
	}
	if _, ok := files["install.sh"]; !ok {
		return Feature{}, fmt.Errorf("%s holds no install.sh", ref)
	}
	m, err := ParseMetadata(meta)
	if err != nil {
		return Feature{}, fmt.Errorf("%s: %w", ref, err)
	}
	return Feature{Ref: ref, Digest: digest, Metadata: m, Files: files}, nil
}

// Fetcher reads a Feature published under an OCI reference.
type Fetcher func(ctx context.Context, ref string) (Feature, error)

// Step is one Feature to install, with its options.
type Step struct {
	Feature Feature
	Options map[string]string
}

// unversioned is ref without its tag or digest, the form installsAfter names a Feature by.
func unversioned(ref string) string {
	if i := strings.Index(ref, "@"); i >= 0 {
		ref = ref[:i]
	}
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		ref = ref[:i]
	}
	return ref
}

// Resolve is the install order of root and its dependsOn closure, each dependency fetched: a
// Feature after every Feature it depends on and, among those installed, every one it installs
// after; ties go by reference, and root, which depends on all the others, is last.
func Resolve(ctx context.Context, root Feature, options map[string]string, fetch Fetcher) ([]Step, error) {
	rootOptions, err := OptionValues(root.Metadata, options)
	if err != nil {
		return nil, err
	}
	steps := map[string]Step{root.Ref: {Feature: root, Options: rootOptions}}
	queue := []Feature{root}
	for len(queue) > 0 {
		f := queue[0]
		queue = queue[1:]
		for _, ref := range slices.Sorted(maps.Keys(f.Metadata.DependsOn)) {
			given := map[string]string{}
			for k, v := range f.Metadata.DependsOn[ref] {
				given[k] = fmt.Sprint(v)
			}
			if prev, ok := steps[ref]; ok {
				if !maps.Equal(prev.Options, mergeOptions(prev, given)) {
					return nil, fmt.Errorf("%s is depended on with different options", ref)
				}
				continue
			}
			dep, err := fetch(ctx, ref)
			if err != nil {
				return nil, fmt.Errorf("dependsOn %s: %w", ref, err)
			}
			o, err := OptionValues(dep.Metadata, given)
			if err != nil {
				return nil, err
			}
			steps[ref] = Step{Feature: dep, Options: o}
			queue = append(queue, dep)
		}
	}
	return order(steps)
}

// mergeOptions is prev's options with given over them.
func mergeOptions(prev Step, given map[string]string) map[string]string {
	m := maps.Clone(prev.Options)
	maps.Copy(m, given)
	return m
}

// order sorts steps topologically.
func order(steps map[string]Step) ([]Step, error) {
	byName := map[string]string{}
	for ref := range steps {
		byName[unversioned(ref)] = ref
	}
	before := map[string][]string{}
	for ref, s := range steps {
		for dep := range s.Feature.Metadata.DependsOn {
			before[ref] = append(before[ref], dep)
		}
		for _, after := range s.Feature.Metadata.InstallsAfter {
			if other, ok := byName[unversioned(after)]; ok && other != ref {
				before[ref] = append(before[ref], other)
			}
		}
	}
	var out []Step
	done := map[string]bool{}
	for len(out) < len(steps) {
		progressed := false
		for _, ref := range slices.Sorted(maps.Keys(steps)) {
			if done[ref] {
				continue
			}
			ready := true
			for _, b := range before[ref] {
				ready = ready && done[b]
			}
			if ready {
				done[ref], progressed = true, true
				out = append(out, steps[ref])
				break
			}
		}
		if !progressed {
			return nil, errors.New("the Features' dependsOn and installsAfter form a cycle")
		}
	}
	return out, nil
}

// Record is a step as the config blob records it.
func (s Step) Record() libplugin.Feature {
	m := s.Feature.Metadata
	schema, _ := m.Raw["options"].(map[string]any)
	return libplugin.Feature{
		ID: m.ID, Version: m.Version, Ref: s.Feature.Ref, Digest: s.Feature.Digest,
		Options: s.Options, OptionSchema: schema, DependsOn: m.DependsOn, InstallsAfter: m.InstallsAfter,
	}
}
