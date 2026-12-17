// Package check reads the packages packaging/build.sh wrote for a release, a .deb, an .rpm and an
// Arch package of each (ADR 0080, ADR 0086), and fails unless each installs what those ADRs say it
// does: its files with their modes, owned by root, and in an Arch package the .deb's contents; its
// dependencies on the release's other packages, at the release's version, and on sluice, at the
// version of the sluice release mvmd pins (ADR 0151); the .rpm's and the Arch
// package's licence, which ADR 0085 names; maintainer scripts that parse, are the same in every
// format, with an Arch package's post-upgrade script its post-install script, and, for a package
// with a unit, restart that unit on an upgrade, for mvmd apply its sysctl.d file (ADR 0087), and
// for a VMM package restart mvmd.service on an upgrade and stop nothing on a removal (ADR 0090);
// units that systemd-analyze verify accepts; sysusers.d files that systemd-sysusers accepts and
// that give each system user with a fixed ID the one lib/wire names, which the post-install script
// requires; a guest.json that names each guest file of mvm-guest by its SHA-256; and a vmm.json in
// each VMM package that names its binary by its path and SHA-256, the upstream licence of each VMM
// package and its licence notices; and, in mvmd-node, a containerd drop-in and a k3s template that
// add each runtime handler of mvmd's RuntimeClasses with the package's shim and that handler's
// configuration.
package check

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/garamsh/mvmd/lib/wire"
	"github.com/garamsh/mvmd/tooling/packages/internal/pkgfile"
)

// spec is what one package installs.
type spec struct {
	name string
	// files is each regular file by its path, with its mode.
	files map[string]fs.FileMode
	// release names the packages of the same release it depends on, at that exact version, and
	// other the distribution's, by name alone.
	release, other []string
	// sluice is true for a package that depends on the sluice package at the version of the
	// sluice release mvmd pins (ADR 0151).
	sluice bool
	// units are the units its scripts restart on an upgrade and stop on a removal.
	units []string
	// restarts are other packages' units its scripts restart on an upgrade and leave on a removal:
	// a VMM package's, whose upgrade changes the digest mvmd's configuration names (ADR 0090).
	restarts []string
	// scripts is false for a package that runs none.
	scripts bool
	// ids are the system users, by name, whose user and group must have the ID lib/wire names.
	ids map[string]uint32
	// sysctl is the sysctl.d file, by name, its post-install script applies (ADR 0087).
	sysctl string
	// license is the .rpm's License tag and the Arch package's licence when it is not proprietary,
	// the licence of this repository's own code (ADR 0085).
	license string
}

const (
	exe      fs.FileMode = 0o755
	data     fs.FileMode = 0o644
	unit                 = "/usr/lib/systemd/system/"
	sysusers             = "/usr/lib/sysusers.d/"
	sysctld              = "/usr/lib/sysctl.d/"
	// proprietary is the SPDX licence of this repository's own code (ADR 0085).
	proprietary = "LicenseRef-Proprietary"
	// vmmDir holds each VMM package's binary and vmm.json, under the key of mvmd's configuration
	// that names the binary (ADR 0090).
	vmmDir = "/usr/lib/mvmd/vmm/"
	// guestLicences is the licences of the kernel and of the mkfs.erofs the converter initrd carries (ADRs 0093 and 0096).
	guestLicences = "GPL-2.0-only AND GPL-2.0-or-later AND MIT AND BSD-2-Clause AND Unlicense AND Zlib"
	// upstreamVMM is the licence of both VMMs as their upstream releases state it (ADR 0090).
	upstreamVMM = "Apache-2.0 AND BSD-3-Clause"
	// The shim, its handlers' configurations, the containerd drop-in and the k3s template
	// mvmd-node installs (ADR 0120 item 4).
	shimBinary       = "/usr/bin/containerd-shim-mvmd-v2"
	nodeShare        = "/usr/share/mvmd-node/"
	containerdDropIn = "/etc/containerd/conf.d/20-mvmd.toml"
	k3sTemplate      = nodeShare + "k3s/config-v3.toml.tmpl"
)

