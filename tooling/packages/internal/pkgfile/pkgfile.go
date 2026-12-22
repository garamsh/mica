// Package pkgfile reads what a .deb, an .rpm or an Arch package (.pkg.tar.zst) installs and runs:
// its name, version and dependencies, its files with their modes and owners, its maintainer scripts,
// its licence and, for a .deb and an Arch package, the files' contents. It reads the formats nfpm
// writes (packaging/build.sh) and needs neither dpkg, rpm nor pacman on the machine.
package pkgfile

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/klauspost/compress/zstd"
)

// The scripts a package runs, by the name nfpm's configuration gives them. Only an Arch package has
// a PostUpgrade script: pacman runs it in place of the post-install script on an upgrade.
const (
	PostInstall = "postinstall"
	PreRemove   = "preremove"
	PostRemove  = "postremove"
	PostUpgrade = "postupgrade"
)

// File is one file or directory a package installs.
type File struct {
	Mode  fs.FileMode
	Owner string
	Group string
	// Data is the file's contents, read from a .deb and an Arch package; an .rpm's are not read.
	Data []byte
}

// Package is what one package file holds.
type Package struct {
	Name    string
	Version string
	// Depends is each dependency as the format spells it: "mvmctl (= 1.0.0)" in a .deb,
	// "mvmctl = 1.0.0-1" in an .rpm and "mvmctl=1.0.0-1" in an Arch package.
	Depends []string
	// Files is every regular file the package installs, by its absolute path. Directories are left
	// out: the two formats list them differently.
	Files map[string]File
	// Scripts is each maintainer script by PostInstall, PreRemove, PostRemove or PostUpgrade, and an
	// Arch package's others by the name nfpm's configuration would give them.
	Scripts map[string]string
	// License is an .rpm's License tag or an Arch package's license line; a .deb's control file has
	// no licence field, so it is empty for a .deb.
	License string
}

// ArchExt is the extension of an Arch package file.
const ArchExt = ".pkg.tar.zst"

// Read reads the package file at name, a .deb, an .rpm or an Arch package by its extension.
func Read(name string) (Package, error) {
	switch {
	case strings.HasSuffix(name, ".deb"):
		return readDeb(name)
	case strings.HasSuffix(name, ".rpm"):
		return readRPM(name)
	case strings.HasSuffix(name, ArchExt):
		return readArch(name)
	}
	return Package{}, fmt.Errorf("%s is neither a .deb, an .rpm nor an Arch package", name)
}

// debScripts names a .deb's maintainer scripts as nfpm's configuration does.
var debScripts = map[string]string{"postinst": PostInstall, "prerm": PreRemove, "postrm": PostRemove}

func readDeb(name string) (Package, error) {
	members, err := readAr(name)
	if err != nil {
		return Package{}, err
	}
	if got := string(members["debian-binary"]); got != "2.0\n" {
		return Package{}, fmt.Errorf("%s: debian-binary is %q, not 2.0", name, got)
	}
	p := Package{Files: map[string]File{}, Scripts: map[string]string{}}
	err = eachTarFile(members["control.tar.gz"], func(h *tar.Header, data []byte) {
		base := path.Base(h.Name)
		if base == "control" {
			p.Name, p.Version, p.Depends = parseControl(string(data))
		}
		if s, ok := debScripts[base]; ok {
			p.Scripts[s] = string(data)
		}
	})
	if err != nil {
		return Package{}, fmt.Errorf("%s: control.tar.gz: %w", name, err)
	}
	err = eachTarFile(members["data.tar.gz"], func(h *tar.Header, data []byte) {
		p.Files[path.Clean("/"+h.Name)] = File{Mode: h.FileInfo().Mode(), Owner: h.Uname, Group: h.Gname, Data: data}
	})
	if err != nil {
		return Package{}, fmt.Errorf("%s: data.tar.gz: %w", name, err)
	}
	if p.Name == "" {
		return Package{}, fmt.Errorf("%s: no control file names the package", name)
	}
	return p, nil
}

