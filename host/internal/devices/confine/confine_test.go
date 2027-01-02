package confine_test

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/garamsh/mica/host/internal/devices/confine"
	"github.com/garamsh/mica/host/internal/devices/confine/confinetest"
)

const (
	limit = 64 << 20
	// slow is more than a busy host takes; reached only when what is waited for never comes.
	slow = 30 * time.Second
)

// program puts the probe in a directory of its own. One named with nofilter asks for no filter of
// system calls, so what stops it is only what Start gave it.
func program(t *testing.T, name string) string { return confinetest.Program(t, "probe", name) }

func starter(t *testing.T, name string) *confine.Starter {
	t.Helper()
	s, err := confine.New(confine.Config{Program: program(t, name), Cgroup: confinetest.Cgroup(), MemoryBytes: confinetest.MemoryBytes, Users: confinetest.Users})
	require.NoError(t, err)
	t.Cleanup(s.Close)
	return s
}

// reader is a started probe.
type reader struct {
	*confine.Process
	t       *testing.T
	answers *bufio.Reader
}

func start(t *testing.T, s *confine.Starter, name string) *reader {
	t.Helper()
	p, err := s.Start(name, limit)
	require.NoError(t, err)
	t.Cleanup(func() { p.Kill(); _ = p.Conn.Close() })
	require.NoError(t, p.Conn.SetDeadline(time.Now().Add(slow)))
	return &reader{Process: p, t: t, answers: bufio.NewReader(p.Conn)}
}

// ask has the probe try something and gives its answer, or "" when the process ended instead.
func (r *reader) ask(try string) string {
	r.t.Helper()
	_, err := fmt.Fprintln(r.Conn, try)
	require.NoError(r.t, err)
	answer, err := r.answers.ReadString('\n')
	require.NotErrorIs(r.t, err, os.ErrDeadlineExceeded, "%s was not answered", try)
	return strings.TrimSpace(answer)
}

func (r *reader) ended() error {
	r.t.Helper()
	select {
	case <-r.Done():
		return r.Err()
	case <-time.After(slow):
		require.Fail(r.t, "the process did not end")
		return nil
	}
}

func gone(t *testing.T, pid int) {
	t.Helper()
	require.Eventually(t, func() bool { return syscall.Kill(pid, 0) == syscall.ESRCH }, slow, 10*time.Millisecond, "process %d goes on", pid)
}

func TestStart_AProgramWorksAndEndsWithItsConnection(t *testing.T) {
	r := start(t, starter(t, "probe"), "a")

	for range 3 {
		require.Equal(t, "ok", r.ask("work"))
	}
	require.NoError(t, r.Conn.Close())
	assert.NoError(t, r.ended())
	assert.NoDirExists(t, filepath.Join(confinetest.Cgroup(), "a"))
}

// TestStart_WithoutTheFilterAProgramStillReachesNothing is of what Start gives alone, for a program
// that never called Enter. The same program run plainly is the control.
func TestStart_WithoutTheFilterAProgramStillReachesNothing(t *testing.T) {
	confined := start(t, starter(t, "nofilter"), "a")
	plain := unconfined(t)

	tcp, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer tcp.Close()
	name := fmt.Sprintf("mica-confine-%d", os.Getpid())
	abstract, err := net.Listen("unix", "@"+name)
	require.NoError(t, err)
	defer abstract.Close()

	for _, try := range []string{
		fmt.Sprintf("tcp %d", tcp.Addr().(*net.TCPAddr).Port),
		"abstract " + name,
		fmt.Sprintf("kill %d", os.Getpid()),
	} {
		assert.True(t, strings.HasPrefix(plain.ask(try), "ok"), "the control cannot do %s", try)
		got := confined.ask(try)
		assert.NotEmpty(t, got)
		assert.False(t, strings.HasPrefix(got, "ok"), "%s: %s", try, got)
	}

	assert.Contains(t, plain.ask("list /"), "etc")
	assert.Equal(t, "nofilter <nil>", confined.ask("list /"))
	assert.Equal(t, fmt.Sprintf("uid=%d gid=%d groups=0 caps=0,0 pid=1 <nil>", readerUser, readerUser), confined.ask("who"))
}