// runtimeHandlers are the containerd runtime handlers of mvmd's RuntimeClasses.
var runtimeHandlers = []string{"mvmd-light", "mvmd-computer"}

// specs is every package of a release.
var specs = []spec{
	{name: "mvmctl", scripts: true, files: map[string]fs.FileMode{
		"/usr/bin/mvmctl": exe, unit + "mvm-host-check.service": data, unit + "mvm.slice": data}},
	{name: "mvm-guest", license: guestLicences + " AND " + proprietary, files: map[string]fs.FileMode{
		"/usr/lib/mvmd/guest/kernels/naru/vmlinux": data, "/usr/lib/mvmd/guest/kernels/naru/config": data,
		"/usr/lib/mvmd/guest/guest-initrd.cpio": data, "/usr/lib/mvmd/guest/converter-initrd.cpio": data,
		"/usr/lib/mvmd/guest/guest.json": data, "/usr/share/doc/mvm-guest/SOURCES": data}},
	{name: "mvmd", scripts: true, release: []string{"mvmctl", "mvm-guest", "mvm-vmm-firecracker"}, other: []string{"e2fsprogs"},
		units: []string{"mvmd.service"}, sysctl: "60-mvmd.conf", files: map[string]fs.FileMode{
			"/usr/bin/mvmd": exe, "/usr/libexec/mvmd/mvmd-supervisor": exe, unit + "mvmd.service": data,
			unit + "var-lib-mvmd-images.mount": data, sysctld + "60-mvmd.conf": data,
			"/usr/share/mvmd/mvmd.json.tmpl": data}},
	{name: "mvm-hostd", scripts: true, release: []string{"mvmctl", "mvmd"}, sluice: true, other: []string{"nftables"}, units: []string{"mvm-hostd.service"},
		files: map[string]fs.FileMode{"/usr/bin/mvm-hostd": exe, unit + "mvm-hostd.service": data, unit + "sluice.service.d/mvmd.conf": data}},
	{name: "mvm-signer", scripts: true, release: []string{"mvmctl"}, units: []string{"mvm-signer.service"},
		files: map[string]fs.FileMode{"/usr/bin/mvm-signer": exe, unit + "mvm-signer.service": data,
			sysusers + "mvm-signer.conf": data}},
	{name: "mvm-orchd", scripts: true, release: []string{"mvmctl"}, units: []string{"mvm-orchd.service"},
		files: map[string]fs.FileMode{"/usr/bin/mvm-orchd": exe, unit + "mvm-orchd.service": data,
			sysusers + "mvm-orchd.conf": data}},
	{name: "mvm-proxy", scripts: true, release: []string{"mvmctl"}, units: []string{"mvm-proxy.service"},
		ids: map[string]uint32{"mvm-proxy": wire.ProxyUID}, files: map[string]fs.FileMode{"/usr/bin/mvm-proxy": exe,
			unit + "mvm-proxy.service": data, sysusers + "mvm-proxy.conf": data}},
	{name: "mvm-vmm-firecracker", scripts: true, license: upstreamVMM, restarts: []string{"mvmd.service"},
		files: map[string]fs.FileMode{vmmDir + "firecracker/firecracker": exe, vmmDir + "firecracker/vmm.json": data,
			"/usr/share/doc/mvm-vmm-firecracker/LICENSE": data, "/usr/share/doc/mvm-vmm-firecracker/NOTICE": data,
			"/usr/share/doc/mvm-vmm-firecracker/THIRD-PARTY": data}},
	{name: "mvm-vmm-cloud-hypervisor", scripts: true, license: upstreamVMM, release: []string{"mvmd"},
		restarts: []string{"mvmd.service"}, files: map[string]fs.FileMode{
			vmmDir + "cloud_hypervisor/cloud-hypervisor": exe, vmmDir + "cloud_hypervisor/vmm.json": data,
			"/usr/share/doc/mvm-vmm-cloud-hypervisor/Apache-2.0.txt":   data,
			"/usr/share/doc/mvm-vmm-cloud-hypervisor/BSD-3-Clause.txt": data}},
	{name: "mvmd-node", files: map[string]fs.FileMode{
		shimBinary: exe, nodeShare + "shim/mvmd-light.json": data, nodeShare + "shim/mvmd-computer.json": data,
		containerdDropIn: data, k3sTemplate: data}},
}

