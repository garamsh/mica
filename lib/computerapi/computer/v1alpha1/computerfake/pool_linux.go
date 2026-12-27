package computerfake

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"

	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
)

const slotBytes = maxWidth * maxHeight * 4

// pool is memory of frame slots, sealed so that a client can neither resize nor write it.
type pool struct {
	id      uint64
	readers int
	file    *os.File
	mem     []byte
	busy    map[int]bool
	slots   int
}

func (c *Computer) newPool(readers int) (*pool, error) {
	slots := readers + 2
	fd, err := unix.MemfdCreate("frames", unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	if err != nil {
		return nil, fmt.Errorf("make the pool: %w", err)
	}
	writable := os.NewFile(uintptr(fd), "frames")
	defer writable.Close()
	if err := writable.Truncate(int64(slots) * slotBytes); err != nil {
		return nil, fmt.Errorf("size the pool: %w", err)
	}
	mem, err := unix.Mmap(fd, 0, slots*slotBytes, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return nil, fmt.Errorf("map the pool: %w", err)
	}
	seals, mode := unix.F_SEAL_SHRINK|unix.F_SEAL_GROW|unix.F_SEAL_FUTURE_WRITE|unix.F_SEAL_SEAL, os.O_RDONLY
	if c.faults[faultPoolIsWritable] {
		seals, mode = unix.F_SEAL_SHRINK|unix.F_SEAL_GROW, os.O_RDWR
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_ADD_SEALS, seals); err != nil {
		_ = unix.Munmap(mem)
		return nil, fmt.Errorf("seal the pool: %w", err)
	}
	file, err := os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", fd), mode, 0)
	if err != nil {
		_ = unix.Munmap(mem)
		return nil, fmt.Errorf("open the pool to read: %w", err)
	}
	return &pool{id: c.next(), readers: readers, file: file, mem: mem, busy: map[int]bool{}, slots: slots}, nil
}

// opened is the message that hands the pool over, with a descriptor of its own.
func (p *pool) opened(l *lease) mediaOut {
	out := mediaOut{msg: &computerv1alpha1.MediaMessage{Message: &computerv1alpha1.MediaMessage_PoolOpened{PoolOpened: &computerv1alpha1.PoolOpened{
		Pool: p.id, Lease: l.id, Slots: uint32(p.slots), SlotBytes: slotBytes,
	}}}}
	if fd, err := unix.FcntlInt(p.file.Fd(), unix.F_DUPFD_CLOEXEC, 0); err == nil {
		out.file = os.NewFile(uintptr(fd), "frames")
	}
	return out
}

// take writes pixels to a slot no reader holds and answers it, or -1.

func (p *pool) take(pixels []byte, held bool) int {
	free := -1
	for i := range p.slots {
		if !p.busy[i] {
			free = i
			break
		}
	}
	if free < 0 && held {
		free = 0
	}
	if free >= 0 {
		copy(p.mem[free*slotBytes:], pixels)
		p.busy[free] = true
	}
	return free
}

func (p *pool) unmap() {
	_ = unix.Munmap(p.mem)
	_ = p.file.Close()
}
