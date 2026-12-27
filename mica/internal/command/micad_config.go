package command

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"text/template"

	"github.com/spf13/pflag"

	"github.com/garamsh/mica/lib/atomicfile"
)

// genMicadConfig renders micad's configuration on a packaged host (ADR 0080): the operator's template
// executed over the installed guest manifest. guest.json is the one place the mica-guest package names its kernel, initrds
// and their digests, and each mica-vmm-* package's vmm.json the one place it names its VMM binary and
// digest (ADR 0090), so an upgrade that changes them changes the configuration at the next start of
// micad.service and the operator's template never carries a digest to drift.
func genMicadConfig(fs *pflag.FlagSet) runner {
	var tmpl, guest, vmmDir, out string
	fs.StringVar(&tmpl, "template", "", "the operator's template of micad's configuration, a Go text/template whose json function writes a value as JSON")
	fs.StringVar(&guest, "guest", "", "the guest manifest the template is executed over (the mica-guest package installs /usr/lib/mica/guest/guest.json)")
	fs.StringVar(&vmmDir, "vmm-dir", "", "the directory of the installed VMMs, each a subdirectory holding vmm.json, which the template reads as .vmm.<subdirectory> (the mica-vmm-* packages install /usr/lib/mica/vmm/<name>/vmm.json); without it the template has no .vmm")
	fs.StringVar(&out, "out", "", "the configuration to write, 0600, replaced whole")
	return func(args []string, stdout, stderr io.Writer) error {
		if err := require(fs, "template", "guest", "out"); err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return errors.New("gen micad-config takes no argument")
		}
		content, err := os.ReadFile(tmpl)
		if err != nil {
			return err
		}
		data, err := templateData(guest, vmmDir)
		if err != nil {
			return fmt.Errorf("%s: read the guest manifest: %w", out, err)
		}
		b, err := render(out, string(content), data)
		if err != nil {
			return err
		}
		if !json.Valid(b) {
			return fmt.Errorf("%s rendered over %s is not JSON", tmpl, guest)
		}
		if vmmDir != "" {
			if b, err = addRestores(b, vmmDir, stderr); err != nil {
				return err
			}
		}
		if err := atomicfile.Write(out, b, 0o600); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(stdout, "wrote %s\n", out)
		return nil
	}
}

// render is content executed over data, a JSON object. The template's json function writes a value
// as JSON, so a kernel map or a digest lands in the file as the JSON it is and no quoting is the
// template's. A key the template names and data lacks is an error.
func render(path, content string, data []byte) ([]byte, error) {
	t, err := template.New(path).Option("missingkey=error").Funcs(template.FuncMap{
		"json": func(v any) (string, error) {
			b, err := json.Marshal(v)
			return string(b), err
		},
	}).Parse(content)
	if err != nil {
		return nil, fmt.Errorf("%s: content is not a template: %w", path, err)
	}
	var values map[string]any
	if err := json.Unmarshal(data, &values); err != nil {
		return nil, fmt.Errorf("%s: the guest manifest is not JSON: %w", path, err)
	}
	var b bytes.Buffer
	if err := t.Execute(&b, values); err != nil {
		return nil, fmt.Errorf("%s: render from the guest manifest: %w", path, err)
	}
	return b.Bytes(), nil
}

