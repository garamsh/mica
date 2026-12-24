package supervisor

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// boottime returns the host's CLOCK_BOOTTIME in nanoseconds since boot.
func boottime() (int64, error) {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err != nil {
		return 0, fmt.Errorf("read CLOCK_BOOTTIME: %w", err)
	}
	return ts.Nano(), nil
}

// timer is the expiry as a timerfd on CLOCK_BOOTTIME, armed with an absolute
// time so that delivery delay cannot lengthen it (ADR 0003).
type timer struct {
	fd int
}

func newTimer() (*timer, error) {
	fd, err := unix.TimerfdCreate(unix.CLOCK_BOOTTIME, unix.TFD_CLOEXEC)
	if err != nil {
		return nil, fmt.Errorf("create the timerfd: %w", err)
	}
	return &timer{fd: fd}, nil
}

// arm sets the absolute expiry. An expiry already passed fires at once.
func (t *timer) arm(expiry int64) error {
	spec := unix.ItimerSpec{Value: unix.NsecToTimespec(expiry)}
	if err := unix.TimerfdSettime(t.fd, unix.TFD_TIMER_ABSTIME, &spec, nil); err != nil {
		return fmt.Errorf("arm the timerfd: %w", err)
	}
	return nil
}

// enforce makes the calling thread the one that counts: it locks the thread,
// gives it the real-time policy with reset-on-fork so that no process started
// from it inherits the policy, and then waits for the expiry and exits the
// process, which ends the namespace. It returns the outcome of its setup on
// ready and does not return afterwards.
func (t *timer) enforce(ready chan<- error) {
	runtime.LockOSThread()
	attr := unix.SchedAttr{
		Size:     uint32(unsafe.Sizeof(unix.SchedAttr{})),
		Policy:   unix.SCHED_FIFO,
		Flags:    unix.SCHED_FLAG_RESET_ON_FORK,
		Priority: 1,
	}
	if err := unix.SchedSetAttr(0, &attr, 0); err != nil {
		ready <- fmt.Errorf("set the real-time policy: %w", err)
		return
	}
	ready <- nil

	var buf [8]byte
	for {
		_, err := unix.Read(t.fd, buf[:])
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "micad-supervisor: read the timerfd: %v\n", err)
		}
		// The expiry. Exiting is the whole action: the kernel kills every
		// process of the namespace with its init.
		os.Exit(0)
	}
}

// lockMemory locks the supervisor's pages so that its path to exit reads
// nothing from a disk: what is resident is locked, what is touched later is
// locked then, and every mapping of a file, the program's code and data among
// them, is read in and locked whole. Anonymous memory nothing has touched is
// not populated, since the Go runtime maps tens of MiB it never touches, a
// 32 MiB entropy buffer of its FIPS module among them, which would all count
// against the Pod's memory limit. A stack or heap page first touched on the
// way to exit is still zero-filled then, which charges the cgroup and can
// wait on reclaim there.
func lockMemory() error {
	if err := unix.Mlockall(unix.MCL_CURRENT | unix.MCL_FUTURE | unix.MCL_ONFAULT); err != nil {
		return fmt.Errorf("lock the memory: %w", err)
	}
	maps, err := os.ReadFile("/proc/self/maps")
	if err != nil {
		return fmt.Errorf("read the mappings to lock: %w", err)
	}
	for line := range strings.SplitSeq(string(maps), "\n") {
		// address perms offset dev inode path
		f := strings.Fields(line)
		if len(f) < 6 || !strings.HasPrefix(f[1], "r") || !strings.HasPrefix(f[5], "/") {
			continue
		}
		var lo, hi uintptr
		if _, err := fmt.Sscanf(f[0], "%x-%x", &lo, &hi); err != nil {
			return fmt.Errorf("read the mapping %q: %w", f[0], err)
		}
		if _, _, errno := unix.Syscall(unix.SYS_MLOCK, lo, hi-lo, 0); errno != 0 {
			return fmt.Errorf("lock the mapping of %s: %w", f[5], errno)
		}
	}
	return nil
}
