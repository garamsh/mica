package supervisor

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"syscall"

	pb "github.com/garamsh/mica/daemon/internal/supervisorapi/v1alpha1"
)

// pageServeCommand is the argument that makes this binary the page server of a
// restore (ADR 0177): pageserver.Main, given the chunk index, the chunk
// directory and the socket, at their paths in its root.
const pageServeCommand = "serve-memory"

const (
	// inPageIndex and inPageChunks are where the page server's root holds the
	// chunk index and, under their digests, the chunks.
	inPageIndex  = "/snapshot/memory.chunks"
	inPageChunks = "/snapshot/chunks"
	// pageServerLog is the page server's output in the run directory, beside
	// the VMM's.
	pageServerLog = "pageserver.log"
)

// checkPageServer refuses a page server the supervisor cannot confine as it
// is described: a path that is not absolute and clean, a chunk not named by a
// SHA-256 in lowercase hex or named twice, or a socket that is not a file
// directly in the run directory.
func checkPageServer(req *pb.StartRequest) error {
	ps := req.GetPageServer()
	if ps == nil {
		return nil
	}
	clean := func(what, path string) error {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return fmt.Errorf("the page server's %s %q is not an absolute, clean path", what, path)
		}
		return nil
	}
	if err := clean("chunk index", ps.GetIndex()); err != nil {
		return err
	}
	if err := clean("socket", ps.GetSocket()); err != nil {
		return err
	}
	if filepath.Dir(ps.GetSocket()) != req.GetRunDir() {
		return fmt.Errorf("the page server's socket %q is not directly in the run directory %q", ps.GetSocket(), req.GetRunDir())
	}
	if ps.GetCgroup() != "" {
		if err := clean("cgroup", ps.GetCgroup()); err != nil {
			return err
		}
		if ps.GetMemoryBytes() == 0 || ps.GetTasks() == 0 || !(ps.GetCpus() > 0) || math.IsInf(ps.GetCpus(), 0) {
			return fmt.Errorf("the page server's limits of %d bytes, %d tasks and %v CPUs limit nothing or everything", ps.GetMemoryBytes(), ps.GetTasks(), ps.GetCpus())
		}
	}
	seen := map[string]bool{}
	for _, c := range ps.GetChunks() {
		if err := clean("chunk", c); err != nil {
			return err
		}
		name := filepath.Base(c)
		if !sha256Hex.MatchString(name) {
			return fmt.Errorf("the page server's chunk %q is not named by a SHA-256 in lowercase hex", c)
		}
		if seen[name] {
			return fmt.Errorf("the page server's chunk %s is given twice", name)
		}
		seen[name] = true
	}
	return nil
}

// pageServerRequest describes the page server as a process for the
// confinement: this executable, as the Machine's user, in its own cgroup and
// the VMM's run directory, holding read-only only the chunk index and the
// chunks, with no device node and a network namespace of its own.
func pageServerRequest(self string, req *pb.StartRequest) *pb.StartRequest {
	ps := req.GetPageServer()
	files := []*pb.BlockDevice{{Path: ps.GetIndex(), InPath: inPageIndex, ReadOnly: true}}
	for _, c := range ps.GetChunks() {
		files = append(files, &pb.BlockDevice{Path: c, InPath: filepath.Join(inPageChunks, filepath.Base(c)), ReadOnly: true})
	}
	cgroup := ps.GetCgroup()
	if cgroup == "" {
		cgroup = req.GetCgroup()
	}
	return &pb.StartRequest{
		Process: &pb.Process{
			Executable: self,
			Args:       []string{pageServeCommand, inPageIndex, inPageChunks, filepath.Join(req.GetRunDirInPath(), filepath.Base(ps.GetSocket()))},
			BootFiles:  files,
		},
		Uid:          req.GetUid(),
		Gid:          req.GetGid(),
		RunDir:       req.GetRunDir(),
		RunDirInPath: req.GetRunDirInPath(),
		Cgroup:       cgroup,
	}
}

// pageServerLimits are the limits of the page server's cgroup: its own, or the
// VMM's where the request puts it in the VMM's cgroup.
func pageServerLimits(ps *pb.PageServer, vmm limits) limits {
	if ps.GetCgroup() == "" {
		return vmm
	}
	return limits{
		memoryMax: ps.GetMemoryBytes(),
		pidsMax:   ps.GetTasks(),
		cpuQuota:  uint64(math.Round(ps.GetCpus() * cpuPeriod)),
		cpuPeriod: cpuPeriod,
	}
}

// startPageServer starts the page server confined by the steps the VMM is
// (ADR 0015), before the VMM, and returns its id. lim are the VMM's limits. Its standard input is empty
// and its output goes to its log in the run directory. The supervisor reaps it
// with its other children, and the namespace ends when it does (see reap).
func startPageServer(socket string, req *pb.StartRequest, lim limits) (int, error) {
	self, err := os.Executable()
	if err != nil {
		return 0, fmt.Errorf("find the supervisor's own executable: %w", err)
	}
	sub := pageServerRequest(self, req)
	if err := checkRequest(sub); err != nil {
		return 0, err
	}
	log, err := openLog(filepath.Join(req.GetRunDir(), pageServerLog), req.GetUid(), req.GetGid())
	if err != nil {
		return 0, fmt.Errorf("make the page server's log: %w", err)
	}
	defer log.Close()
	in, err := os.Open(os.DevNull)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	return start(socket, sub, pageServerLimits(req.GetPageServer(), lim), log, in, log)
}

// openLog makes a log a confined process's output goes to, as its user. A
// file or a link a former process left there is removed first, and the new
// file is made exclusively and not through a link, since the supervisor
// creates it as root.
func openLog(path string, uid, gid uint32) (*os.File, error) {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|os.O_APPEND|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Chown(int(uid), int(gid)); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
