// Package confine runs the program that reads what one computer's guest sends with the least rights
// (docs/architecture/device-driver.md §Who reads the guest's messages, ADR 0246). A guest may break
// into that program, so what holds it is the kernel's to keep and not the program's:
//
//   - its root directory holds the program and nothing else;
//   - it has a network, a PID and an IPC namespace of its own, which hold nothing;
//   - it runs as a user no other process runs as, without a capability;
//   - its cgroup limits its memory, shared memory it made too, and its threads, and that of all these
//     processes the memory they have together;
//   - the kernel ends it before others where the node has no memory left;
//   - it ends when mica-node does;
//   - its system calls are the few a program needs that only reads, writes and maps what it was
//     handed. The program asks for this one itself, by Enter, before it reads anything.
package confine

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// connFD is the descriptor the process has its connection to mica-node as.
const connFD = 3

// stderrTime is how long a process that ended may keep its standard error open: one a guest broke into
// may have given it to somebody else.
const stderrTime = time.Second

// maxTasks bounds the threads of a process; a Go program of maxProcs has far fewer.
const maxTasks = 64

// maxProcs is the process's GOMAXPROCS. Setting it also keeps the Go runtime from reading the
// cgroup's files again and again, which the process may not open.
const maxProcs = 2

// ErrMemory is a process the kernel ended for its memory.
var ErrMemory = errors.New("the process was above its memory limit, or the processes together above theirs")

// oomScore has the kernel end a process before any other of the node that is not marked so too: it is
// started again, and what it has is no Pod's.
const oomScore = "1000"

// Config is what every process of a Starter has in common.
type Config struct {
	// Program is the statically linked program. The directory it is in becomes the process's root,
	// so it holds nothing else.
	Program string
	// Cgroup is the directory in the cgroup v2 hierarchy that holds a cgroup for each process. It is
	// the Starter's alone: New ends what runs there.
	Cgroup string
	// MemoryBytes is the most memory the processes have together.
	MemoryBytes uint64
	// Users are who the processes run as, each as another one.
	Users Users
}

// Starter starts confined processes.
type Starter struct {
	cfg    Config
	users  users
	starts chan func()
	done   chan struct{}
	close  sync.Once
}

// New checks the configuration, makes the cgroup and ends every process an earlier Starter left in
// it. Close it when no process is to be started any more; that ends those it started.
func New(cfg Config) (*Starter, error) {
	if err := cfg.Users.check(); err != nil {
		return nil, err
	}
	if err := checkRoot(cfg.Program); err != nil {
		return nil, err
	}
	if cfg.MemoryBytes == 0 {
		return nil, errors.New("the confined processes have a memory limit together")
	}
	if err := prepareCgroup(cfg.Cgroup, cfg.MemoryBytes); err != nil {
		return nil, err
	}
	s := &Starter{cfg: cfg, users: users{of: cfg.Users, taken: map[uint32]bool{}}, starts: make(chan func()), done: make(chan struct{})}
	go s.run()
	return s, nil
}

// run makes every process on one thread that ends only with the Starter or this program: the kernel
// ends a process when the thread that made it does (PR_SET_PDEATHSIG), not when the program does.
func (s *Starter) run() {
	// Not unlocked, so the thread ends with the goroutine.
	runtime.LockOSThread()
	if unix.Gettid() == unix.Getpid() {
		// The program's first thread ends only with the program, so another one does it. This one is
		// kept from it until then.
		go s.run()
		<-s.done
		runtime.UnlockOSThread()
		return
	}
	for {
		select {
		case start := <-s.starts:
			start()
		case <-s.done:
			return
		}
	}
}

// Close ends every process the Starter made. No Start may come after it.
func (s *Starter) Close() { s.close.Do(func() { close(s.done) }) }

// checkRoot checks that the program's directory can be the root of a process that may be broken
// into: nothing but the program is there, and only root can change either.
func checkRoot(program string) error {
	if !filepath.IsAbs(program) {
		return fmt.Errorf("the program %q is not an absolute path", program)
	}
	dir := filepath.Dir(program)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read the program's directory: %w", err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(program) || !entries[0].Type().IsRegular() {
		return fmt.Errorf("the directory %s is the root of a confined process and must hold the program %s and nothing else", dir, filepath.Base(program))
	}
	for _, path := range []string{dir, program} {
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Uid != 0 || info.Mode().Perm()&0o022 != 0 {
			return fmt.Errorf("%s must be root's, and nobody else may write it", path)
		}
	}
	return nil
}

// Process is a confined process that was started.
type Process struct {
	// Conn is the process's connection. It is non-blocking and the caller's to close.
	Conn *os.File

	cmd    *exec.Cmd
	cgroup string
	done   chan struct{}
	err    error
}

