package pageserver

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The userfaultfd ABI (include/uapi/linux/userfaultfd.h).
const (
	uffdEventPagefault = 0x12
	uffdEventRemove    = 0x15
	// uffdMsgSize is sizeof(struct uffd_msg).
	uffdMsgSize = 32
	// uffdioCopy and uffdioZeropage are _IOWR(0xAA, 3, struct uffdio_copy) and
	// _IOWR(0xAA, 4, struct uffdio_zeropage).
	uffdioCopy     = 0xc028aa03
	uffdioZeropage = 0xc020aa04
)

type uffdioCopyArg struct {
	dst, src, len, mode uint64
	copied              int64
}

type uffdioZeropageArg struct {
	start, len, mode uint64
	zeropage         int64
}

// Accept takes the one connection the VMM makes to l and reads the userfaultfd
// it passes and the regions it sends with it. A connection that passes no
// descriptor, or more than one, is refused.
func Accept(l *net.UnixListener, fileSize int64) (*Uffd, []Region, error) {
	conn, err := l.AcceptUnix()
	if err != nil {
		return nil, nil, fmt.Errorf("accept the VMM's connection: %w", err)
	}
	defer conn.Close()
	var body []byte
	fd := -1
	buf, oob := make([]byte, 64<<10), make([]byte, unix.CmsgSpace(4*4))
	for !json.Valid(body) {
		n, oobn, _, _, err := conn.ReadMsgUnix(buf, oob)
		if err != nil {
			closeFD(fd)
			return nil, nil, fmt.Errorf("read the VMM's handshake: %w", err)
		}
		if n == 0 && oobn == 0 {
			closeFD(fd)
			return nil, nil, errors.New("the VMM closed the handshake before it sent its regions")
		}
		body = append(body, buf[:n]...)
		if oobn == 0 {
			continue
		}
		fds, err := rights(oob[:oobn])
		if err != nil || len(fds) != 1 || fd != -1 {
			for _, f := range fds {
				closeFD(f)
			}
			closeFD(fd)
			return nil, nil, fmt.Errorf("the VMM did not pass exactly one userfaultfd: %v", err)
		}
		fd = fds[0]
	}
	if fd == -1 {
		return nil, nil, errors.New("the VMM sent its regions without a userfaultfd")
	}
	regions, err := ParseRegions(body, fileSize)
	if err != nil {
		closeFD(fd)
		return nil, nil, err
	}
	// Next waits in poll, never in read, so it knows when no fault is queued.
	if err := unix.SetNonblock(fd, true); err != nil {
		closeFD(fd)
		return nil, nil, fmt.Errorf("make the userfaultfd non-blocking: %w", err)
	}
	return &Uffd{fd: fd}, regions, nil
}

func rights(oob []byte) ([]int, error) {
	msgs, err := unix.ParseSocketControlMessage(oob)
	if err != nil {
		return nil, err
	}
	var fds []int
	for _, m := range msgs {
		got, err := unix.ParseUnixRights(&m)
		if err != nil {
			return fds, err
		}
		fds = append(fds, got...)
	}
	return fds, nil
}

func closeFD(fd int) {
	if fd >= 0 {
		_ = unix.Close(fd)
	}
}

// Uffd is a userfaultfd the VMM registered its guest memory with.
type Uffd struct {
	fd   int
	msg  [uffdMsgSize]byte
	idle func()
}

// OnIdle has Next call fn each time it is about to wait because no fault is
// queued, on Next's goroutine.
func (u *Uffd) OnIdle(fn func()) { u.idle = fn }

// Close closes the descriptor.
func (u *Uffd) Close() error { return unix.Close(u.fd) }

// Next implements Faults. It waits for the descriptor to be readable, which
// Accept made non-blocking, calling the OnIdle function first. It returns
// os.ErrClosed once the VMM's memory is gone.
func (u *Uffd) Next() (Event, error) {
	for {
		n, err := unix.Read(u.fd, u.msg[:])
		switch {
		case errors.Is(err, unix.EAGAIN):
			if u.idle != nil {
				u.idle()
			}
			fds := []unix.PollFd{{Fd: int32(u.fd), Events: unix.POLLIN}}
			if _, err := unix.Poll(fds, -1); err != nil && !errors.Is(err, unix.EINTR) {
				return Event{}, fmt.Errorf("wait on the userfaultfd: %w", err)
			}
			continue
		case errors.Is(err, unix.EINTR):
			continue
		case err != nil:
			return Event{}, fmt.Errorf("read the userfaultfd: %w", err)
		case n == 0:
			return Event{}, os.ErrClosed
		case n != uffdMsgSize:
			return Event{}, fmt.Errorf("read %d bytes of a %d-byte userfaultfd message", n, uffdMsgSize)
		}
		return decode(u.msg), nil
	}
}

// decode reads a struct uffd_msg: the event in its first byte, then, from byte
// 8, the page fault's flags and address, or the removal's start and end.
func decode(m [uffdMsgSize]byte) Event {
	a, b := binary.NativeEndian.Uint64(m[8:16]), binary.NativeEndian.Uint64(m[16:24])
	switch m[0] {
	case uffdEventPagefault:
		return Event{Kind: PageFault, Addr: b}
	case uffdEventRemove:
		return Event{Kind: Remove, Addr: a, End: b}
	}
	return Event{Kind: Other}
}

// Copy implements Faults with UFFDIO_COPY, which wakes the faulting thread.
func (u *Uffd) Copy(dst uint64, src []byte) error {
	arg := uffdioCopyArg{dst: dst, src: uint64(uintptr(unsafe.Pointer(&src[0]))), len: uint64(len(src))}
	err := u.ioctl(uffdioCopy, unsafe.Pointer(&arg))
	// The kernel reads src through an address the collector does not see.
	runtime.KeepAlive(src)
	return err
}

// Zero implements Faults with UFFDIO_ZEROPAGE, or by copying zeros where the
// memory is of huge pages, which take no zero page (EINVAL).
func (u *Uffd) Zero(dst, length uint64) error {
	arg := uffdioZeropageArg{start: dst, len: length}
	err := u.ioctl(uffdioZeropage, unsafe.Pointer(&arg))
	if errors.Is(err, unix.EINVAL) {
		return u.Copy(dst, make([]byte, length))
	}
	return err
}

// ioctl makes the request, retrying on EAGAIN, which the kernel returns while
// the mapping changes, and taking EEXIST, a page already resolved, as done.
func (u *Uffd) ioctl(req uintptr, arg unsafe.Pointer) error {
	for {
		_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(u.fd), req, uintptr(arg))
		switch errno {
		case 0, unix.EEXIST:
			return nil
		case unix.EAGAIN, unix.EINTR:
			continue
		}
		return errno
	}
}
