// Package supervision is the adapter behind fencing.Supervisors: it starts one
// micad-supervisor per Machine, passes it expiries, kills it through a pidfd,
// and finds the supervisors that outlived a micad through their sockets in the
// Machines' state directories (ADR 0003). It speaks the supervisor API over
// each supervisor's Unix socket.
package supervision

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/garamsh/mica/daemon/internal/fencing"
	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/runlink"
	"github.com/garamsh/mica/daemon/internal/statedir"
	"github.com/garamsh/mica/daemon/internal/supervisor"
	pb "github.com/garamsh/mica/daemon/internal/supervisorapi/v1alpha1"
	"github.com/garamsh/mica/daemon/internal/unixsock"
	"github.com/garamsh/mica/daemon/internal/vmconsole"
	"github.com/garamsh/mica/daemon/internal/vmmconfig"
)

const (
	// DefaultVMMCgroup is the parent of the VMMs' cgroups when Config names
	// none: a child of the cgroup v2 root, outside micad's own cgroup.
	DefaultVMMCgroup = "/sys/fs/cgroup/mica-vmm"
	// DefaultCgroupRoot is where the cgroup v2 hierarchy is mounted when Config
	// names no other.
	DefaultCgroupRoot = "/sys/fs/cgroup"

	rpcTimeout   = 5 * time.Second
	startTimeout = 10 * time.Second
	endTimeout   = 10 * time.Second
	// failedStartTimeout is endTimeout where a start failed, under the lock every
	// start takes.
	failedStartTimeout = time.Second
)

// Config places the supervisors.
type Config struct {
	// Binary is the absolute path of micad-supervisor.
	Binary string
	// Dir holds one state directory per Machine, named by its identifier; each
	// supervisor's socket is in its Machine's.
	Dir string
	// Cgroup, when set, is a cgroup v2 directory each supervisor is started
	// in, so that it is outside micad's cgroup and a service manager stopping
	// micad does not stop it (ADR 0003). Empty leaves it in micad's.
	Cgroup string
	// VMMCgroup is the cgroup v2 directory under which each VMM gets a cgroup
	// of its own, created before its supervisor starts and removed after the
	// VMM has ended (ADR 0015). It must be outside micad's cgroup. Beside it, in
	// directories of its name with a suffix, are the cgroups of the page servers
	// and of the Machines that are being ended (ADR 0226). Empty means
	// DefaultVMMCgroup.
	VMMCgroup string
	// CgroupRoot is the mount point of the cgroup v2 hierarchy, which the
	// cgroup a Machine was created with is a path below (runtime-api.md,
	// RA-161). Empty means DefaultCgroupRoot.
	CgroupRoot string
}

// Adapter is a fencing.Supervisors over micad-supervisor processes.
type Adapter struct {
	cfg Config

	// mu guards starting and orders the beginning of a Start against Live's
	// removal of what a Machine without a supervisor leaves.
	mu sync.Mutex
	// starting counts the Starts in progress by Machine. Until one returns, the
	// Machine's cgroup and socket are its own and no listing removes them.
	starting map[machine.MachineID]int
	// ending counts the Terminates in progress by Machine, whose supervisor's
	// end is theirs and is not reported.
	ending map[machine.MachineID]int
}

var _ fencing.Supervisors = (*Adapter)(nil)

