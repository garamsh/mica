package confine

import (
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// maxFiles bounds the descriptors of the program.
const maxFiles = 256

// Enter gives up what the program needs for nothing but its start, and answers its connection to
// mica-node. A program calls it before it reads anything. After it a system call that is not among
// the allowed ends the program.
func Enter() (*net.UnixConn, error) {
	if os.Geteuid() == 0 {
		return nil, errors.New("this program reads what a hostile guest sends and does not run as root")
	}
	// No core file, which would hold a computer's screen, and no reading of its memory by its user's
	// other processes.
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		return nil, fmt.Errorf("refuse a core file: %w", err)
	}
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &unix.Rlimit{Cur: maxFiles, Max: maxFiles}); err != nil {
		return nil, fmt.Errorf("bound the descriptors: %w", err)
	}
	// Made before the filter, which allows no question about the descriptor's kind.
	file := os.NewFile(connFD, "mica-node")
	defer file.Close()
	made, err := net.FileConn(file)
	if err != nil {
		return nil, fmt.Errorf("take the connection to mica-node: %w", err)
	}
	conn, ok := made.(*net.UnixConn)
	if !ok {
		return nil, fmt.Errorf("the connection to mica-node is a %T and not a Unix socket", made)
	}
	if err := installFilter(); err != nil {
		return nil, err
	}
	return conn, nil
}

// The offsets in seccomp_data a filter reads (include/uapi/linux/seccomp.h).
const (
	offsetNR   = 0
	offsetArch = 4
	offsetArgs = 16
)

const (
	verdictAllow = 0x7fff0000 // SECCOMP_RET_ALLOW
	verdictKill  = 0x80000000 // SECCOMP_RET_KILL_PROCESS
)

// threadFlags are the flags the Go runtime makes a thread with; on x86-64 it adds CLONE_SETTLS.
const threadFlags = unix.CLONE_VM | unix.CLONE_FS | unix.CLONE_FILES | unix.CLONE_SIGHAND |
	unix.CLONE_SYSVSEM | unix.CLONE_THREAD

// allowed are the system calls the program may make with any argument: those of the Go runtime, and
// reading, writing and mapping what it has.
var allowed = []uint32{
	unix.SYS_READ, unix.SYS_WRITE, unix.SYS_PREAD64, unix.SYS_CLOSE,
	unix.SYS_RECVMSG, unix.SYS_SENDMSG,
	unix.SYS_EPOLL_CREATE1, unix.SYS_EPOLL_CTL, unix.SYS_EPOLL_PWAIT, unix.SYS_EVENTFD2,
	unix.SYS_MEMFD_CREATE, unix.SYS_FTRUNCATE,
	unix.SYS_MMAP, unix.SYS_MPROTECT, unix.SYS_MUNMAP, unix.SYS_MADVISE,
	unix.SYS_FUTEX, unix.SYS_SCHED_YIELD, unix.SYS_NANOSLEEP, unix.SYS_CLOCK_GETTIME,
	unix.SYS_RT_SIGACTION, unix.SYS_RT_SIGPROCMASK, unix.SYS_RT_SIGRETURN, unix.SYS_SIGALTSTACK,
	unix.SYS_RESTART_SYSCALL, unix.SYS_GETPID, unix.SYS_GETTID, unix.SYS_GETRANDOM,
	unix.SYS_EXIT, unix.SYS_EXIT_GROUP,
}

// forbidden are bits that no argument of an allowed call may have.
var forbidden = []struct{ nr, arg, bits uint32 }{
	// No memory becomes code.
	{unix.SYS_MMAP, 2, unix.PROT_EXEC},
	{unix.SYS_MPROTECT, 2, unix.PROT_EXEC},
	// A node's huge pages, which its VMs may run on, do not count against a cgroup's memory limit.
	{unix.SYS_MMAP, 3, unix.MAP_HUGETLB},
	{unix.SYS_MEMFD_CREATE, 1, unix.MFD_HUGETLB},
}

