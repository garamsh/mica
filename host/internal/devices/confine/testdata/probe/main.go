// Command probe stands in for a device reader a guest has broken into: it is told what to try over
// its connection, one word a line, and answers what came of it. When its name
// holds "nofilter" it skips Enter, for the controls.
package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/garamsh/mica/host/internal/devices/confine"
)

func main() {
	conn, err := connection()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	in := bufio.NewScanner(conn)
	for in.Scan() {
		word, arg, _ := strings.Cut(in.Text(), " ")
		if word == "deaf" {
			// The end of the connection does nothing to it. A select with no case would end it: the
			// Go runtime takes a program that waits for nothing as deadlocked.
			fmt.Fprintln(conn, "ok")
			for {
				time.Sleep(time.Second)
			}
		}
		try, ok := tries[word]
		if !ok {
			fmt.Fprintln(conn, "no such try")
			continue
		}
		fmt.Fprintln(conn, try(arg))
	}
	if err := in.Err(); err != nil {
		fmt.Fprintln(os.Stderr, "read from mica-node:", err)
		os.Exit(1)
	}
}

// mine is the descriptor of the connection.
var mine = 3

// connection makes one file of the descriptor: two would close it under each other.
func connection() (io.ReadWriter, error) {
	if strings.Contains(filepath.Base(os.Args[0]), "nofilter") {
		return os.NewFile(3, "mica-node"), nil
	}
	conn, err := confine.Enter()
	if err != nil {
		return nil, err
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return nil, err
	}
	return conn, raw.Control(func(fd uintptr) { mine = int(fd) })
}

func call(nr uintptr, args ...uintptr) string {
	var a [6]uintptr
	copy(a[:], args)
	n, _, errno := unix.Syscall6(nr, a[0], a[1], a[2], a[3], a[4], a[5])
	if errno != 0 {
		return errno.Error()
	}
	return fmt.Sprintf("ok %d", n)
}

func text(s string) uintptr {
	b, err := unix.BytePtrFromString(s)
	if err != nil {
		panic(err)
	}
	return uintptr(unsafe.Pointer(b))
}

const (
	page = 4096
	// most is the memory a try takes at most: four times the limit the tests give.
	most = 256 << 20
)