// Versions returns the versions the three formats give a release's tag, as packaging/build.sh
// names them: in a .deb and an .rpm a pre-release's "-" is "~", and the rpm's release is 1; in an
// Arch package the "-" is dropped and the release is 1 (ADR 0086).
func Versions(tag string) (deb, rpm, arch string) {
	plain := strings.TrimPrefix(tag, "v")
	deb = strings.Replace(plain, "-", "~", 1)
	return deb, deb + "-1", strings.Replace(plain, "-", "", 1) + "-1"
}

// The file names packaging/build.sh gives a package's .deb, .rpm and Arch package.
func debFile(name, version string) string  { return name + "_" + version + "_amd64.deb" }
func rpmFile(name, version string) string  { return name + "-" + version + ".x86_64.rpm" }
func archFile(name, version string) string { return name + "-" + version + "-x86_64" + pkgfile.ArchExt }

// Dir checks the packages of the release tag in dir, which must hold those and nothing else, and
// returns one line for each package it checked. sluiceTag is the tag of the sluice release mvmd
// pins, which a package that depends on sluice names exactly.
func Dir(dir, tag, sluiceTag string) ([]string, error) {
	debV, rpmV, archV := Versions(tag)
	sDebV, sRPMV, sArchV := Versions(sluiceTag)
	want := map[string]bool{}
	for _, s := range specs {
		want[debFile(s.name, debV)] = true
		want[rpmFile(s.name, rpmV)] = true
		want[archFile(s.name, archV)] = true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var errs []error
	for _, e := range entries {
		if !want[e.Name()] {
			errs = append(errs, fmt.Errorf("%s is not a package of %s", e.Name(), tag))
		}
		delete(want, e.Name())
	}
	for _, missing := range slices.Sorted(maps.Keys(want)) {
		errs = append(errs, fmt.Errorf("%s is missing", missing))
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}

	root, err := os.MkdirTemp("", "mvm-packages-root-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(root)
	// The units the packages' units name, such as multi-user.target, which systemd-analyze verify
	// loads from the root it is given; a package's own file is written over them.
	if err := os.MkdirAll(filepath.Join(root, unit), 0o755); err != nil {
		return nil, err
	}
	if out, err := exec.Command("cp", "-a", hostUnits+"/.", filepath.Join(root, unit)).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("copy %s: %v: %s", hostUnits, err, out)
	}
	var lines, units, dropIns []string
	for _, s := range specs {
		for path := range s.files {
			// A drop-in, under a unit's .d directory, is no unit of its own: systemd-analyze verify
			// reads it with the unit it is for.
			after, ok := strings.CutPrefix(path, unit)
			if d, _, isDropIn := strings.Cut(after, ".d/"); ok && isDropIn {
				dropIns = append(dropIns, d)
			} else if ok {
				units = append(units, after)
			}
		}
		deb, err := pkgfile.Read(filepath.Join(dir, debFile(s.name, debV)))
		if err != nil {
			return nil, err
		}
		rpm, err := pkgfile.Read(filepath.Join(dir, rpmFile(s.name, rpmV)))
		if err != nil {
			return nil, err
		}
		arch, err := pkgfile.Read(filepath.Join(dir, archFile(s.name, archV)))
		if err != nil {
			return nil, err
		}
		errs = append(errs, s.check(deb, debV, func(n string) string { return n + " (= " + debV + ")" }, "sluice (= "+sDebV+")")...)
		errs = append(errs, s.check(rpm, rpmV, func(n string) string { return n + " = " + rpmV }, "sluice = "+sRPMV)...)
		errs = append(errs, s.check(arch, archV, func(n string) string { return n + "=" + archV }, "sluice="+sArchV)...)
		errs = append(errs, s.checkIDs(deb)...)
		want := cmp.Or(s.license, proprietary)
		if rpm.License != want {
			errs = append(errs, fmt.Errorf("%s %s: the .rpm's licence is %q, not %q", s.name, rpmV, rpm.License, want))
		}
		if arch.License != want {
			errs = append(errs, fmt.Errorf("%s %s: the Arch package's licence is %q, not %q", s.name, archV, arch.License, want))
		}
		if !maps.Equal(deb.Scripts, rpm.Scripts) {
			errs = append(errs, fmt.Errorf("%s: the .deb's and the .rpm's scripts differ", s.name))
		}
		errs = append(errs, s.checkArch(deb, arch)...)
		if err := extract(deb, root); err != nil {
			return nil, err
		}
		lines = append(lines, fmt.Sprintf("%s %s: %d file(s), %d script(s), %d unit(s) restarted on an upgrade, in the .deb, the .rpm and the Arch package",
			s.name, debV, len(deb.Files), len(deb.Scripts), len(s.units)+len(s.restarts)))
	}
	// A drop-in for a unit another release installs, sluice.service, is read with a stand-in of that
	// unit, so systemd-analyze verify reads the drop-in too.
	for _, d := range dropIns {
		p := filepath.Join(root, unit, d)
		if _, err := os.Stat(p); err == nil || slices.Contains(units, d) {
			continue
		}
		if err := os.WriteFile(p, []byte(standInUnit), 0o644); err != nil {
			return nil, err
		}
		units = append(units, d)
	}
	errs = append(errs, verifyRoot(root, units)...)
	return lines, errors.Join(errs...)
}

// check compares one package file with s. sluice is its format's dependency on the pinned sluice.
func (s spec) check(p pkgfile.Package, version string, exact func(string) string, sluice string) []error {
	var errs []error
	bad := func(format string, a ...any) {
		errs = append(errs, fmt.Errorf("%s %s: %s", s.name, version, fmt.Sprintf(format, a...)))
	}
	if p.Name != s.name || p.Version != version {
		bad("the file names %s %s", p.Name, p.Version)
	}
	for path, mode := range s.files {
		f, ok := p.Files[path]
		switch {
		case !ok:
			bad("%s is missing", path)
		case f.Mode.Perm() != mode:
			bad("%s has mode %v, not %v", path, f.Mode.Perm(), mode)
		case f.Owner != "root" || f.Group != "root":
			bad("%s is owned by %s:%s, not root:root", path, f.Owner, f.Group)
		}
	}
	for path := range p.Files {
		if _, ok := s.files[path]; !ok {
			bad("installs %s, which it should not", path)
		}
	}
	var depends []string
	for _, n := range s.release {
		depends = append(depends, exact(n))
	}
	if s.sluice {
		depends = append(depends, sluice)
	}
	depends = append(depends, s.other...)
	if !slices.Equal(p.Depends, depends) {
		bad("depends on %q, not %q", p.Depends, depends)
	}
	if !s.scripts {
		if len(p.Scripts) > 0 {
			bad("runs scripts, and should run none")
		}
		return errs
	}
	for _, name := range []string{pkgfile.PostInstall, pkgfile.PreRemove, pkgfile.PostRemove} {
		script, ok := p.Scripts[name]
		if !ok {
			bad("has no %s script", name)
			continue
		}
		if out, err := shellCheck(script); err != nil {
			bad("%s does not parse: %v: %s", name, err, out)
		}
	}
	units := "units='" + strings.Join(s.units, " ") + "'\n"
	if !strings.Contains(p.Scripts[pkgfile.PostInstall], units) || !strings.Contains(p.Scripts[pkgfile.PreRemove], units) {
		bad("the scripts do not name the units %q", s.units)
	}
	if !strings.Contains(p.Scripts[pkgfile.PostInstall], "restarts='"+strings.Join(s.restarts, " ")+"'\n") {
		bad("the post-install script does not restart the other units %q", s.restarts)
	}
	var ids []string
	for _, name := range slices.Sorted(maps.Keys(s.ids)) {
		ids = append(ids, fmt.Sprintf("%s:%d", name, s.ids[name]))
	}
	if !strings.Contains(p.Scripts[pkgfile.PostInstall], "fixed_ids='"+strings.Join(ids, " ")+"'\n") {
		bad("the post-install script does not require the IDs %q", ids)
	}
	if !strings.Contains(p.Scripts[pkgfile.PostInstall], "sysctl='"+s.sysctl+"'\n") {
		bad("the post-install script does not apply the sysctl.d file %q", s.sysctl)
	}
	return errs
}

// checkArch fails unless the Arch package arch installs the .deb deb's contents and runs the .deb's
// scripts, with its post-upgrade script, which pacman runs in place of the post-install script on
// an upgrade, the .deb's post-install script (ADR 0086).
func (s spec) checkArch(deb, arch pkgfile.Package) []error {
	var errs []error
	for _, path := range slices.Sorted(maps.Keys(deb.Files)) {
		if a, ok := arch.Files[path]; ok && !bytes.Equal(a.Data, deb.Files[path].Data) {
			errs = append(errs, fmt.Errorf("%s: the Arch package's %s is not the .deb's", s.name, path))
		}
	}
	scripts := maps.Clone(arch.Scripts)
	if s.scripts {
		if scripts[pkgfile.PostUpgrade] != deb.Scripts[pkgfile.PostInstall] {
			errs = append(errs, fmt.Errorf("%s: the Arch package's post-upgrade script is not the post-install script", s.name))
		}
		delete(scripts, pkgfile.PostUpgrade)
	}
	if !maps.Equal(deb.Scripts, scripts) {
		errs = append(errs, fmt.Errorf("%s: the .deb's and the Arch package's scripts differ", s.name))
	}
	return errs
}

// checkIDs fails unless the sysusers.d file of the .deb deb makes each user of s.ids with its ID,
// which systemd-sysusers also gives the user's group. Only a .deb's contents are read.
func (s spec) checkIDs(deb pkgfile.Package) []error {
	var errs []error
	conf := sysusers + s.name + ".conf"
	for _, name := range slices.Sorted(maps.Keys(s.ids)) {
		id := strconv.FormatUint(uint64(s.ids[name]), 10)
		found := false
		for line := range strings.Lines(string(deb.Files[conf].Data)) {
			if f := strings.Fields(line); len(f) >= 3 && f[0] == "u" && f[1] == name && f[2] == id {
				found = true
			}
		}
		if !found {
			errs = append(errs, fmt.Errorf("%s: %s does not make the user %s with the ID %s", s.name, conf, name, id))
		}
	}
	return errs
}

// shellCheck parses script with sh -n, which runs nothing.
func shellCheck(script string) ([]byte, error) {
	cmd := exec.Command("sh", "-n")
	cmd.Stdin = strings.NewReader(script)
	return cmd.CombinedOutput()
}

// extract writes the files of a .deb under root.
func extract(p pkgfile.Package, root string) error {
	for path, f := range p.Files {
		dst := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, f.Data, f.Mode.Perm()); err != nil {
			return err
		}
	}
	return nil
}

