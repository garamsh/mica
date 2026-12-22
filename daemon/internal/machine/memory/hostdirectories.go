package memory

import (
	"context"
	"fmt"
	"sync"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// HostDirectories is an in-memory machine.HostDirectories: the directories it
// holds are the ones it resolves, each to the path and owner given. A path it
// does not hold is refused as invalid.
type HostDirectories struct {
	mu    sync.Mutex
	known map[string]machine.ResolvedDirectory
	exec  string
}

// NewHostDirectories returns a node that allows no directory yet and names
// "/usr/libexec/virtiofsd" as its virtiofsd.
func NewHostDirectories() *HostDirectories {
	return &HostDirectories{known: map[string]machine.ResolvedDirectory{}, exec: "/usr/libexec/virtiofsd"}
}

// Allow makes Resolve answer for path with what.
func (h *HostDirectories) Allow(path string, what machine.ResolvedDirectory) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.known[path] = what
}

// Resolve implements machine.HostDirectories.
func (h *HostDirectories) Resolve(_ context.Context, path string) (machine.ResolvedDirectory, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, ok := h.known[path]
	if !ok {
		return machine.ResolvedDirectory{}, &machine.Error{Kind: machine.ErrInvalid, Reason: fmt.Sprintf("the host directory %q is not one the node allows", path)}
	}
	return r, nil
}

// Virtiofsd implements machine.HostDirectories.
func (h *HostDirectories) Virtiofsd() string { return h.exec }

// Root implements machine.HostDirectories.
func (h *HostDirectories) Root() string { return "/srv/share" }
