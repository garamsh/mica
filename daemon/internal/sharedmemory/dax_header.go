package sharedmemory

import (
	"encoding/binary"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// The header by which Linux finds a device DAX namespace on a pmem device (struct nd_pfn_sb,
// drivers/nvdimm/pfn.h, version 1.4), which `ndctl create-namespace -m devdax -M mem -a 2M` has the
// kernel write. With it in place the guest's kernel makes /dev/daxN.0 with no tool in the guest.
const (
	daxHeaderAt   = 4096
	daxHeaderSize = 4096

	daxAlign      = 2 << 20
	daxModeRAM    = 1 // The kernel keeps its page structures in the guest's own memory.
	guestPageSize = 4096
	// pageStructSize is what the kernel reserves for each page's structure.
	pageStructSize = 64
)

// daxHeader is the header of a file of size bytes.
func daxHeader(size uint64) []byte {
	b := make([]byte, daxHeaderSize)
	copy(b, "NVDIMM_DAX_INFO")
	// A namespace has to have a UUID, and one for all serves: it names nothing outside its guest.
	copy(b[16:], "mica shared mem.")
	le := binary.LittleEndian
	le.PutUint16(b[52:], 1)
	le.PutUint16(b[54:], 4)
	le.PutUint64(b[56:], machine.SharedMemoryOffset)
	le.PutUint64(b[64:], (size-machine.SharedMemoryOffset)/guestPageSize)
	le.PutUint32(b[72:], daxModeRAM)
	le.PutUint32(b[84:], daxAlign)
	le.PutUint32(b[88:], guestPageSize)
	le.PutUint16(b[92:], pageStructSize)
	le.PutUint64(b[daxHeaderSize-8:], fletcher64(b))
	return b
}

// fletcher64 is the kernel's nd_fletcher64 over a header whose checksum is still zero.
func fletcher64(b []byte) uint64 {
	var lo uint32
	var hi uint64
	for ; len(b) >= 4; b = b[4:] {
		lo += binary.LittleEndian.Uint32(b)
		hi += uint64(lo)
	}
	return hi<<32 | uint64(lo)
}