// addRestores gives each Driver section of the rendered configuration the
// restores of the package whose binary it names, unless it states its own. The
// template does not carry them, so one an operator kept through an upgrade
// still has the node restore the VMs saved before it (ADR 0234). A
// configuration that gains none is returned as rendered.
//
// A manifest names a version by its upstream tag, v1.2.3, and micad compares
// versions as the VMM reports them and a snapshot records them, 1.2.3.
//
// A section that names another binary than the package of its name, which has
// versions to restore, gets none, and notices says so.
func addRestores(config []byte, vmmDir string, notices io.Writer) ([]byte, error) {
	vmms, err := readVMMs(vmmDir)
	if err != nil {
		return nil, err
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(config, &doc); err != nil {
		return nil, fmt.Errorf("the rendered configuration is not a JSON object: %w", err)
	}
	added := false
	for _, key := range []string{"firecracker", "cloud_hypervisor"} {
		var section map[string]any
		if raw, ok := doc[key]; !ok {
			continue
		} else if err := json.Unmarshal(raw, &section); err != nil {
			return nil, fmt.Errorf("%s of the rendered configuration is not a JSON object: %w", key, err)
		}
		if _, stated := section["restores"]; stated {
			continue
		}
		if m := vmms[key]; len(m.Restores) > 0 && m.Path != section["binary"] {
			_, _ = fmt.Fprintf(notices, "%s names the binary %v and not the package's %s, so it restores none of the earlier versions the package carries\n", key, section["binary"], m.Path)
		}
		for _, m := range vmms {
			if m.Path != section["binary"] || len(m.Restores) == 0 {
				continue
			}
			restores := make([]map[string]string, 0, len(m.Restores))
			for _, r := range m.Restores {
				restores = append(restores, map[string]string{"version": strings.TrimPrefix(r.Version, "v"), "binary": r.Path, "binary_sha256": r.SHA256})
			}
			section["restores"] = restores
			raw, err := json.Marshal(section)
			if err != nil {
				return nil, err
			}
			doc[key], added = raw, true
		}
	}
	if !added {
		return config, nil
	}
	return json.MarshalIndent(doc, "", "  ")
}

// sha256RE is a SHA-256 digest as a vmm.json writes it.
var sha256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// templateData is what the template is executed over, as JSON: the guest manifest at guest and,
// when vmmDir is given, the key vmm with the VMMs installed there.
func templateData(guest, vmmDir string) ([]byte, error) {
	raw, err := os.ReadFile(guest)
	if err != nil || vmmDir == "" {
		return raw, err
	}
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Errorf("%s is not a JSON object: %w", guest, err)
	}
	if _, ok := data["vmm"]; ok {
		return nil, fmt.Errorf("%s has the key vmm, which --vmm-dir gives", guest)
	}
	vmms, err := readVMMs(vmmDir)
	if err != nil {
		return nil, err
	}
	data["vmm"] = vmms
	return json.Marshal(data)
}

// vmmManifest is the vmm.json a mica-vmm-* package installs: the upstream version it carries and
// the binary's path and SHA-256 (ADR 0090).
type vmmManifest struct {
	Version string `json:"version"`
	Path    string `json:"path"`
	SHA256  string `json:"sha256"`
	// Restores are the VMMs of earlier versions the package carries beside
	// this one, to restore the VMs they saved (ADR 0234).
	Restores []vmmBinary `json:"restores,omitempty"`
}

// vmmBinary is one of a manifest's Restores.
type vmmBinary struct {
	Version string `json:"version"`
	Path    string `json:"path"`
	SHA256  string `json:"sha256"`
}

// check refuses a binary without a version, an absolute and clean path or a
// digest. path names the manifest.
func (b vmmBinary) check(path string) error {
	switch {
	case b.Version == "":
		return fmt.Errorf("%s names no version", path)
	case !filepath.IsAbs(b.Path) || filepath.Clean(b.Path) != b.Path:
		return fmt.Errorf("%s: the path %q is not absolute and clean", path, b.Path)
	case !sha256RE.MatchString(b.SHA256):
		return fmt.Errorf("%s: the digest %q is not 64 lowercase hex digits", path, b.SHA256)
	}
	return nil
}

// readVMMs reads dir/<name>/vmm.json for each subdirectory of dir, by name. A dir that does not exist
// is a host with no VMM package installed, and gives none; a subdirectory without a vmm.json, or
// one whose vmm.json is not a manifest, is an error that names it.
func readVMMs(dir string) (map[string]vmmManifest, error) {
	vmms := map[string]vmmManifest{}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return vmms, nil
	}
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		path := filepath.Join(dir, e.Name(), "vmm.json")
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		var m vmmManifest
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&m); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		for _, b := range append([]vmmBinary{{m.Version, m.Path, m.SHA256}}, m.Restores...) {
			if err := b.check(path); err != nil {
				return nil, err
			}
		}
		vmms[e.Name()] = m
	}
	return vmms, nil
}