// standInUnit stands in for a unit no package of the release installs and one of them carries a
// drop-in for; its one command is the one verifyRoot gives the root.
const standInUnit = "[Unit]\nDescription=stand-in for another release's unit\n\n[Service]\nType=oneshot\nExecStart=/usr/bin/mkdir -p /run/stand-in\n"

// hostUnits is where this machine's systemd keeps its units.
const hostUnits = "/usr/lib/systemd/system"

// verifyRoot checks what the packages extracted under root install for systemd: each of units with
// systemd-analyze verify, which also checks that each command a unit runs is in the root, and every
// sysusers.d file with systemd-sysusers --dry-run. Either tool's warning is a failure, since
// systemd-analyze warns of an unknown key and still exits 0.
func verifyRoot(root string, units []string) []error {
	var errs []error
	// The one command of a unit that no package installs.
	mkdir, err := os.ReadFile("/usr/bin/mkdir")
	if err != nil {
		return []error{err}
	}
	if err := os.WriteFile(filepath.Join(root, "usr/bin/mkdir"), mkdir, 0o755); err != nil {
		return []error{err}
	}
	n := len(units)
	for _, u := range units {
		out, err := exec.Command("systemd-analyze", "verify", "--root="+root, u).CombinedOutput()
		if err != nil || len(bytes.TrimSpace(out)) > 0 {
			errs = append(errs, fmt.Errorf("systemd-analyze verify %s: %v: %s", u, err, out))
		}
	}
	if n == 0 {
		errs = append(errs, errors.New("no package installs a unit"))
	}
	confs, err := filepath.Glob(filepath.Join(root, "usr/lib/sysusers.d/*.conf"))
	if err != nil || len(confs) == 0 {
		return append(errs, fmt.Errorf("no package installs a sysusers.d file: %v", err))
	}
	empty, err := os.MkdirTemp("", "mvm-sysusers-")
	if err != nil {
		return append(errs, err)
	}
	defer os.RemoveAll(empty)
	if err := os.Mkdir(filepath.Join(empty, "etc"), 0o755); err != nil {
		return append(errs, err)
	}
	out, err := exec.Command("systemd-sysusers", append([]string{"--dry-run", "--root=" + empty}, confs...)...).CombinedOutput()
	if err != nil || regexp.MustCompile(`(?i)fail|invalid|ignor`).Match(out) {
		errs = append(errs, fmt.Errorf("systemd-sysusers: %v: %s", err, out))
	}
	errs = append(errs, checkGuest(root)...)
	errs = append(errs, checkNode(root)...)
	return append(errs, checkVMMs(root)...)
}

