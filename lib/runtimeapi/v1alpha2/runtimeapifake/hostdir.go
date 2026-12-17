package runtimeapifake

import (
	"strings"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// checkHostDirectory refuses a create's host directory as runtime-api.md's Host directory says
// (RA-47): on a node that allows none it is a failed precondition; a path that is not absolute and
// clean, the root, / or not strictly below the root, and a mount path the guest may not use, are
// invalid; and a directory another Machine holds, contains or lies inside is a conflict naming
// that Machine. On success the request's directory is reported with its owner. s.mu is held.
func (s *Server) checkHostDirectory(req *v1alpha2.CreateMachineRequest) error {
	h := req.GetHostDirectory()
	if h == nil {
		return nil
	}
	if s.hostRoot == "" || !s.capable(v1alpha2.Capability_CAPABILITY_HOST_DIRECTORY) {
		return fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "the node allows no host directory: its configuration has no host_directory section")
	}
	p := h.GetPath()
	if !cleanAbsolute(p) || p == "/" || !strictlyBelow(s.hostRoot, p) {
		return invalid("the host directory " + p + " is not an absolute, clean path strictly below the node's root " + s.hostRoot)
	}
	mount := h.GetMountPath()
	if !cleanAbsolute(mount) || mount == "/" {
		return invalid("the host directory's mount path " + mount + " is not an absolute, clean path other than /")
	}
	for _, reserved := range []string{"/proc", "/sys", "/dev", "/run/mvmd"} {
		if within(reserved, mount) {
			return invalid("the host directory's mount path " + mount + " is under " + reserved)
		}
	}
	for _, a := range req.GetDisks() {
		if a.GetMountPath() == mount {
			return invalid("the host directory's mount path " + mount + " is a disk's mount path")
		}
	}
	for _, m := range sortedValues(s.machines) {
		held := m.pb.GetHostDirectory().GetPath()
		if held != "" && (within(held, p) || within(p, held)) {
			return fail(v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "the host directory "+p+" meets "+held+", which Machine "+m.pb.GetId()+" holds")
		}
	}
	return nil
}

// within reports whether p is dir or lies inside it.
func within(dir, p string) bool {
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}

// strictlyBelow reports whether p lies inside dir and is not dir.
func strictlyBelow(dir, p string) bool { return p != dir && within(dir, p) }