// TestStart_WhatHoldsAProgramIsSeenFromTheHost reads what the kernel says of a process and of all its
// threads, which "work" makes many of.
func TestStart_WhatHoldsAProgramIsSeenFromTheHost(t *testing.T) {
	entered, plain := start(t, starter(t, "probe"), "entered"), unconfined(t)
	require.Equal(t, "ok", entered.ask("work"))
	require.NotEmpty(t, plain.ask("nothing"))
	of := func(pid int, path string) string { return filepath.Join("/proc", strconv.Itoa(pid), path) }

	for _, ns := range []string{"net", "pid", "ipc", "uts"} {
		tests, err := os.Readlink(of(os.Getpid(), "ns/"+ns))
		require.NoError(t, err)
		its, err := os.Readlink(of(entered.PID(), "ns/"+ns))
		require.NoError(t, err)
		assert.NotEqual(t, tests, its)
	}

	threads, err := filepath.Glob(of(entered.PID(), "task/*/status"))
	require.NoError(t, err)
	require.Greater(t, len(threads), 1)
	for _, path := range threads {
		status, err := os.ReadFile(path)
		if errors.Is(err, syscall.ESRCH) || errors.Is(err, os.ErrNotExist) {
			continue
		}
		require.NoError(t, err)
		assert.Contains(t, string(status), "\nSeccomp:\t2\n", "a thread has no filter")
		assert.Contains(t, string(status), "\nNoNewPrivs:\t1\n")
	}

	limits, err := os.ReadFile(of(entered.PID(), "limits"))
	require.NoError(t, err)
	assert.Regexp(t, `Max open files +256 +256 `, string(limits))

	score, err := os.ReadFile(of(entered.PID(), "oom_score_adj"))
	require.NoError(t, err)
	assert.Equal(t, "1000", strings.TrimSpace(string(score)), "it is the first the kernel ends when the node has no memory left")

	// The kernel gives the files of a process that may be dumped to its user, and of another to root.
	assert.NotEqual(t, uint32(readerUser), owner(t, of(entered.PID(), "environ")), "its user may read its memory")
	dumpable := start(t, starter(t, "nofilter"), "dumpable")
	require.Equal(t, "ok", dumpable.ask("nothing"))
	assert.Equal(t, uint32(readerUser), owner(t, of(dumpable.PID(), "environ")))

	for file, want := range map[string]int{"dumpable/memory.max": limit, "dumpable/memory.swap.max": 0, "memory.max": confinetest.MemoryBytes} {
		got, err := os.ReadFile(filepath.Join(confinetest.Cgroup(), file))
		require.NoError(t, err)
		assert.Equal(t, strconv.Itoa(want), strings.TrimSpace(string(got)), file)
	}
	for dir, want := range map[string]string{"": "20", "dumpable": "100"} {
		got, err := os.ReadFile(filepath.Join(confinetest.Cgroup(), dir, "cpu.weight"))
		require.NoError(t, err)
		assert.Equal(t, want, strings.TrimSpace(string(got)), "the readers have a small share together, and each as much as another")
	}
}

func owner(t *testing.T, path string) uint32 {
	t.Helper()
	var st syscall.Stat_t
	require.NoError(t, syscall.Stat(path, &st))
	return st.Uid
}

