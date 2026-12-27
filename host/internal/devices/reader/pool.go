package reader

import (
	"errors"
	"fmt"
	"os"
	"slices"

	"golang.org/x/sys/unix"
)

// pool is memory of slots a client maps and cannot write: sealed, so that from the moment it leaves
// this process nobody can resize it, map it to write or take a seal back. Only the map made here
// before the seals writes it.
type pool struct {
	id        uint64
	slotBytes uint64
	mem       []byte
	busy      []bool
	// waits says that the pool is to be given the newest picture once a slot is free.
	waits bool
}

// The largest pool, so that a number out of mica-node cannot overflow; the memory limit of the
// process is what bounds pools.
const (
	maxSlots     = 1 << 10
	maxSlotBytes = 1 << 30
)

// newPool makes a pool and answers its descriptor, which the caller closes once it was sent.
func newPool(id uint64, slots uint32, slotBytes uint64) (_ *pool, _ *os.File, err error) {
	if slots == 0 || slots > maxSlots || slotBytes == 0 || slotBytes > maxSlotBytes {
		return nil, nil, fmt.Errorf("a pool of %d slots of %d bytes", slots, slotBytes)
	}
	const flags = unix.MFD_CLOEXEC | unix.MFD_ALLOW_SEALING
	fd, err := unix.MemfdCreate("pool", flags|unix.MFD_NOEXEC_SEAL)
	if errors.Is(err, unix.EINVAL) { // Linux before 6.3.
		fd, err = unix.MemfdCreate("pool", flags)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("make a pool: %w", err)
	}
	file := os.NewFile(uintptr(fd), "pool")
	defer func() {
		if err != nil {
			_ = file.Close()
		}
	}()
	size := uint64(slots) * slotBytes
	if err := unix.Ftruncate(fd, int64(size)); err != nil {
		return nil, nil, fmt.Errorf("size a pool to %d bytes: %w", size, err)
	}
	mem, err := unix.Mmap(fd, 0, int(size), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return nil, nil, fmt.Errorf("map a pool of %d bytes: %w", size, err)
	}
	const seals = unix.F_SEAL_SHRINK | unix.F_SEAL_GROW | unix.F_SEAL_FUTURE_WRITE | unix.F_SEAL_SEAL
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_ADD_SEALS, seals); err != nil {
		return nil, nil, errors.Join(fmt.Errorf("seal a pool: %w", err), unix.Munmap(mem))
	}
	return &pool{id: id, slotBytes: slotBytes, mem: mem, busy: make([]bool, slots)}, file, nil
}

// free answers a slot no reader holds, or -1.
func (p *pool) free() int { return slices.Index(p.busy, false) }

func (p *pool) slot(i int) []byte {
	return p.mem[uint64(i)*p.slotBytes : uint64(i+1)*p.slotBytes]
}

// close lets the memory go; a client that mapped it keeps its own map.
func (p *pool) close() error { return unix.Munmap(p.mem) }