// New returns an Adapter. The supervisors it starts need what ADR 0003 lists:
// CAP_SYS_ADMIN of micad for the PID namespace, and CAP_SYS_NICE and
// CAP_IPC_LOCK of the supervisor.
func New(cfg Config) (*Adapter, error) {
	switch {
	case !filepath.IsAbs(cfg.Binary):
		return nil, fmt.Errorf("supervisor binary %q is not an absolute path", cfg.Binary)
	case !filepath.IsAbs(cfg.Dir):
		return nil, fmt.Errorf("supervisor directory %q is not an absolute path", cfg.Dir)
	case cfg.Cgroup != "" && !filepath.IsAbs(cfg.Cgroup):
		return nil, fmt.Errorf("supervisor cgroup %q is not an absolute path", cfg.Cgroup)
	case cfg.VMMCgroup != "" && !filepath.IsAbs(cfg.VMMCgroup):
		return nil, fmt.Errorf("VMM cgroup %q is not an absolute path", cfg.VMMCgroup)
	case cfg.CgroupRoot != "" && (!filepath.IsAbs(cfg.CgroupRoot) || filepath.Clean(cfg.CgroupRoot) != cfg.CgroupRoot || cfg.CgroupRoot == "/"):
		return nil, fmt.Errorf("cgroup root %q is not a clean absolute path below /", cfg.CgroupRoot)
	}
	if err := supervisor.CheckHost(); err != nil {
		return nil, err
	}
	if cfg.VMMCgroup == "" {
		cfg.VMMCgroup = DefaultVMMCgroup
	}
	if cfg.CgroupRoot == "" {
		cfg.CgroupRoot = DefaultCgroupRoot
	}
	return &Adapter{cfg: cfg, starting: map[machine.MachineID]int{}, ending: map[machine.MachineID]int{}}, nil
}

// beginStart marks the Machine as starting and returns the function that ends
// the mark.
func (a *Adapter) beginStart(id machine.MachineID) (end func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.starting[id]++
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.starting[id]--; a.starting[id] == 0 {
			delete(a.starting, id)
		}
	}
}

// removeEnded removes the socket and the VMM cgroup of a Machine whose
// supervisor has ended. It probes again under the lock that orders it against
// beginStart, so a Machine whose start began or finished after the caller's
// probe is left as it is. A cgroup that is still busy is the error, and a later
// call removes it.
func (a *Adapter) removeEnded(id machine.MachineID, sock string) error {
	report, err := a.takeEnded(id, sock)
	report()
	return err
}

// takeEnded is removeEnded under the lock, where it waits for nothing, and
// returns what is left to do outside it: logging why the VMM ended.
func (a *Adapter) takeEnded(id machine.MachineID, sock string) (report func(), err error) {
	report = func() {}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.starting[id] > 0 {
		return report, nil
	}
	if _, err := peerPID(sock); !isAbsent(err) {
		return report, nil
	}
	// The socket's removal is the one report of an end: a later look finds
	// none. The supervisor a Terminate is ending is not reported.
	if os.Remove(sock) == nil && a.ending[id] == 0 {
		report = a.endReport(id)
	}
	return report, a.removeVMMCgroup(id)
}

// beginEnd marks the Machine as being terminated and returns the function that
// ends the mark.
func (a *Adapter) beginEnd(id machine.MachineID) (end func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ending[id]++
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.ending[id]--; a.ending[id] == 0 {
			delete(a.ending, id)
		}
	}
}

// machineDir returns the Machine's state directory. The identifier is the
// client's, so it is checked to name one directory directly under Dir.
func (a *Adapter) machineDir(id machine.MachineID) (string, error) {
	s := string(id)
	if s == "" || s == "." || s == ".." || strings.ContainsAny(s, "/\x00") {
		return "", fmt.Errorf("Machine identifier %q is not a directory name", s)
	}
	return filepath.Join(a.cfg.Dir, s), nil
}

// RunDir implements fencing.Supervisors. It is the one place the run
// directory is named: the lifecycle takes it from here, and Start refuses a
// description that names another.
func (a *Adapter) RunDir(id machine.MachineID) (string, error) {
	dir, err := a.machineDir(id)
	if err != nil {
		return "", err
	}
	return statedir.Run(dir), nil
}