// readAr returns the members of the ar archive at name by their names.
func readAr(name string) (map[string][]byte, error) {
	b, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	const magic = "!<arch>\n"
	if !bytes.HasPrefix(b, []byte(magic)) {
		return nil, fmt.Errorf("%s is not an ar archive", name)
	}
	members := map[string][]byte{}
	for rest := b[len(magic):]; len(rest) > 0; {
		if len(rest) < 60 {
			return nil, fmt.Errorf("%s: a member header is cut short", name)
		}
		member := strings.TrimSuffix(strings.TrimSpace(string(rest[:16])), "/")
		size, err := strconv.Atoi(strings.TrimSpace(string(rest[48:58])))
		if err != nil || size < 0 || 60+size > len(rest) {
			return nil, fmt.Errorf("%s: member %q has no readable size", name, member)
		}
		members[member] = rest[60 : 60+size]
		// Members start on an even offset.
		rest = rest[min(len(rest), 60+size+size%2):]
	}
	return members, nil
}

// eachTarFile calls f with each regular file of the gzipped tar b.
func eachTarFile(b []byte, f func(*tar.Header, []byte)) error {
	if b == nil {
		return errors.New("absent")
	}
	z, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return err
	}
	t := tar.NewReader(z)
	for {
		h, err := t.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		data, err := io.ReadAll(t)
		if err != nil {
			return err
		}
		f(h, data)
	}
}

// parseControl reads the package, version and dependencies of a .deb's control file.
func parseControl(control string) (name, version string, depends []string) {
	s := bufio.NewScanner(strings.NewReader(control))
	for s.Scan() {
		key, value, _ := strings.Cut(s.Text(), ":")
		value = strings.TrimSpace(value)
		switch key {
		case "Package":
			name = value
		case "Version":
			version = value
		case "Depends":
			for d := range strings.SplitSeq(value, ",") {
				depends = append(depends, strings.TrimSpace(d))
			}
		}
	}
	return name, version, depends
}

// The header tags pkgfile reads (rpm's lib/rpmtag.h).
const (
	rpmName         = 1000
	rpmVersion      = 1001
	rpmRelease      = 1002
	rpmLicense      = 1014
	rpmFileModes    = 1030
	rpmFileUsers    = 1039
	rpmFileGroups   = 1040
	rpmRequireFlags = 1048
	rpmRequireNames = 1049
	rpmRequireEVRs  = 1050
	rpmDirIndexes   = 1116
	rpmBaseNames    = 1117
	rpmDirNames     = 1118
)

// The header tags of an rpm's scripts.
var rpmScripts = map[uint32]string{1024: PostInstall, 1025: PreRemove, 1026: PostRemove}

// rpmComparisons spells a dependency's comparison by its flags' less, greater and equal bits
// (rpm's lib/rpmds.h).
var rpmComparisons = map[uint64]string{2: "<", 4: ">", 8: "=", 2 | 8: "<=", 4 | 8: ">="}

func readRPM(name string) (Package, error) {
	b, err := os.ReadFile(name)
	if err != nil {
		return Package{}, err
	}
	p, err := parseRPM(b)
	if err != nil {
		return Package{}, fmt.Errorf("%s: %w", name, err)
	}
	return p, nil
}

// rpmParts is an rpm split into what follows its 96-byte lead: the signature header, the header,
// which starts on the next multiple of 8, and the payload after it.
type rpmParts struct {
	signature, header rpmHeader
	// headerBytes is the header from its magic to the end of its data, what a header-only OpenPGP
	// signature signs.
	headerBytes []byte
	payload     []byte
}

// splitRPM reads the parts of the rpm b.
func splitRPM(b []byte) (rpmParts, error) {
	const lead = 96
	if len(b) < lead || !bytes.HasPrefix(b, []byte{0xed, 0xab, 0xee, 0xdb}) {
		return rpmParts{}, errors.New("not an rpm: no lead")
	}
	sig, n, err := readRPMHeader(b[lead:])
	if err != nil {
		return rpmParts{}, fmt.Errorf("signature header: %w", err)
	}
	start := lead + (n+7)/8*8
	if start > len(b) {
		return rpmParts{}, errors.New("header: cut short")
	}
	h, n, err := readRPMHeader(b[start:])
	if err != nil {
		return rpmParts{}, fmt.Errorf("header: %w", err)
	}
	return rpmParts{signature: sig, header: h, headerBytes: b[start : start+n], payload: b[start+n:]}, nil
}

