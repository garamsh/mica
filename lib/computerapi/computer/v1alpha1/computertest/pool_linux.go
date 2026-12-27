package computertest

import (
	"fmt"
	"os"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func checkSealed(s *suite) {
	c, _ := s.holding(1)
	pool := c.pool(0)
	c.mu.Lock()
	file := c.media.pools[pool.GetPool()]
	c.mu.Unlock()
	info, err := file.Stat()
	require.NoError(s, err)
	assert.GreaterOrEqual(s, uint64(info.Size()), uint64(pool.GetSlots())*pool.GetSlotBytes())

	seals, err := unix.FcntlInt(file.Fd(), unix.F_GET_SEALS, 0)
	require.NoError(s, err)
	for name, seal := range map[string]int{"shrink": unix.F_SEAL_SHRINK, "grow": unix.F_SEAL_GROW, "seal": unix.F_SEAL_SEAL} {
		assert.NotZero(s, seals&seal, "the pool has no seal against %s", name)
	}
	// Neither the descriptor nor one opened from it writes.
	assert.Error(s, writable(file), "the pool can be mapped to be written")
	again, err := os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", file.Fd()), os.O_RDWR, 0)
	if err == nil {
		defer again.Close()
		assert.Error(s, writable(again), "the pool can be opened again and written")
	}
}

func writable(file *os.File) error {
	mem, err := unix.Mmap(int(file.Fd()), 0, os.Getpagesize(), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return err
	}
	return unix.Munmap(mem)
}