// Start implements fencing.Supervisors. The caller holds the lock that every
// start, every renewal and the fencing expiry take, so a start that fails waits
// for what it began to end at most failedStartTimeout. The waits before that,
// for the supervisor's socket and its answers, have bounds of their own, and the
// lock is held for all of them.
func (a *Adapter) Start(ctx context.Context, id machine.MachineID, process machine.ProcessDescription, user machine.User, expiry fencing.BootTime) error {
	dir, err := a.machineDir(id)
	if err != nil {
		return err
	}
	// The description's run directory only has to agree: the path is this
	// adapter's, and nothing is created or handed to the VMM's user for any
	// other.
	runDir := statedir.Run(dir)
	if process.RunDir != runDir {
		return fmt.Errorf("the run directory %q is not the Machine's %q", process.RunDir, runDir)
	}
	for _, f := range process.RunFiles {
		if err := runlink.Check(f.Name, f.Path); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create the state directory: %w", err)
	}
	defer a.beginStart(id)()
	sock := statedir.SupervisorSocket(dir)
	switch _, err := peerPID(sock); {
	case err == nil:
		return fmt.Errorf("Machine %q already has a supervisor", id)
	case !isAbsent(err):
		return fmt.Errorf("check for a supervisor of %q: %w", id, err)
	}
	_ = os.Remove(sock)

	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return fmt.Errorf("create the run directory: %w", err)
	}
	if err := os.Chown(runDir, int(user.UID), int(user.GID)); err != nil {
		return fmt.Errorf("give the run directory to the Machine's user: %w", err)
	}
	// The sockets of an earlier VMM outlive it in the run directory, and
	// Firecracker refuses to bind a path that exists. No supervisor runs, so
	// nothing serves them; each is removed without being followed.
	for _, name := range []string{vmmconfig.APISocket, vmmconfig.VsockSocket} {
		if err := os.Remove(filepath.Join(runDir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("clear %q of an earlier run: %w", name, err)
		}
	}
	for _, f := range process.RunFiles {
		if err := runlink.Make(runDir, f.Name, f.Path); err != nil {
			return err
		}
	}
	// The cgroups are released on every path out that is not a start.
	started := false
	defer func() {
		if !started {
			_ = a.removeVMMCgroup(id)
		}
	}()
	cgroups, err := a.placeCgroups(id, dir, process.Cgroup, process.PageServer != nil)
	if err != nil {
		return err
	}

	logFile, err := os.OpenFile(statedir.SupervisorLog(dir), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("open the supervisor log: %w", err)
	}
	defer logFile.Close()

	// begin starts a supervisor, created inside the supervisors' cgroup so
	// that it is never in another.
	type child struct {
		cmd    *exec.Cmd
		exited chan struct{}
		err    error // set before exited closes
	}
	begin := func() (*child, error) {
		cmd := exec.Command(a.cfg.Binary,
			"--socket", sock,
			"--machine", string(id),
			fmt.Sprintf("--expiry-boottime-ns=%d", int64(expiry)))
		if n := len(process.HeldFiles); n > 0 {
			cmd.Args = append(cmd.Args, fmt.Sprintf("--held-files=%d", n))
			cmd.ExtraFiles = process.HeldFiles
		}
		cmd.Stdout, cmd.Stderr = logFile, logFile
		cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWPID, Setpgid: true}
		if cgroups.supervisor != "" {
			fd, err := os.Open(cgroups.supervisor)
			if err != nil {
				return nil, fmt.Errorf("open the supervisor cgroup: %w", err)
			}
			defer fd.Close()
			cmd.SysProcAttr.UseCgroupFD, cmd.SysProcAttr.CgroupFD = true, int(fd.Fd())
		}
		if err := cmd.Start(); err != nil {
			return nil, fmt.Errorf("start the supervisor: %w", err)
		}
		c := &child{cmd: cmd, exited: make(chan struct{})}
		go func() { c.err = cmd.Wait(); close(c.exited) }()
		return c, nil
	}
	c, err := begin()
	if err != nil {
		return err
	}
	retried := false

	deadline := time.After(startTimeout)
	for {
		if _, err := peerPID(sock); err == nil {
			break
		}
		select {
		case <-c.exited:
			var ee *exec.ExitError
			if cgroups.supervisor != "" && !retried && errors.As(c.err, &ee) && ee.Sys().(syscall.WaitStatus).Signal() == syscall.SIGKILL {
				// The kernel ends every process created into, or cloning
				// into another cgroup from, a cgroup that cgroup.kill was
				// written to (#745). The cgroup is made again if nothing is
				// in it; a supervisor killed again is reported as it ended.
				retried = true
				if err := recreateCgroup(cgroups.supervisor); err != nil {
					return fmt.Errorf("the supervisor was killed before it was ready, and its cgroup is not made again: %w", err)
				}
				if c, err = begin(); err != nil {
					return err
				}
				continue
			}
			return fmt.Errorf("the supervisor ended before it was ready (%s): %s", exitReason(c.err), logTail(dir))
		case <-deadline:
			_ = c.cmd.Process.Kill()
			return fmt.Errorf("the supervisor was not ready within %v: %s", startTimeout, logTail(dir))
		case <-ctx.Done():
			_ = c.cmd.Process.Kill()
			return ctx.Err()
		case <-time.After(2 * time.Millisecond):
		}
	}

	err = withClient(ctx, sock, func(ctx context.Context, c pb.SupervisorServiceClient) error {
		_, err := c.Start(ctx, &pb.StartRequest{
			Process:          toProcess(process),
			Uid:              user.UID,
			Gid:              user.GID,
			Tap:              process.Tap,
			GuestMemoryBytes: process.Guest.MemoryBytes,
			GuestVcpus:       process.Guest.VCPUs,
			RunDir:           runDir,
			RunDirInPath:     machine.InRunDir,
			Cgroup:           cgroups.vmm,
			HostDirectory:    toHostDirectory(process, runDir),
			PageServer:       toPageServer(process, runDir, cgroups.pageServer),
		})
		return err
	})
	if err == nil {
		// The pidfd to the VMM is taken at the start: a started process that
		// cannot be held is not a start.
		var h *attached
		if h, err = attach(ctx, sock); err == nil {
			if h.vmmFD < 0 {
				// The VMM, or the virtiofsd before it, ended at once, and its
				// supervisor with it: what they wrote says why.
				err = fmt.Errorf("the supervisor reported no VMM process after its start: %s", endedTail(ctx, dir, runDir))
			}
			h.close()
		}
	}
	if err != nil {
		if termErr := a.terminate(context.WithoutCancel(ctx), id, failedStartTimeout); termErr != nil {
			err = errors.Join(err, termErr)
		}
		return fmt.Errorf("start the process under its supervisor: %w", err)
	}
	started = true
	return nil
}