// unconfined runs the probe as the tests run, with nothing taken from it.
func unconfined(t *testing.T) *reader {
	t.Helper()
	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC|syscall.SOCK_NONBLOCK, 0)
	require.NoError(t, err)
	ours, theirs := os.NewFile(uintptr(pair[0]), "ours"), os.NewFile(uintptr(pair[1]), "theirs")
	cmd := exec.Command(program(t, "nofilter"))
	cmd.ExtraFiles = []*os.File{theirs}
	require.NoError(t, cmd.Start())
	require.NoError(t, theirs.Close())
	t.Cleanup(func() { _ = ours.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	require.NoError(t, ours.SetDeadline(time.Now().Add(slow)))
	return &reader{Process: &confine.Process{Conn: ours}, t: t, answers: bufio.NewReader(ours)}
}

func TestStart_AProgramHasItsConnectionAndNoOtherDescriptor(t *testing.T) {
	// One mica-node has open, such as a computer's or its credentials.
	secret, err := os.Open("/etc/passwd")
	require.NoError(t, err)
	defer secret.Close()

	got := strings.Fields(start(t, starter(t, "nofilter"), "a").ask("descriptors"))

	// /dev/null twice, the pipe of what it says last and the connection; the rest is the Go
	// runtime's own poller, of no file type.
	require.GreaterOrEqual(t, len(got), 4)
	assert.Equal(t, []string{"0:20000", "1:20000", "2:10000", "3:140000"}, got[:4])
	for _, fd := range got[4:] {
		assert.Regexp(t, `:0$`, fd)
	}
}

// TestEnter_ACallOutsideTheAllowedEndsTheProgram tries each call in a program that called Enter and
// in one that did not, which goes on with an answer, so what ends the first is the filter.
func TestEnter_ACallOutsideTheAllowedEndsTheProgram(t *testing.T) {
	tries := []string{
		"open", "inet", "vsock", "unix", "pair", "connect", "exec", "execfd", "fork", "clone3", "unshare", "setns",
		"mount", "chroot", "setuid", "ptrace", "readother", "pidfd", "signal", "tgsignal", "bpf", "uring",
		"userfault", "keyring", "ioctl", "rlimit", "mapcode", "makecode", "hugemap", "hugepool", "undeath", "dumpable", "owner",
	}
	if _, err := os.Stat("/lib64/ld-linux-x86-64.so.2"); err == nil {
		tries = append(tries, "x32")
		// A kernel built without the calls of 32-bit x86 ends every program that makes one.
		if start(t, starter(t, "nofilter"), "int80").ask("int80") != "" {
			tries = append(tries, "int80")
		} else {
			t.Log("this kernel has no system calls of 32-bit x86, so they are not tried")
		}
	}
	without := start(t, starter(t, "nofilter"), "control")
	for _, try := range tries {
		answer := without.ask(try)
		require.NotEmpty(t, answer, "%s ends a program without the filter too", try)
		require.NotEqual(t, "no such try", answer)
	}
	without.Kill()

	s := starter(t, "probe")
	for _, try := range tries {
		t.Run(try, func(t *testing.T) {
			r := start(t, s, try)
			require.Equal(t, "ok", r.ask("nothing"))
			assert.Empty(t, r.ask(try))
			assert.ErrorContains(t, r.ended(), syscall.SIGSYS.String())
		})
	}
}

func TestStart_AProgramAboveItsLimitEndsAloneAndSaysSo(t *testing.T) {
	s := starter(t, "probe")
	other := start(t, s, "other")

	plain := unconfined(t)
	for _, try := range []string{"memory", "pool"} {
		require.Equal(t, "ok", plain.ask(try), "the control: it stops by itself above the limit")
		r := start(t, s, try)
		assert.Empty(t, r.ask(try))
		assert.ErrorIs(t, r.ended(), confine.ErrMemory, try)
	}
	r := start(t, s, "threads")
	assert.Empty(t, r.ask("threads"), "it made 1000 threads")
	err := r.ended()
	require.Error(t, err)
	assert.NotErrorIs(t, err, confine.ErrMemory)

	assert.Equal(t, "ok", other.ask("work"), "another computer's process was hit")
}

func TestStart_ProgramsAboveTheirLimitTogetherLoseTheLargest(t *testing.T) {
	s, err := confine.New(confine.Config{Program: program(t, "probe"), Cgroup: confinetest.Cgroup(), MemoryBytes: limit * 3 / 4, Users: confinetest.Users})
	require.NoError(t, err)
	t.Cleanup(s.Close)
	other := start(t, s, "other")
	require.Equal(t, "ok", other.ask("work"))
	p, err := s.Start("memory", 4*limit) // What it takes is below its own limit.
	require.NoError(t, err)
	t.Cleanup(func() { p.Kill(); _ = p.Conn.Close() })
	require.NoError(t, p.Conn.SetDeadline(time.Now().Add(slow)))
	r := &reader{Process: p, t: t, answers: bufio.NewReader(p.Conn)}
	assert.Empty(t, r.ask("memory"))
	assert.ErrorIs(t, r.ended(), confine.ErrMemory)
	assert.Equal(t, "ok", other.ask("work"), "another computer's process was hit")
}

func TestStart_AProgramThatIgnoresItsConnectionEndsWithMicaNode(t *testing.T) {
	holder := exec.Command(os.Args[0])
	holder.Env = append(os.Environ(), holderEnv+"="+program(t, "probe"))
	out, err := holder.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, holder.Start())
	var pid int
	line, _ := bufio.NewReader(out).ReadString('\n')
	_, err = fmt.Sscanf(line, "pid %d", &pid)
	require.NoError(t, err, line)
	require.NoError(t, syscall.Kill(pid, 0), "the reader is not there before")

	require.NoError(t, holder.Process.Kill())
	_ = holder.Wait()

	gone(t, pid)
}

