package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The ioctls of /dev/userfaultfd and of the descriptor it makes
// (include/uapi/linux/userfaultfd.h).
const (
	userfaultfdNew       = 0xaa00
	uffdioAPI            = 0xc018aa3f
	uffdioRegister       = 0xc020aa00
	uffdAPI              = 0xaa
	registerModeMissing  = 1
	faultedBytes         = 64 << 20
	pageBytes            = 4096
	pageServerSocket     = "memory.sock"
	pageServerSocketWait = 10 * time.Second
)

// faults registers memory with a userfaultfd, hands it to the page server at
// the socket in dir as Firecracker does, and touches it page by page from inside
// a system call, so that each fault is the kernel's, as one KVM takes for a vCPU
// is. Beside it a thread uses all the CPU it gets. It returns only on a failure.
func faults(dir string) error {
	dev, err := unix.Open("/dev/userfaultfd", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open /dev/userfaultfd: %w", err)
	}
	uffd, err := unix.IoctlRetInt(dev, userfaultfdNew)
	if err != nil {
		return fmt.Errorf("make a userfaultfd: %w", err)
	}
	api := [3]uint64{uffdAPI}
	if err := ioctl(uffd, uffdioAPI, unsafe.Pointer(&api)); err != nil {
		return fmt.Errorf("UFFDIO_API: %w", err)
	}
	mem, err := unix.Mmap(-1, 0, faultedBytes, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS|unix.MAP_NORESERVE)
	if err != nil {
		return fmt.Errorf("map the memory: %w", err)
	}
	base := uint64(uintptr(unsafe.Pointer(&mem[0])))
	register := [4]uint64{base, faultedBytes, registerModeMissing}
	if err := ioctl(uffd, uffdioRegister, unsafe.Pointer(&register)); err != nil {
		return fmt.Errorf("UFFDIO_REGISTER: %w", err)
	}

	count, err := os.OpenFile(filepath.Join(dir, "faults"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if err := count.Truncate(8); err != nil {
		return err
	}
	shared, err := unix.Mmap(int(count.Fd()), 0, 8, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return fmt.Errorf("map the count: %w", err)
	}
	pages := (*atomic.Uint64)(unsafe.Pointer(&shared[0]))

	var c *net.UnixConn
	for end := time.Now().Add(pageServerSocketWait); ; time.Sleep(5 * time.Millisecond) {
		if c, err = net.DialUnix("unix", nil, &net.UnixAddr{Name: filepath.Join(dir, pageServerSocket), Net: "unix"}); err == nil {
			break
		}
		if time.Now().After(end) {
			return fmt.Errorf("reach the page server: %w", err)
		}
	}
	regions, err := json.Marshal([]map[string]uint64{{"base_host_virt_addr": base, "size": faultedBytes, "offset": 0, "page_size": pageBytes}})
	if err != nil {
		return err
	}
	if _, _, err := c.WriteMsgUnix(regions, unix.UnixRights(uffd), nil); err != nil {
		return fmt.Errorf("hand over the userfaultfd: %w", err)
	}

	zero, err := unix.Open("/dev/zero", unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open /dev/zero: %w", err)
	}
	go func() {
		runtime.LockOSThread()
		for spun := uint64(0); ; spun++ {
		}
	}()
	runtime.LockOSThread()
	for {
		for off := 0; off < len(mem); off += pageBytes {
			// Interrupted, or short where a fault was given up: the same page again.
			for n := 0; n != pageBytes; {
				if n, err = unix.Read(zero, mem[off:off+pageBytes]); err != nil && err != unix.EINTR && err != unix.EFAULT {
					return fmt.Errorf("read into the memory: %w", err)
				}
			}
			pages.Add(1)
		}
		if err := unix.Madvise(mem, unix.MADV_DONTNEED); err != nil {
			return fmt.Errorf("drop the memory: %w", err)
		}
	}
}

func ioctl(fd int, request uintptr, arg unsafe.Pointer) error {
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), request, uintptr(arg)); errno != 0 {
		return errno
	}
	return nil
}