// SetExpiry implements fencing.Supervisors.
func (a *Adapter) SetExpiry(ctx context.Context, id machine.MachineID, expiry fencing.BootTime) error {
	dir, err := a.machineDir(id)
	if err != nil {
		return err
	}
	return withClient(ctx, statedir.SupervisorSocket(dir), func(ctx context.Context, c pb.SupervisorServiceClient) error {
		_, err := c.SetExpiry(ctx, &pb.SetExpiryRequest{ExpiryBoottimeNs: int64(expiry)})
		return err
	})
}

// leaveLimits is liftLimits for an end that goes on without it, only slower.
func (a *Adapter) leaveLimits(id machine.MachineID) {
	if err := a.liftLimits(id); err != nil {
		slog.Warn("a Machine that is ending stays under its CPU limit", "machine", id, "error", err)
	}
}

// Terminate implements fencing.Supervisors. It kills the supervisor through a
// pidfd taken from its socket and returns once the supervisor, its VMM and
// every process of its namespace have ended.
func (a *Adapter) Terminate(ctx context.Context, id machine.MachineID) error {
	return a.terminate(ctx, id, endTimeout)
}

// terminate is Terminate with all its waits together bounded by timeout, and by
// ctx's own end. A bound that has passed still kills, and looks once whether all
// has ended.
func (a *Adapter) terminate(ctx context.Context, id machine.MachineID, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	dir, err := a.machineDir(id)
	if err != nil {
		return err
	}
	sock := statedir.SupervisorSocket(dir)
	h, err := attach(ctx, sock)
	if isAbsent(err) {
		// A supervisor that ended by itself, which no listing has seen yet.
		_ = a.removeEnded(id, sock)
		// A supervisor whose VMM has not ended yet, killed before or by its
		// expiry, is absent too.
		a.leaveLimits(id)
		if err := waitCgroupsEmpty(ctx, a.cgroupsOf(id)); err != nil {
			return fmt.Errorf("wait for the processes of %q to end: %w", id, err)
		}
		_ = untilNotBusy(ctx, func() error { return a.removeEnded(id, sock) })
		return nil
	}
	if err != nil {
		return fmt.Errorf("reach the supervisor of %q: %w", id, err)
	}
	defer h.close()
	defer a.beginEnd(id)()
	if err := unix.PidfdSendSignal(h.supFD, unix.SIGKILL, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
		return fmt.Errorf("kill the supervisor of %q: %w", id, err)
	}
	a.leaveLimits(id)
	if err := waitReadable(ctx, h.supFD); err != nil {
		return fmt.Errorf("wait for the supervisor of %q to end: %w", id, err)
	}
	if h.vmmFD >= 0 {
		if err := waitReadable(ctx, h.vmmFD); err != nil {
			return fmt.Errorf("wait for the VMM of %q to end: %w", id, err)
		}
	}
	if err := waitNamespaceEmpty(ctx, h.ns); err != nil {
		return fmt.Errorf("wait for the namespace of %q to empty: %w", id, err)
	}
	_ = os.Remove(sock)
	_ = untilNotBusy(ctx, func() error { return a.removeVMMCgroup(id) })
	return nil
}

