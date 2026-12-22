package task

import (
	"context"
	"os"
	"syscall"

	"github.com/containerd/log"
)

// execKey names an exec process of a container.
type execKey struct{ containerID, execID string }

// streams are the stdio paths of an exec and, from its start to its exit, the
// shim's own ends of them, beside the node agent's: write ends of the outputs
// and a read end of the input, which the shim neither writes nor reads. The node
// agent's restart closes the ends it holds; while the shim holds one, containerd
// sees no end of an output and no broken input, and the streams go on once the
// node agent is back.
type streams struct {
	stdin   string
	outputs []string
	ends    []*os.File
}

// keepStreams notes the stdio paths of a registered exec.
func (s *Service) keepStreams(k execKey, stdin string, outputs ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.streams[k] = &streams{stdin: stdin, outputs: outputs}
}

// openInput opens the shim's read end of an exec's input path. The node agent
// has opened its own by then: it waits there for the writer that the first open
// lets in, and would miss one that came and left before.
func (s *Service) openInput(ctx context.Context, k execKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.streams[k]
	if o == nil || o.stdin == "" {
		return
	}
	end, err := os.OpenFile(o.stdin, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		log.G(ctx).WithError(err).WithField("path", o.stdin).Warn("hold an exec's input open")
		return
	}
	o.ends = append(o.ends, end)
}

// openOutputs opens the shim's write ends of an exec's output paths. containerd
// opens its read ends before it registers the exec, so a path with none is only
// logged: the exec runs, and a restart of the node agent may end its stream.
func (s *Service) openOutputs(ctx context.Context, k execKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.streams[k]
	if o == nil || o.ends != nil {
		return
	}
	for _, path := range o.outputs {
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

// closeStreams closes the shim's ends of an exec's stdio paths and forgets them, so containerd sees the end of the output once the node agent has
// closed its own.
func (s *Service) closeStreams(k execKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if o := s.streams[k]; o != nil {
		for _, end := range o.ends {
			_ = end.Close()
		}
		delete(s.streams, k)
	}
}