// Start starts a process with a memory limit. The name is its cgroup's, which no running process has.
func (s *Starter) Start(name string, memoryBytes uint64) (*Process, error) {
	if name == "" || name != filepath.Base(name) || name == "." || name == ".." {
		return nil, fmt.Errorf("%q names no cgroup", name)
	}
	if memoryBytes == 0 {
		return nil, errors.New("a confined process has a memory limit")
	}
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("make the connection to the process: %w", err)
	}
	ours, theirs := os.NewFile(uintptr(pair[0]), "device reader"), os.NewFile(uintptr(pair[1]), "mica-node")
	defer theirs.Close()
	user, err := s.users.take()
	if err != nil {
		ours.Close()
		return nil, err
	}
	p, err := s.start(name, memoryBytes, user, theirs)
	if err != nil {
		s.users.free(user)
		ours.Close()
		return nil, err
	}
	p.Conn = ours
	return p, nil
}

func (s *Starter) start(name string, memoryBytes uint64, user uint32, conn *os.File) (*Process, error) {
	p := &Process{cgroup: filepath.Join(s.cfg.Cgroup, name), done: make(chan struct{})}
	if err := makeCgroup(p.cgroup, memoryBytes); err != nil {
		return nil, err
	}
	cgroup, err := os.Open(p.cgroup)
	if err != nil {
		return nil, errors.Join(err, removeCgroup(p.cgroup))
	}
	defer cgroup.Close()

	said := &tail{}
	p.cmd = &exec.Cmd{
		Path: "/" + filepath.Base(s.cfg.Program),
		Args: []string{filepath.Base(s.cfg.Program)},
		// The Go runtime gives memory back before the limit is met.
		Env:        []string{"GOMAXPROCS=" + strconv.Itoa(maxProcs), "GOMEMLIMIT=" + strconv.FormatUint(memoryBytes/4*3, 10)},
		Dir:        "/",
		Stderr:     said,
		WaitDelay:  stderrTime,
		ExtraFiles: []*os.File{conn},
		SysProcAttr: &syscall.SysProcAttr{
			Chroot:      filepath.Dir(s.cfg.Program),
			Credential:  &syscall.Credential{Uid: user, Gid: user},
			Cloneflags:  syscall.CLONE_NEWNET | syscall.CLONE_NEWPID | syscall.CLONE_NEWIPC | syscall.CLONE_NEWUTS,
			Pdeathsig:   syscall.SIGKILL,
			Setsid:      true,
			UseCgroupFD: true,
			CgroupFD:    int(cgroup.Fd()),
		},
	}
	started := make(chan error, 1)
	select {
	case s.starts <- func() { started <- p.cmd.Start() }:
	case <-s.done:
		return nil, errors.Join(errors.New("no process is started any more"), removeCgroup(p.cgroup))
	}
	if err := <-started; err != nil {
		return nil, errors.Join(fmt.Errorf("start the confined process: %w", err), removeCgroup(p.cgroup))
	}
	// Before it is waited for, so the number is still its own. It was sent nothing yet.
	if err := os.WriteFile(filepath.Join("/proc", strconv.Itoa(p.PID()), "oom_score_adj"), []byte(oomScore), 0); err != nil {
		_ = p.cmd.Process.Kill()
		p.wait(said)
		return nil, errors.Join(fmt.Errorf("have the kernel end the confined process first: %w", err), p.err)
	}
	go func() {
		p.wait(said)
		s.users.free(user)
		close(p.done)
	}()
	return p, nil
}

func (p *Process) wait(said *tail) {
	err := p.cmd.Wait()
	if above(p.cgroup) {
		err = errors.Join(ErrMemory, err)
	}
	if text := said.String(); err != nil && text != "" {
		err = fmt.Errorf("%w; it said last: %q", err, text)
	}
	p.err = errors.Join(err, removeCgroup(p.cgroup))
}

// PID is the process's number on the host.
func (p *Process) PID() int { return p.cmd.Process.Pid }

// Done is closed once the process is gone.
func (p *Process) Done() <-chan struct{} { return p.done }

// Err says after Done how the process ended, nil for one that ended by itself without a failure.
func (p *Process) Err() error { return p.err }

// Kill ends the process and returns when it is gone.
func (p *Process) Kill() {
	// The one error is that it has ended.
	_ = p.cmd.Process.Kill()
	<-p.done
}

// tail keeps the end of what a process writes to its standard error, which may never stop.
type tail struct{ kept []byte }

const tailBytes = 2048

func (t *tail) Write(b []byte) (int, error) {
	t.kept = append(t.kept, b[max(0, len(b)-tailBytes):]...)
	t.kept = t.kept[max(0, len(t.kept)-tailBytes):]
	return len(b), nil
}

func (t *tail) String() string { return string(t.kept) }

// absent says whether err is of something that is not there.
func absent(err error) bool { return errors.Is(err, fs.ErrNotExist) }