// RemoveState implements fencing.Supervisors. It removes the Machine's state
// directory: the run directory, the supervisor's log and sockets, and every hard
// link in them, which gives the linked files' inodes back. It takes the lock
// that orders it against beginStart, so a Machine whose start is in progress
// keeps its directory, and it refuses a Machine whose supervisor listens. The
// Machine's VMM cgroup goes first: one the kernel still holds keeps the
// directory, whose record names it, so that a cgroup below a Pod's does not
// outlive every record of it and hold up the Pod cgroup's removal.
func (a *Adapter) RemoveState(ctx context.Context, id machine.MachineID) error {
	dir, err := a.machineDir(id)
	if err != nil {
		return err
	}
	return untilNotBusy(ctx, func() error { return a.removeState(id, dir) })
}

// removeState is one attempt of RemoveState.
func (a *Adapter) removeState(id machine.MachineID, dir string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.starting[id] > 0 {
		return fmt.Errorf("remove the state directory %s: a start of %q is in progress", dir, id)
	}
	if _, err := peerPID(statedir.SupervisorSocket(dir)); !isAbsent(err) {
		if err == nil {
			err = errors.New("its supervisor is running")
		}
		return fmt.Errorf("remove the state directory %s: %w", dir, err)
	}
	if err := a.removeVMMCgroup(id); err != nil {
		return fmt.Errorf("remove the state directory %s: %w, since the Machine's VMM cgroup stays: %w", dir, machine.ErrNotAttempted, err)
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove the state directory %s: %w", dir, err)
	}
	return nil
}

// ListState implements fencing.Supervisors: the Machines whose state
// directories exist, whether or not a supervisor runs.
func (a *Adapter) ListState(context.Context) ([]machine.MachineID, error) {
	entries, err := os.ReadDir(a.cfg.Dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list the state directories: %w", err)
	}
	var out []machine.MachineID
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, machine.MachineID(e.Name()))
		}
	}
	return out, nil
}

