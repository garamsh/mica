package plugin

import (
	"bytes"
	"fmt"
	"path"
	"slices"
	"strings"
)

// SnapshotScript lists the builder's root file system into file: for every entry on the root's
// file system and on the overlays the guest mounts on /usr, /opt and /etc (ADR 0122 item 4), its
// type, mode, owner, group, size, modification time, path and link target, each field ended by
// NUL. Each start point is walked without crossing into another mount, so the image and root disk
// under /run/mvmd and the pseudo filesystems stay out; a tree the base lacks is skipped, and an
// entry listed from two start points reads the same both times. It needs GNU find.
func SnapshotScript(file string) string {
	return `set -- /; for t in /usr /opt /etc; do [ -d "$t" ] && [ ! -L "$t" ] && set -- "$@" "$t"; done; ` +
		`find "$@" -xdev -printf '%y\0%m\0%U\0%G\0%s\0%T@\0%p\0%l\0' > ` + shellQuote(file)
}

// Entry is one file system entry of a snapshot.
type Entry struct {
	Type, Mode, UID, GID, Size, MTime, Link string
}

// ParseSnapshot reads what SnapshotScript wrote, keyed by the path below /, "" being / itself.
func ParseSnapshot(b []byte) (map[string]Entry, error) {
	fields := bytes.Split(b, []byte{0})
	if len(fields) == 0 || len(fields[len(fields)-1]) != 0 || (len(fields)-1)%8 != 0 {
		return nil, fmt.Errorf("a snapshot of %d bytes is not records of eight fields", len(b))
	}
	out := map[string]Entry{}
	for i := 0; i+8 <= len(fields)-1; i += 8 {
		f := fields[i : i+8]
		p := string(f[6])
		if !strings.HasPrefix(p, "/") {
			return nil, fmt.Errorf("a snapshot names %q, which is not absolute", p)
		}
		out[strings.TrimPrefix(path.Clean(p), "/")] = Entry{
			Type: string(f[0]), Mode: string(f[1]), UID: string(f[2]), GID: string(f[3]),
			Size: string(f[4]), MTime: string(f[5]), Link: string(f[7]),
		}
	}
	return out, nil
}

// scratch are the trees a build's writes and removals there are dropped from: temporary files,
// caches, logs and the package managers' databases, which a layer merged over a workspace's own
// must not replace (ADR 0152 item 3).
var scratch = []string{
	"tmp", "var/tmp", "run", "var/run", "var/cache", "var/log",
	"var/lib/apt", "var/lib/dpkg", "var/lib/rpm", "var/lib/dnf", "var/lib/yum", "lib/apk/db",
	"proc", "sys", "dev",
}

// secretFiles are files that hold one machine's secret or identity, which a layer must not carry:
// dropped, and made again by the workspace (ADR 0152 item 3).
var secretFiles = []string{"etc/ssh/ssh_host_*", "etc/machine-id", "etc/shadow-", "etc/gshadow-"}

// kept are the trees a plugin's layers hold (ADR 0122 item 5).
var kept = []string{"usr", "opt", "etc"}

func under(p string, trees []string) bool {
	for _, t := range trees {
		if p == t || strings.HasPrefix(p, t+"/") {
			return true
		}
	}
	return false
}

func secret(p string) bool {
	for _, g := range secretFiles {
		if ok, _ := path.Match(g, p); ok {
			return true
		}
	}
	return false
}

// Diff is what a build changed, sorted by path.
type Diff struct {
	// Kept are the paths the layers hold: every entry written under usr/, opt/ or etc/ and the
	// directories above them, parents before children.
	Kept []string
	// Dropped are written secrets the layers leave out.
	Dropped []string
	// Refused are writes outside usr/, opt/ and etc/, and removals of the base's entries,
	// outside the scratch trees; any refuses the build.
	Refused []string
}

// changed reports whether a differs from b; a directory's size and time change with its entries,
// so only its type, mode and owner count.
func changed(a, b Entry) bool {
	if a.Type == "d" && b.Type == "d" {
		return a.Mode != b.Mode || a.UID != b.UID || a.GID != b.GID
	}
	return a != b
}

// Compare is the difference from the snapshot before to the one after.
func Compare(before, after map[string]Entry) Diff {
	var d Diff
	keep := map[string]bool{}
	for p, e := range after {
		if p == "" || under(p, scratch) {
			continue
		}
		if b, ok := before[p]; ok && !changed(b, e) {
			continue
		}
		switch {
		case secret(p):
			d.Dropped = append(d.Dropped, "/"+p)
		case under(p, kept):
			keep[p] = true
			for dir := path.Dir(p); dir != "."; dir = path.Dir(dir) {
				keep[dir] = true
			}
		default:
			d.Refused = append(d.Refused, "/"+p+" (written)")
		}
	}
	for p := range before {
		if _, ok := after[p]; !ok && p != "" && !under(p, scratch) {
			d.Refused = append(d.Refused, "/"+p+" (removed)")
		}
	}
	for p := range keep {
		d.Kept = append(d.Kept, p)
	}
	slices.Sort(d.Kept)
	slices.Sort(d.Dropped)
	slices.Sort(d.Refused)
	return d
}

// maxNamed bounds the paths an error names.
const maxNamed = 40

// Err is the refusal of a diff that refuses anything, naming the paths, or nil.
func (d Diff) Err() error {
	if len(d.Refused) == 0 {
		return nil
	}
	named := d.Refused[:min(len(d.Refused), maxNamed)]
	more := ""
	if n := len(d.Refused) - len(named); n > 0 {
		more = fmt.Sprintf("\n  and %d more", n)
	}
	return fmt.Errorf("the Feature wrote or removed outside /usr, /opt and /etc, which a plugin layer cannot carry: change the Feature, or keep that step outside the plugin:\n  %s%s",
		strings.Join(named, "\n  "), more)
}

// List is Kept as the NUL-separated list GNU tar's --null -T reads.
func (d Diff) List() []byte {
	var b bytes.Buffer
	for _, p := range d.Kept {
		b.WriteString(p)
		b.WriteByte(0)
	}
	return b.Bytes()
}