// checkNode reads what mvmd-node installs and fails unless each runtime handler's shim
// configuration names that handler, and the containerd drop-in and the k3s template each add every
// handler of type io.containerd.mvmd.v2 that runs the package's shim with its own configuration and
// passes a Pod's annotation mvmd.garam.sh/probes into its container's spec.
func checkNode(root string) []error {
	var errs []error
	for _, h := range runtimeHandlers {
		path := nodeShare + "shim/" + h + ".json"
		b, err := os.ReadFile(filepath.Join(root, path))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		var c struct {
			RuntimeHandler string `json:"runtimeHandler"`
		}
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&c); err != nil {
			errs = append(errs, fmt.Errorf("mvmd-node: %s: %w", path, err))
		} else if c.RuntimeHandler != h {
			errs = append(errs, fmt.Errorf("mvmd-node: %s names the handler %q, not %q", path, c.RuntimeHandler, h))
		}
	}
	for _, path := range []string{containerdDropIn, k3sTemplate} {
		b, err := os.ReadFile(filepath.Join(root, path))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		// Each line by the table it is in, the lines before the first table under "".
		tables := map[string]map[string]bool{}
		table := ""
		for line := range strings.Lines(string(b)) {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
				table = strings.Trim(line, "[]")
				continue
			}
			if tables[table] == nil {
				tables[table] = map[string]bool{}
			}
			tables[table][line] = true
		}
		for _, h := range runtimeHandlers {
			runtime := `plugins."io.containerd.cri.v1.runtime".containerd.runtimes.` + h
			for table, want := range map[string][]string{
				runtime:              {`runtime_type = "io.containerd.mvmd.v2"`, `runtime_path = "` + shimBinary + `"`, `pod_annotations = ["mvmd.garam.sh/probes"]`},
				runtime + ".options": {`ConfigPath = "` + nodeShare + "shim/" + h + `.json"`},
			} {
				for _, line := range want {
					if !tables[table][line] {
						errs = append(errs, fmt.Errorf("mvmd-node: %s has no line %s in [%s]", path, line, table))
					}
				}
			}
		}
	}
	return errs
}

