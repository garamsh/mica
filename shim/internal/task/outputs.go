package task

import (
	"context"
	"os"
	"syscall"

	"github.com/containerd/log"
)

// execKey names an exec process of a container.
type execKey struct{ containerID, execID string }

// outputs are the stdout and stderr paths of an exec and, from its start to its
// exit, the shim's own write ends of them. The node agent writes the output,
// and its restart closes the ends it holds; while the shim holds one, containerd
// sees no end of the stream then and reads on once the node agent is back.
type outputs struct {
	paths []string
	ends  []*os.File
}

// keepOutputs notes the output paths of a registered exec.
func (s *Service) keepOutputs(k execKey, paths ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.outputs[k] = &outputs{paths: paths}
}

// openOutputs opens the shim's write ends of an exec's output paths. containerd
// opens its read ends before it registers the exec, so a path with none is only
// logged: the exec runs, and a restart of the node agent may end its stream.
func (s *Service) openOutputs(ctx context.Context, k execKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.outputs[k]
	if o == nil || o.ends != nil {
		return
	}
	for _, path := range o.paths {
		if path == "" {
			continue
		}
		end, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			log.G(ctx).WithError(err).WithField("path", path).Warn("hold an exec's output open")
			continue
		}
		o.ends = append(o.ends, end)
	}
}

// closeOutputs closes the shim's write ends of an exec's output paths and
// forgets them, so containerd sees the end of the output once the node agent has
// closed its own.
func (s *Service) closeOutputs(k execKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if o := s.outputs[k]; o != nil {
		for _, end := range o.ends {
			_ = end.Close()
		}
		delete(s.outputs, k)
	}
}