func TestKillAndClose_EndAProgramThatIgnoresItsConnection(t *testing.T) {
	s := starter(t, "probe")
	killed, closed := start(t, s, "killed"), start(t, s, "closed")
	require.Equal(t, "ok", killed.ask("deaf"))
	require.Equal(t, "ok", closed.ask("deaf"))

	require.NoError(t, killed.Conn.Close())
	require.NoError(t, closed.Conn.Close())
	time.Sleep(200 * time.Millisecond)
	for _, r := range []*reader{killed, closed} {
		require.NoError(t, syscall.Kill(r.PID(), 0), "the control: it does not end with its connection")
	}

	killed.Kill()
	gone(t, killed.PID())
	s.Close()

	require.Error(t, closed.ended())
	_, err := s.Start("late", limit)
	assert.Error(t, err)
}

// A program a guest broke into may hand its standard error to mica-node, which keeps it open after the
// program's end.
func TestKill_ReturnsWhateverHoldsTheProgramsStandardError(t *testing.T) {
	s := starter(t, "probe")
	for _, end := range []struct {
		name string
		by   func(*reader)
	}{
		{"killed", func(r *reader) { go r.Kill() }},
		{"ended by itself", func(r *reader) { require.NoError(t, r.Conn.Close()) }},
	} {
		t.Run(end.name, func(t *testing.T) {
			r := start(t, s, "a")
			_, err := fmt.Fprintln(r.Conn, "giveaway")
			require.NoError(t, err)
			held := take(t, r.Conn)
			defer held.Close()

			end.by(r)
			// Not for long, since Kill is waited for.
			select {
			case <-r.Done():
			case <-time.After(5 * time.Second):
				_ = held.Close() // Else the test does not end either.
				require.Fail(t, "the end of the process is not seen while its standard error is open")
			}
			_, err = held.Stat()
			require.NoError(t, err, "the control: it is open")
			assert.NoDirExists(t, filepath.Join(confinetest.Cgroup(), "a"))
		})
	}
}

// take reads the descriptor that comes over the connection.
func take(t *testing.T, conn *os.File) *os.File {
	t.Helper()
	raw, err := conn.SyscallConn()
	require.NoError(t, err)
	oob := make([]byte, unix.CmsgSpace(4))
	var n int
	var rerr error
	require.NoError(t, raw.Read(func(fd uintptr) bool {
		_, n, _, _, rerr = unix.Recvmsg(int(fd), make([]byte, 3), oob, unix.MSG_CMSG_CLOEXEC)
		return !errors.Is(rerr, unix.EAGAIN)
	}))
	require.NoError(t, rerr)
	messages, err := unix.ParseSocketControlMessage(oob[:n])
	require.NoError(t, err)
	require.Len(t, messages, 1)
	fds, err := unix.ParseUnixRights(&messages[0])
	require.NoError(t, err)
	return os.NewFile(uintptr(fds[0]), "the program's standard error")
}

// The Go runtime puts a goroutine on any thread, and one of them, the program's first, does not end
// with it. Many rounds meet that one too.
func TestClose_EndsAProgramWhicheverThreadMadeIt(t *testing.T) {
	for range 60 {
		s := starter(t, "probe")
		r := start(t, s, "a")
		require.Equal(t, "ok", r.ask("deaf"))
		s.Close()
		require.Error(t, r.ended())
	}
}

func TestNew_EndsWhatAnEarlierOneLeft(t *testing.T) {
	left := start(t, starter(t, "probe"), "left")
	require.Equal(t, "ok", left.ask("deaf"))

	next := starter(t, "probe")

	require.Error(t, left.ended())
	assert.Equal(t, "ok", start(t, next, "left").ask("nothing"))
}

