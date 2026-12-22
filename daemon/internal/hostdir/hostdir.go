// Package hostdir is the adapter behind machine.HostDirectories: the files of
// the node's host that decide which directory a Machine may share with its
// guest (ADR 0110).
package hostdir

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// Host resolves a requested directory against the one root the node allows.
type Host struct {
	root      string
	virtiofsd string
	// forbidden are the directories of micad's own state; a share may be none of
	// them and neither inside nor above one.
	forbidden []string
}

var _ machine.HostDirectories = (*Host)(nil)

// New returns the Host for root, which is resolved once, here: it must be an
// absolute path of an existing directory other than "/". virtiofsd is the
// absolute path of the virtiofsd binary. forbidden are the directories of micad's
// state, run files, disks and snapshots, which no share may touch.
func New(root, virtiofsd string, forbidden ...string) (*Host, error) {
	if !filepath.IsAbs(root) || !filepath.IsAbs(virtiofsd) {
		return nil, fmt.Errorf("the host directory root %q and virtiofsd %q are absolute paths", root, virtiofsd)
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("resolve the host directory root: %w", err)
	}
	info, err := os.Stat(resolved)
	switch {
	case err != nil:
		return nil, fmt.Errorf("the host directory root: %w", err)
	case !info.IsDir():
		return nil, fmt.Errorf("the host directory root %q is not a directory", root)
	case resolved == "/":
		return nil, fmt.Errorf("the host directory root is /")
	}
	h := &Host{root: resolved, virtiofsd: virtiofsd}
	for _, f := range forbidden {
		if f == "" {
			continue
		}
		// A directory that is not there yet cannot be reached through a link, so
		// it is kept as it is named.
		if r, err := filepath.EvalSymlinks(f); err == nil {
			f = r
		}
		h.forbidden = append(h.forbidden, filepath.Clean(f))
	}
	return h, nil
}

// Virtiofsd implements machine.HostDirectories.
func (h *Host) Virtiofsd() string { return h.virtiofsd }

// Root implements machine.HostDirectories.
func (h *Host) Root() string { return h.root }

// Resolve implements machine.HostDirectories.
func (h *Host) Resolve(_ context.Context, path string) (machine.ResolvedDirectory, error) {
	refuse := func(format string, a ...any) (machine.ResolvedDirectory, error) {
		return machine.ResolvedDirectory{}, &machine.Error{Kind: machine.ErrInvalid, Reason: "host directory: " + fmt.Sprintf(format, a...)}
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return refuse("%q is not an absolute, clean path", path)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return refuse("%q cannot be resolved: %v", path, err)
	}
	if !strictlyBelow(h.root, resolved) {
		return refuse("%q is not below the node's host directory root", path)
	}
	for _, f := range h.forbidden {
		if within(f, resolved) || within(resolved, f) {
			return refuse("%q holds or lies inside micad's own files", path)
		}
	}
	if err := h.refuseWritableAbove(resolved); err != nil {
		return refuse("%v", err)
	}
	var st syscall.Stat_t
	if err := syscall.Stat(resolved, &st); err != nil {
		return refuse("%q cannot be read: %v", path, err)
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		return refuse("%q is not a directory", path)
	}
	if st.Uid == 0 {
		return refuse("%q is owned by root, whose ids a guest must not write as", path)
	}
	return machine.ResolvedDirectory{Path: resolved, UID: st.Uid, GID: st.Gid}, nil
}

// refuseWritableAbove refuses a directory whose path, from the root down to the
// directory's parent, passes through a directory that its group or others can
// write: whoever can write there can rename the directory and put another where
// it was, which the supervisor then refuses at the start, so the Machine fails
// there instead of serving what it was not given (ADR 0110 item 2).
func (h *Host) refuseWritableAbove(resolved string) error {
	for dir := filepath.Dir(resolved); ; dir = filepath.Dir(dir) {
		var st syscall.Stat_t
		if err := syscall.Lstat(dir, &st); err != nil {
			return fmt.Errorf("%q cannot be read: %v", dir, err)
		}
		if st.Mode&(syscall.S_IWGRP|syscall.S_IWOTH) != 0 {
			return fmt.Errorf("%q, above the directory, is writable by its group or others", dir)
		}
		if dir == h.root {
			return nil
		}
	}
}

// within reports whether p is dir or lies inside it.
func within(dir, p string) bool {
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}

// strictlyBelow reports whether p lies inside dir and is not dir.
func strictlyBelow(dir, p string) bool { return p != dir && within(dir, p) }
