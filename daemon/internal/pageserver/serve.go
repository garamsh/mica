package pageserver

import (
	"encoding/json"
	"fmt"
	"math/bits"
)

// Region is a guest memory region as the VMM maps it: Size bytes at Base in the
// VMM's address space, backed by the memory file from Offset, in pages of
// PageSize bytes.
type Region struct {
	Base, Size, Offset, PageSize uint64
}

// ParseRegions reads the regions Firecracker sends with the userfaultfd (its
// GuestRegionUffdMapping in src/vmm/src/persist.rs at v1.17.0). Both page_size
// and the deprecated page_size_kib are in bytes there, whatever the second's
// name says; page_size_kib is read only when page_size is absent. A region is
// refused unless its page size is a power of
// two of at least 4 KiB that its base, size and offset are multiples of, and it
// ends inside a memory file of fileSize bytes.
func ParseRegions(raw []byte, fileSize int64) ([]Region, error) {
	var in []struct {
		Base        uint64 `json:"base_host_virt_addr"`
		Size        uint64 `json:"size"`
		Offset      uint64 `json:"offset"`
		PageSize    uint64 `json:"page_size"`
		PageSizeKiB uint64 `json:"page_size_kib"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, fmt.Errorf("read the guest regions: %w", err)
	}
	if len(in) == 0 {
		return nil, fmt.Errorf("the VMM sent no guest region")
	}
	out := make([]Region, 0, len(in))
	for i, r := range in {
		page := r.PageSize
		if page == 0 {
			page = r.PageSizeKiB
		}
		switch {
		case page < 4<<10 || bits.OnesCount64(page) != 1:
			return nil, fmt.Errorf("region %d has a page of %d bytes", i, page)
		case r.Size == 0 || r.Base%page != 0 || r.Size%page != 0 || r.Offset%page != 0:
			return nil, fmt.Errorf("region %d (%d bytes at %#x, offset %d) is not aligned to its %d-byte pages", i, r.Size, r.Base, r.Offset, page)
		case r.Base+r.Size < r.Base:
			return nil, fmt.Errorf("region %d wraps the address space", i)
		case fileSize < 0 || r.Offset > uint64(fileSize) || r.Size > uint64(fileSize)-r.Offset:
			return nil, fmt.Errorf("region %d (%d bytes from offset %d) ends past the memory file's %d bytes", i, r.Size, r.Offset, fileSize)
		}
		out = append(out, Region{Base: r.Base, Size: r.Size, Offset: r.Offset, PageSize: page})
	}
	return out, nil
}

// EventKind is what the kernel reports on the userfaultfd.
type EventKind int

const (
	// PageFault is a touch of an address whose page is not there yet.
	PageFault EventKind = iota + 1
	// Remove is a range the VMM gave back (a balloon's MADV_DONTNEED): a later
	// fault there is answered with zeros, not with the snapshot's bytes.
	Remove
	// Other is an event the server answers nothing to.
	Other
)

// Event is one message of the userfaultfd: a fault at Addr, or a removal of
// [Addr, End).
type Event struct {
	Kind      EventKind
	Addr, End uint64
}

// Faults is the kernel's side of a userfaultfd. Copy and Zero resolve a page;
// a page another fault already resolved is not an error.
type Faults interface {
	Next() (Event, error)
	Copy(dst uint64, src []byte) error
	Zero(dst, length uint64) error
}

// Serve answers the faults of the regions from mem until Next fails, and
// returns that error. A fault is answered with the whole page it falls in: the
// file's bytes there, or the zero page when the snapshot stored none or the VMM
// removed the range. A fault outside every region, or a page it cannot read,
// stops it, since the guest would otherwise wait on the page forever.
func Serve(f Faults, mem *Memory, regions []Region) error {
	var removed []Event
	bufs := map[uint64][]byte{}
	for {
		ev, err := f.Next()
		if err != nil {
			return err
		}
		switch ev.Kind {
		case Remove:
			removed = append(removed, ev)
			continue
		case PageFault:
		default:
			continue
		}
		r, ok := regionOf(regions, ev.Addr)
		if !ok {
			return fmt.Errorf("a fault at %#x: %w", ev.Addr, errNoRegion)
		}
		page := ev.Addr &^ (r.PageSize - 1)
		if wasRemoved(removed, page) {
			if err := f.Zero(page, r.PageSize); err != nil {
				return fmt.Errorf("map zeros at %#x: %w", page, err)
			}
			continue
		}
		buf, ok := bufs[r.PageSize]
		if !ok {
			buf = make([]byte, r.PageSize)
			bufs[r.PageSize] = buf
		}
		zero, err := mem.Page(int64(r.Offset+page-r.Base), buf)
		if err != nil {
			return fmt.Errorf("a fault at %#x: %w", ev.Addr, err)
		}
		if zero {
			err = f.Zero(page, r.PageSize)
		} else {
			err = f.Copy(page, buf)
		}
		if err != nil {
			return fmt.Errorf("resolve the page at %#x: %w", page, err)
		}
	}
}

func regionOf(regions []Region, addr uint64) (Region, bool) {
	for _, r := range regions {
		if addr >= r.Base && addr-r.Base < r.Size {
			return r, true
		}
	}
	return Region{}, false
}

func wasRemoved(removed []Event, page uint64) bool {
	for _, r := range removed {
		if page >= r.Addr && page < r.End {
			return true
		}
	}
	return false
}
