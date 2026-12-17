package v1alpha2

import (
	"fmt"
	"path"
	"strings"
)

// CgroupPath answers the path from the cgroup v2 root that a Machine's cgroup
// names (runtime-api.md, RA-161): an absolute clean path as it is, or the
// systemd form "<slice>:<prefix>:<name>" as the scope "<prefix>-<name>.scope"
// under the slice's path, where "a-b.slice" is "/a.slice/a-b.slice" and
// "-.slice" is the root.
func CgroupPath(cgroup string) (string, error) {
	if strings.ContainsRune(cgroup, 0) {
		return "", fmt.Errorf("the cgroup %q holds a NUL", cgroup)
	}
	if strings.HasPrefix(cgroup, "/") {
		if cgroup == "/" || path.Clean(cgroup) != cgroup {
			return "", fmt.Errorf("the cgroup %q is not a clean path below the cgroup root", cgroup)
		}
		return cgroup, nil
	}
	parts := strings.Split(cgroup, ":")
	if len(parts) != 3 {
		return "", fmt.Errorf("the cgroup %q is neither an absolute path nor the systemd form <slice>:<prefix>:<name>", cgroup)
	}
	slice, prefix, name := parts[0], parts[1], parts[2]
	dir, err := slicePath(slice)
	if err != nil {
		return "", fmt.Errorf("the cgroup %q: %w", cgroup, err)
	}
	for _, p := range []string{prefix, name} {
		if p == "" || strings.Contains(p, "/") || p == "." || p == ".." {
			return "", fmt.Errorf("the cgroup %q has a prefix or name that is not one path component", cgroup)
		}
	}
	return path.Join(dir, prefix+"-"+name+".scope"), nil
}

// slicePath expands a systemd slice name to its path, as systemd nests a
// slice under the slice each dash-separated prefix of its name names.
func slicePath(slice string) (string, error) {
	if slice == "-.slice" {
		return "/", nil
	}
	base, ok := strings.CutSuffix(slice, ".slice")
	if !ok || base == "" || strings.Contains(base, "/") || strings.Contains(base, "--") || strings.HasPrefix(base, "-") || strings.HasSuffix(base, "-") {
		return "", fmt.Errorf("%q is not a systemd slice name", slice)
	}
	dir, prefix := "/", ""
	for i, part := range strings.Split(base, "-") {
		if i > 0 {
			prefix += "-"
		}
		prefix += part
		dir = path.Join(dir, prefix+".slice")
	}
	return dir, nil
}
