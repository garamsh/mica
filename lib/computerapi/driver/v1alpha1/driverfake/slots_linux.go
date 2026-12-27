package driverfake

import (
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// daxPage is what a DAX device is mapped in whole pages of.
const daxPage = 2 << 20

// openSlots opens the memory frames are written to. A device takes no write and has to be mapped; a
// file, which a test has in place of one, is written, since a map of one that is cut short ends the
// program.
func openSlots(path string, size int) (slots, error) {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || info.Mode()&os.ModeDevice == 0 {
		return file, err
	}
	defer file.Close()
	mem, err := unix.Mmap(int(file.Fd()), 0, (size+daxPage-1)/daxPage*daxPage, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return nil, fmt.Errorf("map %s: %w", path, err)
	}
	return mapped(mem), nil
}

// mapped is memory of a device.
type mapped []byte

func (m mapped) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 || off > int64(len(m)) || len(p) > len(m)-int(off) {
		return 0, io.ErrShortWrite
	}
	return copy(m[off:], p), nil
}

func (m mapped) Close() error { return unix.Munmap(m) }