// restricted is a call that is allowed while one of its arguments is among some values.
type restricted struct {
	nr, arg uint32
	values  []uint32
}

func restrictions() []restricted {
	return []restricted{
		{nr: unix.SYS_CLONE, arg: 0, values: []uint32{threadFlags, threadFlags | unix.CLONE_SETTLS}},
		// The Go runtime signals its own threads.
		{nr: unix.SYS_TGKILL, arg: 0, values: []uint32{uint32(os.Getpid())}},
		// The Go runtime names its mappings; every other use would undo what holds the program.
		{nr: unix.SYS_PRCTL, arg: 0, values: []uint32{unix.PR_SET_VMA}},
		{nr: unix.SYS_FCNTL, arg: 1, values: []uint32{unix.F_GETFL, unix.F_SETFL, unix.F_SETFD, unix.F_ADD_SEALS, unix.F_GET_SEALS, unix.F_DUPFD_CLOEXEC}},
	}
}

// filter returns the classic BPF program that ends the process for every other call, and for one of
// another architecture. The x32 numbers of x86-64 are not among the allowed.
func filter() ([]unix.SockFilter, error) {
	var arch uint32
	switch runtime.GOARCH {
	case "amd64":
		arch = unix.AUDIT_ARCH_X86_64
	case "arm64":
		arch = unix.AUDIT_ARCH_AARCH64
	default:
		return nil, fmt.Errorf("the system calls of a device reader are not written for %s", runtime.GOARCH)
	}
	load := func(offset uint32) unix.SockFilter {
		return unix.SockFilter{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: offset}
	}
	// A test goes on with the next instruction when it holds, and skips some when it does not.
	test := func(op uint16, k uint32, skip int) unix.SockFilter {
		return unix.SockFilter{Code: unix.BPF_JMP | op | unix.BPF_K, K: k, Jf: uint8(skip)}
	}
	verdict := func(k uint32) unix.SockFilter { return unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: k} }

	prog := []unix.SockFilter{
		load(offsetArch),
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: arch, Jt: 1},
		verdict(verdictKill),
		load(offsetNR),
	}
	for _, f := range forbidden {
		prog = append(prog, test(unix.BPF_JEQ, f.nr, 4),
			load(offsetArgs+8*f.arg), test(unix.BPF_JSET, f.bits, 1), verdict(verdictKill), load(offsetNR))
	}
	for _, nr := range allowed {
		prog = append(prog, test(unix.BPF_JEQ, nr, 1), verdict(verdictAllow))
	}
	for _, r := range restrictions() {
		// The low half of the argument, on the little-endian machines above; the kernel reads none
		// of these arguments beyond it.
		body := []unix.SockFilter{load(offsetArgs + 8*r.arg)}
		for _, v := range r.values {
			body = append(body, test(unix.BPF_JEQ, v, 1), verdict(verdictAllow))
		}
		body = append(body, verdict(verdictKill))
		prog = append(append(prog, test(unix.BPF_JEQ, r.nr, len(body))), body...)
	}
	return append(prog, verdict(verdictKill)), nil
}

// installFilter installs the filter on every thread of the program.
func installFilter() error {
	prog, err := filter()
	if err != nil {
		return err
	}
	// no_new_privs is the thread's until the filter carries it to the others.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("set no_new_privs: %w", err)
	}
	const (
		setModeFilter = 1 // SECCOMP_SET_MODE_FILTER
		syncThreads   = 1 // SECCOMP_FILTER_FLAG_TSYNC
	)
	fprog := unix.SockFprog{Len: uint16(len(prog)), Filter: &prog[0]}
	thread, _, errno := unix.Syscall(unix.SYS_SECCOMP, setModeFilter, syncThreads, uintptr(unsafe.Pointer(&fprog)))
	if errno != 0 {
		return fmt.Errorf("install the filter of system calls: %w", errno)
	}
	if thread != 0 {
		return fmt.Errorf("install the filter of system calls: thread %d did not take it", thread)
	}
	return nil
}