// checkGuest reads the guest.json mvm-guest installs and fails unless each file it names is one the
// package installs, with that SHA-256.
func checkGuest(root string) []error {
	b, err := os.ReadFile(filepath.Join(root, "usr/lib/mvmd/guest/guest.json"))
	if err != nil {
		return []error{err}
	}
	type pin struct{ Path, SHA256 string }
	var g struct {
		Kernels         map[string]pin `json:"kernels"`
		DefaultKernel   string         `json:"default_kernel"`
		GuestInitrd     pin            `json:"guest_initrd"`
		ConverterInitrd pin            `json:"converter_initrd"`
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&g); err != nil {
		return []error{fmt.Errorf("guest.json: %w", err)}
	}
	if _, ok := g.Kernels[g.DefaultKernel]; !ok {
		return []error{fmt.Errorf("guest.json: the default kernel %q is not one of its kernels", g.DefaultKernel)}
	}
	var errs []error
	for _, p := range append(slices.Collect(maps.Values(g.Kernels)), g.GuestInitrd, g.ConverterInitrd) {
		f, err := os.ReadFile(filepath.Join(root, p.Path))
		if err != nil {
			errs = append(errs, fmt.Errorf("guest.json names %s: %w", p.Path, err))
			continue
		}
		if sum := sha256.Sum256(f); hex.EncodeToString(sum[:]) != p.SHA256 {
			errs = append(errs, fmt.Errorf("guest.json names %s with SHA-256 %s, and it has %x", p.Path, p.SHA256, sum))
		}
	}
	return errs
}