var tries = map[string]func(string) string{
	"nothing": func(string) string { return "ok" },
	// What the program is for: threads, timers, a collection, and a sealed pool.
	"work": func(string) string {
		var wg sync.WaitGroup
		for range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				runtime.LockOSThread()
				b := make([]byte, 1<<20)
				time.Sleep(5 * time.Millisecond)
				b[len(b)-1] = 1
			}()
		}
		wg.Wait()
		runtime.GC()
		fd, err := unix.MemfdCreate("pool", unix.MFD_ALLOW_SEALING|unix.MFD_CLOEXEC|unix.MFD_NOEXEC_SEAL)
		if err != nil {
			return err.Error()
		}
		defer unix.Close(fd)
		if err := unix.Ftruncate(fd, page); err != nil {
			return err.Error()
		}
		m, err := unix.Mmap(fd, 0, page, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
		if err != nil {
			return err.Error()
		}
		m[0] = 1
		if _, err := unix.FcntlInt(uintptr(fd), unix.F_ADD_SEALS, unix.F_SEAL_GROW|unix.F_SEAL_SHRINK|unix.F_SEAL_FUTURE_WRITE|unix.F_SEAL_SEAL); err != nil {
			return err.Error()
		}
		if err := unix.Munmap(m); err != nil {
			return err.Error()
		}
		return "ok"
	},
	"who": func(string) string {
		caps := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
		var data [2]unix.CapUserData
		if err := unix.Capget(&caps, &data[0]); err != nil {
			return err.Error()
		}
		groups, err := unix.Getgroups()
		return fmt.Sprintf("uid=%d gid=%d groups=%d caps=%x,%x pid=%d %v", unix.Getuid(), unix.Getgid(), len(groups),
			data[0].Permitted|data[0].Effective|data[0].Inheritable, data[1].Permitted|data[1].Effective|data[1].Inheritable, unix.Getpid(), err)
	},
	"list": func(dir string) string {
		entries, err := os.ReadDir(dir)
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return fmt.Sprintf("%s %v", strings.Join(names, ","), err)
	},
	"descriptors": func(string) string {
		var open []string
		for fd := range 1024 {
			var st unix.Stat_t
			if unix.Fstat(fd, &st) == nil {
				open = append(open, fmt.Sprintf("%d:%o", fd, st.Mode&unix.S_IFMT))
			}
		}
		return strings.Join(open, " ")
	},
	"tcp": func(addr string) string {
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			return err.Error()
		}
		defer unix.Close(fd)
		var port int
		if _, err := fmt.Sscan(addr, &port); err != nil {
			return err.Error()
		}
		if err := unix.Connect(fd, &unix.SockaddrInet4{Port: port, Addr: [4]byte{127, 0, 0, 1}}); err != nil {
			return err.Error()
		}
		return "ok"
	},
	"abstract": func(name string) string {
		fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			return err.Error()
		}
		defer unix.Close(fd)
		if err := unix.Connect(fd, &unix.SockaddrUnix{Name: "@" + name}); err != nil {
			return err.Error()
		}
		return "ok"
	},
	"kill": func(pid string) string {
		var n int
		if _, err := fmt.Sscan(pid, &n); err != nil {
			return err.Error()
		}
		return call(unix.SYS_KILL, uintptr(n), 0)
	},
	// memory is private memory, and pool shared memory no process maps any more. Each stops by itself
	// at most, so a limit that is missing fails the test and does not use up the host.
	"memory": func(string) string {
		b, err := unix.Mmap(-1, 0, most, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
		if err != nil {
			return err.Error()
		}
		for i := 0; i < len(b); i += page {
			b[i] = 1
		}
		if err := unix.Munmap(b); err != nil {
			return err.Error()
		}
		return "ok"
	},
	"pool": func(string) string {
		fd, err := unix.MemfdCreate("pool", unix.MFD_CLOEXEC)
		if err != nil {
			return err.Error()
		}
		defer unix.Close(fd)
		b := make([]byte, 1<<20)
		for range most / len(b) {
			if _, err := unix.Write(fd, b); err != nil {
				return err.Error()
			}
		}
		return "ok"
	},
	// giveaway sends the program's standard error to mica-node, where it stays open.
	"giveaway": func(string) string {
		if err := unix.Sendmsg(mine, []byte("ok\n"), unix.UnixRights(2), nil, 0); err != nil {
			return err.Error()
		}
		return "sent"
	},
	// flood sends descriptors nobody receives until the kernel refuses more.
	"flood": func(string) string {
		rights := unix.UnixRights(slices.Repeat([]int{2}, 250)...)
		for range 8 {
			if err := unix.Sendmsg(mine, []byte("x"), rights, nil, 0); err != nil {
				return strings.Repeat("x", 100) + err.Error()
			}
		}
		return "it takes any number"
	},
	"threads": func(string) string {
		for range 1000 {
			go func() {
				runtime.LockOSThread()
				select {}
			}()
		}
		time.Sleep(10 * time.Second)
		return "ok"
	},

	// Calls that must end the process under the filter. Without it each gives an answer.
	"open":  func(string) string { return call(unix.SYS_OPENAT, ^uintptr(99), text("/etc/passwd"), unix.O_RDONLY) },
	"inet":  func(string) string { return call(unix.SYS_SOCKET, unix.AF_INET, unix.SOCK_STREAM) },
	"vsock": func(string) string { return call(unix.SYS_SOCKET, unix.AF_VSOCK, unix.SOCK_STREAM) },
	"unix":  func(string) string { return call(unix.SYS_SOCKET, unix.AF_UNIX, unix.SOCK_STREAM) },
	"pair": func(string) string {
		var p [2]int32
		return call(unix.SYS_SOCKETPAIR, unix.AF_UNIX, unix.SOCK_STREAM, 0, uintptr(unsafe.Pointer(&p)))
	},
	"connect": func(string) string { return call(unix.SYS_CONNECT, 3, 0, 0) },
	"exec":    func(string) string { return call(unix.SYS_EXECVE, text("/none"), 0, 0) },
	"execfd":  func(string) string { return call(unix.SYS_EXECVEAT, ^uintptr(0), text(""), 0, 0, unix.AT_EMPTY_PATH) },
	"fork": func(string) string {
		return call(unix.SYS_CLONE, uintptr(unix.CLONE_PARENT_SETTID)|uintptr(unix.CLONE_SIGHAND))
	},
	"clone3":    func(string) string { return call(unix.SYS_CLONE3, 0, 0) },
	"unshare":   func(string) string { return call(unix.SYS_UNSHARE, 1) },
	"setns":     func(string) string { return call(unix.SYS_SETNS, ^uintptr(0), 0) },
	"mount":     func(string) string { return call(unix.SYS_MOUNT, text("x"), text("/"), text("x"), 0, 0) },
	"chroot":    func(string) string { return call(unix.SYS_CHROOT, text("/none")) },
	"setuid":    func(string) string { return call(unix.SYS_SETUID, 0) },
	"ptrace":    func(string) string { return call(unix.SYS_PTRACE, unix.PTRACE_ATTACH, 1<<22) },
	"readother": func(string) string { return call(unix.SYS_PROCESS_VM_READV, 1<<22, 0, 0, 0, 0) },
	"pidfd":     func(string) string { return call(unix.SYS_PIDFD_OPEN, 1<<22, 0) },
	"signal":    func(string) string { return call(unix.SYS_KILL, 1<<22, 0) },
	"tgsignal":  func(string) string { return call(unix.SYS_TGKILL, 1<<22, 1<<22, 0) },
	"bpf":       func(string) string { return call(unix.SYS_BPF, 9999, 0, 0) },
	"uring":     func(string) string { return call(unix.SYS_IO_URING_SETUP, 0, 0) },
	"userfault": func(string) string { return call(unix.SYS_USERFAULTFD, 0xffff0000) },
	"keyring":   func(string) string { return call(unix.SYS_KEYCTL, 9999) },
	"ioctl":     func(string) string { return call(unix.SYS_IOCTL, 3, 0, 0) },
	"rlimit":    func(string) string { return call(unix.SYS_PRLIMIT64, 0, unix.RLIMIT_CORE, 0, 0) },
	"mapcode": func(string) string {
		return call(unix.SYS_MMAP, 0, page, unix.PROT_READ|unix.PROT_EXEC, unix.MAP_PRIVATE|unix.MAP_ANON, ^uintptr(0), 0)
	},
	"makecode": func(string) string {
		b, err := unix.Mmap(-1, 0, page, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
		if err != nil {
			return err.Error()
		}
		return call(unix.SYS_MPROTECT, uintptr(unsafe.Pointer(&b[0])), page, unix.PROT_READ|unix.PROT_EXEC)
	},
	// Memory its limit does not count. Without a reservation neither takes a page of the node's.
	"hugemap": func(string) string {
		return call(unix.SYS_MMAP, 0, 2<<20, unix.PROT_READ|unix.PROT_WRITE,
			unix.MAP_PRIVATE|unix.MAP_ANON|unix.MAP_HUGETLB|unix.MAP_NORESERVE, ^uintptr(0), 0)
	},
	"hugepool": func(string) string {
		return call(unix.SYS_MEMFD_CREATE, text("pool"), unix.MFD_CLOEXEC|unix.MFD_HUGETLB)
	},
	// Outlive mica-node, and be readable by others of the same user.
	"undeath":  func(string) string { return call(unix.SYS_PRCTL, unix.PR_SET_PDEATHSIG, 0) },
	"dumpable": func(string) string { return call(unix.SYS_PRCTL, unix.PR_SET_DUMPABLE, 1) },
	"owner":    func(string) string { return call(unix.SYS_FCNTL, 3, unix.F_SETOWN, 1) },
}
