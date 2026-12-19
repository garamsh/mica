// Package release is the release a program of mvmd was built for and the
// compatibility window between the programs of two releases (ADR 0120 item 6,
// ADR 0188).
//
// A release build stamps the tag into every program with
//
//	-ldflags '-X github.com/garamsh/mvmd/lib/release.version=<tag>'
//
// A build from a checkout is not stamped: its Version is empty, and a window
// with an unstamped side is not checked.
package release

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"
)

// AnnotationControllerRelease is the annotation mvm-controller writes on
// each of its RuntimeClasses, its release, which every node agent reads to
// check its window (ADR 0188).
const AnnotationControllerRelease = "mvmd.garam.sh/controller-release"

// ConditionReleaseWindow is the Node condition each node agent writes: whether
// it, its shim and the controller are within their window, naming the three
// releases, which mvmctl cluster upgrade-check reads (ADR 0188).
const ConditionReleaseWindow = "mvmd.garam.sh/ReleaseWindow"

// version is the release tag, such as v0.2.0, that the build stamped.
var version string

// Version answers the release this program was built for, or "" for a build
// that was not stamped.
func Version() string { return version }

// Parsed is a release tag's major, minor and patch numbers and its
// pre-release, as v0.2.0-rc.1 is {0, 2, 0, "rc.1"}.
type Parsed struct {
	Major, Minor, Patch int
	Pre                 string
}

// Parse reads a release tag, v<major>.<minor>.<patch> with an optional
// -<pre-release> and +<build>, the leading v optional, as a chart's
// appVersion drops it.
func Parse(tag string) (Parsed, error) {
	s := strings.TrimPrefix(tag, "v")
	s, _, _ = strings.Cut(s, "+")
	s, pre, _ := strings.Cut(s, "-")
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return Parsed{}, fmt.Errorf("release %q is not v<major>.<minor>.<patch>", tag)
	}
	var n [3]int
	for i, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 || (len(p) > 1 && p[0] == '0') {
			return Parsed{}, fmt.Errorf("release %q is not v<major>.<minor>.<patch>", tag)
		}
		n[i] = v
	}
	return Parsed{Major: n[0], Minor: n[1], Patch: n[2], Pre: pre}, nil
}

// String answers the minor line, such as v0.2.
func (p Parsed) String() string { return fmt.Sprintf("v%d.%d", p.Major, p.Minor) }

// minors answers how many minor releases b is ahead of a, or false when they
// are of different majors.
func minors(a, b Parsed) (int, bool) {
	if a.Major != b.Major {
		return 0, false
	}
	return b.Minor - a.Minor, true
}

// Behind checks that the program of release lower is the release of upper or
// of the minor before it, which is the window in which a node agent or shim
// works with the controller and chart of upper. Either tag empty, an
// unstamped build, is not checked.
func Behind(lower, upper string) error {
	if lower == "" || upper == "" {
		return nil
	}
	l, err := Parse(lower)
	if err != nil {
		return err
	}
	u, err := Parse(upper)
	if err != nil {
		return err
	}
	d, ok := minors(l, u)
	switch {
	case !ok || d > 1:
		return fmt.Errorf("%s is more than one minor release behind %s", lower, upper)
	case d < 0:
		return fmt.Errorf("%s is ahead of %s, which is upgraded first", lower, upper)
	}
	return nil
}

// Beside checks that two programs a node runs together, the node agent and
// the shim, are of releases at most one minor apart, either one first: each is
// in the window of the same controller. Either tag empty is not checked.
func Beside(a, b string) error {
	if a == "" || b == "" {
		return nil
	}
	pa, err := Parse(a)
	if err != nil {
		return err
	}
	pb, err := Parse(b)
	if err != nil {
		return err
	}
	if d, ok := minors(pa, pb); !ok || d > 1 || d < -1 {
		return fmt.Errorf("%s and %s are more than one minor release apart", a, b)
	}
	return nil
}

// Compare orders two parsed releases as semantic versioning does: by major,
// minor and patch, then a release after each of its pre-releases, and two
// pre-releases by their dot-separated identifiers, numbers numerically and
// before words. It answers -1, 0 or +1 as a is before, the same as or after b.
func Compare(a, b Parsed) int {
	if c := cmp.Compare(a.Major, b.Major); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Minor, b.Minor); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Patch, b.Patch); c != 0 {
		return c
	}
	switch {
	case a.Pre == b.Pre:
		return 0
	case a.Pre == "":
		return 1
	case b.Pre == "":
		return -1
	}
	as, bs := strings.Split(a.Pre, "."), strings.Split(b.Pre, ".")
	for i := range min(len(as), len(bs)) {
		if c := comparePre(as[i], bs[i]); c != 0 {
			return c
		}
	}
	return cmp.Compare(len(as), len(bs))
}

// comparePre orders two identifiers of a pre-release.
func comparePre(a, b string) int {
	na, errA := strconv.Atoi(a)
	nb, errB := strconv.Atoi(b)
	switch {
	case errA == nil && errB == nil:
		return cmp.Compare(na, nb)
	case errA == nil:
		return -1
	case errB == nil:
		return 1
	}
	return strings.Compare(a, b)
}