// The tags of an rpm's OpenPGP signatures of its header, in the signature header: rpm puts an RSA
// key's in RSAHEADER and an EdDSA, ECDSA or DSA key's in DSAHEADER (rpm's lib/rpmtag.h).
const (
	rpmSigDSAHeader = 267
	rpmSigRSAHeader = 268
)

// The header tags of the payload's digest and its algorithm, which rpm numbers as OpenPGP numbers
// hash algorithms.
const (
	rpmPayloadDigest     = 5092
	rpmPayloadDigestAlgo = 5093
	rpmHashSHA256        = 8
)

// RPMSigned is what the OpenPGP signatures of an rpm cover. A header-only signature signs Header,
// and Header records PayloadSHA256, the SHA-256 of Payload, so the two together vouch for the whole
// package.
type RPMSigned struct {
	Header []byte
	// Signatures are the OpenPGP signature packets of the signature header, none for an unsigned
	// rpm.
	Signatures    [][]byte
	PayloadSHA256 string
	Payload       []byte
}

// ReadRPMSigned reads what the OpenPGP signatures of the rpm at name cover. An rpm whose header
// records no payload digest, or one by another algorithm than SHA-256, is refused: nothing would
// tie its payload to its signed header.
func ReadRPMSigned(name string) (RPMSigned, error) {
	b, err := os.ReadFile(name)
	if err != nil {
		return RPMSigned{}, err
	}
	p, err := splitRPM(b)
	if err != nil {
		return RPMSigned{}, fmt.Errorf("%s: %w", name, err)
	}
	if algo := p.header.ints[rpmPayloadDigestAlgo]; len(algo) != 1 || algo[0] != rpmHashSHA256 {
		return RPMSigned{}, fmt.Errorf("%s: the header records the payload digest's algorithm as %v, not SHA-256 (%d)", name, algo, rpmHashSHA256)
	}
	digest := p.header.strings[rpmPayloadDigest]
	if len(digest) != 1 {
		return RPMSigned{}, fmt.Errorf("%s: the header holds %d payload digest(s), not 1", name, len(digest))
	}
	s := RPMSigned{Header: p.headerBytes, PayloadSHA256: digest[0], Payload: p.payload}
	for _, tag := range []uint32{rpmSigRSAHeader, rpmSigDSAHeader} {
		if v, ok := p.signature.bins[tag]; ok {
			s.Signatures = append(s.Signatures, v)
		}
	}
	return s, nil
}

// parseRPM reads an rpm's lead, its signature header and its header, and none of its payload.
func parseRPM(b []byte) (Package, error) {
	parts, err := splitRPM(b)
	if err != nil {
		return Package{}, err
	}
	h := parts.header

	p := Package{Files: map[string]File{}, Scripts: map[string]string{}}
	var nvr [3]string
	for i, tag := range []uint32{rpmName, rpmVersion, rpmRelease} {
		v := h.strings[tag]
		if len(v) != 1 {
			return Package{}, fmt.Errorf("header: tag %d holds %d string(s), not 1", tag, len(v))
		}
		nvr[i] = v[0]
	}
	p.Name, p.Version = nvr[0], nvr[1]+"-"+nvr[2]
	if v := h.strings[rpmLicense]; len(v) == 1 {
		p.License = v[0]
	}

	names, flags, evrs := h.strings[rpmRequireNames], h.ints[rpmRequireFlags], h.strings[rpmRequireEVRs]
	if len(flags) != len(names) || len(evrs) != len(names) {
		return Package{}, fmt.Errorf("header: %d required name(s), %d flag(s) and %d version(s)", len(names), len(flags), len(evrs))
	}
	for i, d := range names {
		// rpm adds what the scripts and the format need, such as /bin/sh and rpmlib(...).
		if strings.HasPrefix(d, "/") || strings.HasPrefix(d, "rpmlib(") {
			continue
		}
		// As rpm -qR spells it: the name, then the comparison and the [epoch:]version[-release].
		if op, ok := rpmComparisons[flags[i]&(2|4|8)]; ok && evrs[i] != "" {
			d += " " + op + " " + evrs[i]
		}
		p.Depends = append(p.Depends, d)
	}

	bases, dirs, indexes := h.strings[rpmBaseNames], h.strings[rpmDirNames], h.ints[rpmDirIndexes]
	modes, users, groups := h.ints[rpmFileModes], h.strings[rpmFileUsers], h.strings[rpmFileGroups]
	for _, n := range []int{len(indexes), len(modes), len(users), len(groups)} {
		if n != len(bases) {
			return Package{}, fmt.Errorf("header: %d file name(s) but a file tag of %d entries", len(bases), n)
		}
	}
	for i, base := range bases {
		if indexes[i] >= uint64(len(dirs)) {
			return Package{}, fmt.Errorf("header: file %s names directory %d of %d", base, indexes[i], len(dirs))
		}
		if m, ok := rpmFileMode(modes[i]); ok {
			p.Files[dirs[indexes[i]]+base] = File{Mode: m, Owner: users[i], Group: groups[i]}
		}
	}

	for tag, s := range rpmScripts {
		if v := h.strings[tag]; len(v) == 1 {
			p.Scripts[s] = v[0]
		}
	}
	return p, nil
}