// Live implements fencing.Supervisors. A socket nobody listens on belongs to a
// supervisor that has ended and is removed, unless a Start of its Machine is in
// progress, which owns them. A supervisor that listens and does
// not answer is listed with the earliest expiry, so that a caller that wants
// it to hold a given one passes it again.
func (a *Adapter) Live(ctx context.Context) ([]fencing.Supervisor, error) {
	entries, err := os.ReadDir(a.cfg.Dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list the state directories: %w", err)
	}
	var out []fencing.Supervisor
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		sock := statedir.SupervisorSocket(filepath.Join(a.cfg.Dir, e.Name()))
		if _, err := peerPID(sock); err != nil {
			if isAbsent(err) {
				_ = a.removeEnded(machine.MachineID(e.Name()), sock)
				continue
			}
			return nil, fmt.Errorf("reach the supervisor in %s: %w", e.Name(), err)
		}
		sv := fencing.Supervisor{Machine: machine.MachineID(e.Name())}
		_ = withClient(ctx, sock, func(ctx context.Context, c pb.SupervisorServiceClient) error {
			resp, err := c.Inspect(ctx, &pb.InspectRequest{})
			if err != nil {
				return err
			}
			if resp.GetMachineId() != "" {
				sv.Machine = machine.MachineID(resp.GetMachineId())
			}
			sv.Expiry = fencing.BootTime(resp.GetExpiryBoottimeNs())
			sv.APIVersion = resp.GetApiVersion()
			return nil
		})
		out = append(out, sv)
	}
	return out, nil
}

// Speaks reports whether this micad speaks the supervisor API a supervisor
// reports (ADR 0070): the version of its own release, and the earlier releases'
// that did not report one, which spoke v1alpha1 as every later release does.
func Speaks(apiVersion string) bool {
	return apiVersion == "" || apiVersion == supervisor.APIVersion
}

// IncompatibleError is what Incompatible returns for a supervisor this micad
// does not speak to.
type IncompatibleError struct {
	Machine    machine.MachineID
	APIVersion string
}

func (e *IncompatibleError) Error() string {
	return fmt.Sprintf("the supervisor of Machine %q speaks supervisor API %q, which this micad (%q) does not: nothing was changed; stop that Machine with the micad that started it, or wait for its fencing expiry, and start again", e.Machine, e.APIVersion, supervisor.APIVersion)
}

// Incompatible returns an *IncompatibleError for the first, by Machine
// identifier, of the supervisors that reports an API version this micad does not
// speak, or nil. It only reads.
func Incompatible(live []fencing.Supervisor) error {
	sorted := slices.SortedFunc(slices.Values(live), func(x, y fencing.Supervisor) int { return cmp.Compare(x.Machine, y.Machine) })
	for _, sv := range sorted {
		if !Speaks(sv.APIVersion) {
			return &IncompatibleError{Machine: sv.Machine, APIVersion: sv.APIVersion}
		}
	}
	return nil
}

// isAbsent reports that no process listens on the socket.
func isAbsent(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, fs.ErrNotExist)
}

// peerPID connects to the socket and returns the process id of its listener as
// the kernel reports it to this process.
func peerPID(sock string) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
	defer cancel()
	conn, err := unixsock.DialContext(ctx, sock)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	raw, err := conn.(*net.UnixConn).SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *unix.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if credErr != nil {
		return 0, credErr
	}
	return int(cred.Pid), nil
}

// withClient runs f against the supervisor on the socket, bounded by
// rpcTimeout.
func withClient(ctx context.Context, sock string, f func(context.Context, pb.SupervisorServiceClient) error) error {
	conn, err := grpc.NewClient("passthrough:///supervisor",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(dial context.Context, _ string) (net.Conn, error) {
			return unixsock.DialContext(dial, sock)
		}))
	if err != nil {
		return err
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	return f(ctx, pb.NewSupervisorServiceClient(conn))
}

func toProcess(p machine.ProcessDescription) *pb.Process {
	out := &pb.Process{
		Executable:          p.Executable,
		Args:                p.Args,
		ReadFiles:           p.ReadFiles,
		DeviceNodes:         p.DeviceNodes,
		TapByDescriptor:     p.TapByDescriptor,
		OverheadMemoryBytes: p.Overhead.MemoryBytes,
		OverheadTasks:       p.Overhead.Tasks,
		OverheadCpus:        p.Overhead.CPUs,
		ExecutableSha256:    p.ExecutableSHA256,
	}
	if p.EndOn.FD != 0 || len(p.EndOn.Match) > 0 {
		out.EndOn = &pb.EndOn{Fd: uint32(p.EndOn.FD), Match: p.EndOn.Match}
	}
	for _, f := range p.BootFiles {
		out.BootFiles = append(out.BootFiles, &pb.BlockDevice{Path: f.Host, InPath: f.In, ReadOnly: f.ReadOnly, Sha256: f.SHA256, FixedSize: f.FixedSize})
	}
	return out
}