// checkVMMs reads the vmm.json each VMM package installs and fails unless it names, by its path and
// SHA-256, the binary the package installs beside it, with an upstream version (ADR 0090).
func checkVMMs(root string) []error {
	var errs []error
	n := 0
	for _, s := range specs {
		for path := range s.files {
			dir, ok := strings.CutPrefix(path, vmmDir)
			if !ok || filepath.Base(path) != "vmm.json" {
				continue
			}
			n++
			dir = filepath.Dir(dir)
			b, err := os.ReadFile(filepath.Join(root, path))
			if err != nil {
				errs = append(errs, err)
				continue
			}
			var m struct{ Version, Path, SHA256 string }
			dec := json.NewDecoder(bytes.NewReader(b))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&m); err != nil {
				errs = append(errs, fmt.Errorf("%s: %s: %w", s.name, path, err))
				continue
			}
			if !regexp.MustCompile(`^v[0-9]`).MatchString(m.Version) {
				errs = append(errs, fmt.Errorf("%s: %s names the version %q, not an upstream tag", s.name, path, m.Version))
			}
			if filepath.Dir(m.Path) != filepath.Dir(path) || s.files[m.Path] != exe {
				errs = append(errs, fmt.Errorf("%s: %s names %s, which is not the binary the package installs in %s%s", s.name, path, m.Path, vmmDir, dir))
				continue
			}
			f, err := os.ReadFile(filepath.Join(root, m.Path))
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if sum := sha256.Sum256(f); hex.EncodeToString(sum[:]) != m.SHA256 {
				errs = append(errs, fmt.Errorf("%s: %s names %s with SHA-256 %s, and it has %x", s.name, path, m.Path, m.SHA256, sum))
			}
		}
	}
	if n == 0 {
		errs = append(errs, errors.New("no package installs a vmm.json"))
	}
	return errs
}