func TestNew_RefusesARootThatHoldsMoreOrThatOthersWrite(t *testing.T) {
	good := program(t, "probe")
	cfg := confine.Config{Program: good, Cgroup: confinetest.Cgroup(), MemoryBytes: confinetest.MemoryBytes, Users: confinetest.Users}
	s, err := confine.New(cfg)
	require.NoError(t, err)
	s.Close()

	noLimit := cfg
	noLimit.MemoryBytes = 0
	_, err = confine.New(noLimit)
	assert.ErrorContains(t, err, "a memory limit together")
	asRoot := cfg
	asRoot.Users.First = 0
	_, err = confine.New(asRoot)
	assert.ErrorContains(t, err, "root")
	for _, none := range []confine.Users{{First: 1}, {First: 1<<32 - 1, Count: 1}, {First: 2, Count: 1<<32 - 2}} {
		of := cfg
		of.Users = none
		_, err = confine.New(of)
		assert.ErrorContains(t, err, "none to run", "%+v", none)
	}

	require.NoError(t, os.Chmod(good, 0o777))
	_, err = confine.New(cfg)
	assert.ErrorContains(t, err, "nobody else may write")
	require.NoError(t, os.Chmod(good, 0o755))

	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(good), "zmore"), nil, 0o644))
	_, err = confine.New(cfg)
	assert.ErrorContains(t, err, "nothing else")
}

func TestNew_RefusesWhatIsNotItsCgroup(t *testing.T) {
	cfg := confine.Config{Program: program(t, "probe"), MemoryBytes: confinetest.MemoryBytes, Users: confinetest.Users}
	cfg.Cgroup = t.TempDir()
	_, err := confine.New(cfg)
	assert.ErrorContains(t, err, "no cgroup")
	cfg.Cgroup = "/sys/fs/cgroup"
	_, err = confine.New(cfg)
	assert.ErrorContains(t, err, "processes of its own")
}

// TestStart_WhatIsCountedForAUserStopsNoOtherProcess has one process send descriptors nobody receives
// until the kernel lets its user send no more.
func TestStart_WhatIsCountedForAUserStopsNoOtherProcess(t *testing.T) {
	s := starter(t, "probe")
	flooding, other := start(t, s, "flooding"), start(t, s, "other")
	_, err := fmt.Fprintln(flooding.Conn, "flood")
	require.NoError(t, err)
	// Its answer waits behind the descriptors, and to read those would take them off the count.
	require.Eventually(t, func() bool { return waiting(t, flooding.Conn) > 100 }, slow, 10*time.Millisecond)

	assert.Equal(t, "ok", other.ask("giveaway"))

	said, err := flooding.answers.ReadString('\n')
	require.NoError(t, err)
	assert.Contains(t, said, unix.ETOOMANYREFS.Error(), "the control: its own user may send no more")
}

// waiting is the number of bytes that can be read.
func waiting(t *testing.T, conn *os.File) int {
	t.Helper()
	raw, err := conn.SyscallConn()
	require.NoError(t, err)
	var n int
	require.NoError(t, raw.Control(func(fd uintptr) { n, err = unix.IoctlGetInt(int(fd), unix.TIOCINQ) }))
	require.NoError(t, err)
	return n
}

func TestStart_GivesEachProcessAUserOfItsOwn(t *testing.T) {
	s := starter(t, "probe")
	var running []*reader
	seen := map[uint32]bool{}
	for i := range int(confinetest.Users.Count) {
		r := start(t, s, strconv.Itoa(i))
		require.Equal(t, "ok", r.ask("nothing"))
		seen[userOf(t, r)] = true
		running = append(running, r)
	}
	assert.Len(t, seen, len(running))
	_, err := s.Start("more", limit)
	assert.ErrorContains(t, err, "has one that runs")

	third := userOf(t, running[2])
	running[2].Kill()
	assert.Equal(t, third, userOf(t, start(t, s, "again")))
}

func userOf(t *testing.T, r *reader) uint32 {
	t.Helper()
	status, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(r.PID()), "status"))
	require.NoError(t, err)
	_, after, _ := strings.Cut(string(status), "\nUid:")
	var user uint32
	_, err = fmt.Sscan(after, &user)
	require.NoError(t, err)
	return user
}

func TestEnter_RefusesToRunAsRoot(t *testing.T) {
	cmd := exec.Command(program(t, "probe"))
	out, err := cmd.CombinedOutput()
	assert.Error(t, err)
	assert.Contains(t, string(out), "does not run as root")
}

func TestStart_RefusesANameOutsideTheCgroupAndNoLimit(t *testing.T) {
	s := starter(t, "probe")
	for _, name := range []string{"", ".", "..", "../a", "a/b"} {
		_, err := s.Start(name, limit)
		assert.Error(t, err, name)
	}
	_, err := s.Start("a", 0)
	assert.Error(t, err)
}