// exitReason says how the supervisor ended, which its log does not when the
// kernel ended it: a signal names itself here and in no file.
func exitReason(err error) string {
	if err == nil {
		return "exit status 0"
	}
	return err.Error()
}

// logTail returns what the supervisor wrote to its log, for an error.
func logTail(dir string) string {
	return supervisorLogTail(dir, 512)
}

// supervisorLogTail is at most the last n bytes of the supervisor's log, which
// holds what a virtiofsd it started wrote, or the error reading it.
func supervisorLogTail(dir string, n int) string {
	raw, err := os.ReadFile(statedir.SupervisorLog(dir))
	if err != nil {
		return err.Error()
	}
	return tail(raw, n)
}

// endedTail is what a supervisor whose VMM was gone after its start, and the
// VMM, wrote: the end of the supervisor's log, which says how the VMM or the
// virtiofsd ended and holds what the virtiofsd wrote, and the end of the VMM's
// log, which holds the VMM's standard error. The VMM's log is opened as the
// console log is, since the run directory is the VMM user's.
func endedTail(ctx context.Context, dir, runDir string) string {
	var vmm string
	if log, err := vmconsole.OpenLog(ctx, runDir); err != nil {
		vmm = err.Error()
	} else {
		raw, err := io.ReadAll(log)
		_ = log.Close()
		vmm = tail(raw, 1024)
		if err != nil {
			vmm = err.Error()
		}
	}
	return fmt.Sprintf("the supervisor's log ends with:\n%s\nthe VMM's log ends with:\n%s", supervisorLogTail(dir, 1536), vmm)
}

// tail is at most the last n bytes of raw, without the space around them,
// starting at a character: a cut that falls inside one starts after it.
func tail(raw []byte, n int) string {
	s := strings.TrimSpace(strings.ToValidUTF8(string(raw), "?"))
	if len(s) > n {
		i := len(s) - n
		for i < len(s) && !utf8.RuneStart(s[i]) {
			i++
		}
		s = s[i:]
	}
	return s
}

// toPageServer is the page server of a process description as the supervisor
// is asked to start it, its socket a file in the run directory (ADR 0177) and
// its cgroup its own (ADR 0226); nil for a process with none.
func toPageServer(p machine.ProcessDescription, runDir, cgroup string) *pb.PageServer {
	if p.PageServer == nil {
		return nil
	}
	return &pb.PageServer{
		Index:  p.PageServer.Index,
		Chunks: p.PageServer.Chunks,
		Socket: filepath.Join(runDir, machine.PageServerSocket),

		Cgroup:      cgroup,
		MemoryBytes: p.PageServer.Limits.MemoryBytes,
		Tasks:       p.PageServer.Limits.Tasks,
		Cpus:        p.PageServer.Limits.CPUs,
	}
}

// toHostDirectory is the host directory of a process description as the
// supervisor is asked to serve it, its virtiofsd's socket a file in the run
// directory (ADR 0110); nil for a process with none.
func toHostDirectory(p machine.ProcessDescription, runDir string) *pb.HostDirectory {
	if p.HostDirectory == nil {
		return nil
	}
	return &pb.HostDirectory{
		Virtiofsd: p.Virtiofsd,
		Root:      p.HostDirectoryRoot,
		Path:      p.HostDirectory.Path,
		Uid:       p.HostDirectory.UID,
		Gid:       p.HostDirectory.GID,
		Socket:    filepath.Join(runDir, machine.HostDirectorySocket),
	}
}