// rpmFileMode converts the st_mode an rpm records for a file, and reports whether the file is a
// regular one.
func rpmFileMode(mode uint64) (fs.FileMode, bool) {
	m := fs.FileMode(mode & 0o777)
	for bit, fm := range map[uint64]fs.FileMode{0o4000: fs.ModeSetuid, 0o2000: fs.ModeSetgid, 0o1000: fs.ModeSticky} {
		if mode&bit != 0 {
			m |= fm
		}
	}
	return m, mode&0o170000 == 0o100000
}

// rpmHeader is an rpm header's entries by tag: those of a string type as strings, those of an
// integer type as integers, those of the binary type as bytes, and none of another type.
type rpmHeader struct {
	strings map[uint32][]string
	ints    map[uint32][]uint64
	bins    map[uint32][]byte
}

// readRPMHeader reads the header structure at the start of b and returns it with its length.
func readRPMHeader(b []byte) (rpmHeader, int, error) {
	if len(b) < 16 {
		return rpmHeader{}, 0, errors.New("cut short")
	}
	if !bytes.HasPrefix(b, []byte{0x8e, 0xad, 0xe8, 0x01}) {
		return rpmHeader{}, 0, errors.New("no header magic")
	}
	// The counts are 32-bit, so the length cannot overflow an int64.
	count, size := int64(binary.BigEndian.Uint32(b[8:])), int64(binary.BigEndian.Uint32(b[12:]))
	if 16+16*count+size > int64(len(b)) {
		return rpmHeader{}, 0, errors.New("cut short")
	}
	index, store := b[16:16+16*count], b[16+16*count:16+16*count+size]
	h := rpmHeader{strings: map[uint32][]string{}, ints: map[uint32][]uint64{}, bins: map[uint32][]byte{}}
	for e := range slices.Chunk(index, 16) {
		tag, kind := binary.BigEndian.Uint32(e), binary.BigEndian.Uint32(e[4:])
		offset, n := int64(binary.BigEndian.Uint32(e[8:])), int64(binary.BigEndian.Uint32(e[12:]))
		if offset > size {
			return rpmHeader{}, 0, fmt.Errorf("tag %d starts past the data", tag)
		}
		data := store[offset:]
		switch kind {
		case 2, 3, 4, 5: // INT8, INT16, INT32, INT64
			width := int64(1) << (kind - 2)
			if n*width > int64(len(data)) {
				return rpmHeader{}, 0, fmt.Errorf("tag %d runs past the data", tag)
			}
			for v := range slices.Chunk(data[:n*width], int(width)) {
				h.ints[tag] = append(h.ints[tag], bigEndian(v))
			}
		case 6, 8, 9: // STRING, STRING_ARRAY, I18NSTRING
			for range n {
				s, rest, ok := bytes.Cut(data, []byte{0})
				if !ok {
					return rpmHeader{}, 0, fmt.Errorf("tag %d runs past the data", tag)
				}
				h.strings[tag], data = append(h.strings[tag], string(s)), rest
			}
		case 7: // BIN, whose count is its length in bytes
			if n > int64(len(data)) {
				return rpmHeader{}, 0, fmt.Errorf("tag %d runs past the data", tag)
			}
			h.bins[tag] = data[:n]
		}
	}
	return h, int(16 + 16*count + size), nil
}

// bigEndian reads the unsigned big-endian integer b of up to 8 bytes.
func bigEndian(b []byte) uint64 {
	var v uint64
	for _, c := range b {
		v = v<<8 | uint64(c)
	}
	return v
}

// readArch reads an Arch package: a zstd-compressed tar whose .PKGINFO names the package, its
// version, dependencies and licence, whose .INSTALL holds its scripts as shell functions, and whose
// other regular files are what it installs. Its tar records a file's owner by number only, which
// is spelled root for 0, as pacman extracts it.
func readArch(name string) (Package, error) {
	f, err := os.Open(name)
	if err != nil {
		return Package{}, err
	}
	defer f.Close()
	z, err := zstd.NewReader(f)
	if err != nil {
		return Package{}, fmt.Errorf("%s: %w", name, err)
	}
	defer z.Close()
	p := Package{Files: map[string]File{}, Scripts: map[string]string{}}
	var pkginfo, install []byte
	t := tar.NewReader(z)
	for {
		h, err := t.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return Package{}, fmt.Errorf("%s: %w", name, err)
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		data, err := io.ReadAll(t)
		if err != nil {
			return Package{}, fmt.Errorf("%s: %w", name, err)
		}
		switch h.Name {
		case ".PKGINFO":
			pkginfo = data
		case ".INSTALL":
			install = data
		case ".MTREE", ".BUILDINFO":
		default:
			p.Files[path.Clean("/"+h.Name)] = File{Mode: h.FileInfo().Mode(), Owner: tarOwner(h.Uname, h.Uid),
				Group: tarOwner(h.Gname, h.Gid), Data: data}
		}
	}
	if pkginfo == nil {
		return Package{}, fmt.Errorf("%s: no .PKGINFO names the package", name)
	}
	parsePkginfo(&p, string(pkginfo))
	if p.Name == "" || p.Version == "" {
		return Package{}, fmt.Errorf("%s: .PKGINFO names no package or no version", name)
	}
	if install != nil {
		if p.Scripts, err = parseInstall(string(install)); err != nil {
			return Package{}, fmt.Errorf("%s: .INSTALL: %w", name, err)
		}
	}
	return p, nil
}

// tarOwner is the owner a tar header records: its name, or root for the ID 0 with no name, or the
// ID.
func tarOwner(name string, id int) string {
	switch {
	case name != "":
		return name
	case id == 0:
		return "root"
	}
	return strconv.Itoa(id)
}

// parsePkginfo reads the package, version, dependencies and licence of an Arch package's .PKGINFO,
// whose lines are "key = value"; the version is pkgver, which holds the package's release.
func parsePkginfo(p *Package, pkginfo string) {
	for line := range strings.Lines(pkginfo) {
		key, value, ok := strings.Cut(strings.TrimSpace(line), " = ")
		if !ok || strings.HasPrefix(key, "#") {
			continue
		}
		switch key {
		case "pkgname":
			p.Name = value
		case "pkgver":
			p.Version = value
		case "depend":
			p.Depends = append(p.Depends, value)
		case "license":
			p.License = value
		}
	}
}

// installFunction is the line nfpm opens each script of an Arch package's .INSTALL with; the script
// follows, then a line holding "}" and an empty line.
var installFunction = regexp.MustCompile(`(?m)^function ([a-z_]+)\(\) \{\n`)

// parseInstall returns the scripts of an Arch package's .INSTALL by the name nfpm's configuration
// gives them: post_install is PostInstall, post_upgrade PostUpgrade, and so on.
func parseInstall(install string) (map[string]string, error) {
	scripts := map[string]string{}
	heads := installFunction.FindAllStringSubmatchIndex(install, -1)
	if len(heads) == 0 || heads[0][0] != 0 {
		return nil, errors.New("does not start with a function")
	}
	for i, h := range heads {
		end := len(install)
		if i+1 < len(heads) {
			end = heads[i+1][0]
		}
		body, ok := strings.CutSuffix(install[h[1]:end], "\n}\n\n")
		if !ok {
			return nil, fmt.Errorf("the function %s does not end with a line holding }", install[h[2]:h[3]])
		}
		name := strings.ReplaceAll(install[h[2]:h[3]], "_", "")
		if _, dup := scripts[name]; dup {
			return nil, fmt.Errorf("the function %s is defined twice", install[h[2]:h[3]])
		}
		scripts[name] = body
	}
	return scripts, nil
}
