package pageserver

import (
	"encoding/json"
	"fmt"
	"math/bits"
	"sync"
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

// Server answers a restored guest's faults from its snapshot's memory, and
// can fetch pages ahead of the guest from a page list (ADR 0181) and record
// the order in which the guest first touches its pages.
type Server struct {
	f       Faults
	mem     *Memory
	regions []Region

	// mu guards removed, which Serve adds to and Prefetch reads.
	mu      sync.Mutex
	removed []Event

	// record is given the memory file's offset of each page the guest
	// touches, once, until MaxPages were given; nil records nothing.
	record  func(off int64)
	touched map[int64]struct{}
}

// NewServer returns the server of the regions' faults from mem.
func NewServer(f Faults, mem *Memory, regions []Region) *Server {
	return &Server{f: f, mem: mem, regions: regions}
}

// Record has Serve give rec the offset in the memory file of each page a
// fault first reaches, in the order the guest touches them, up to MaxPages
// pages. It is called before Serve.
func (s *Server) Record(rec func(off int64)) {
	s.record, s.touched = rec, map[int64]struct{}{}
}

// Serve answers the faults until Next fails, and returns that error. A fault
// is answered with the whole page it falls in: the file's bytes there, or the
// zero page when the snapshot stored none or the VMM removed the range. A
// fault outside every region, or a page it cannot read, stops it, since the
// guest would otherwise wait on the page forever.
func (s *Server) Serve() error {
	bufs := map[uint64][]byte{}
	for {
		ev, err := s.f.Next()
		if err != nil {
			return err
		}
		switch ev.Kind {
		case Remove:
			s.mu.Lock()
			s.removed = append(s.removed, ev)
			s.mu.Unlock()
			continue
		case PageFault:
		default:
			continue
		}
		r, ok := regionOf(s.regions, ev.Addr)
		if !ok {
			return fmt.Errorf("a fault at %#x: %w", ev.Addr, errNoRegion)
		}
		page := ev.Addr &^ (r.PageSize - 1)
		off := int64(r.Offset + page - r.Base)
		s.touch(off)
		if s.wasRemoved(page) {
			if err := s.f.Zero(page, r.PageSize); err != nil {
				return fmt.Errorf("map zeros at %#x: %w", page, err)
			}
			continue
		}
		if err := s.resolve(r, page, off, pageBuf(bufs, r.PageSize)); err != nil {
			return fmt.Errorf("a fault at %#x: %w", ev.Addr, err)
		}
	}
}

// Prefetch resolves the pages of a page list in its order, each with what a
// fault there would be answered with, so the guest finds them mapped instead
// of waiting on a fault. It runs beside Serve: a page Serve resolved first is
// resolved again as done, and a range the VMM removed is left to Serve. An
// offset no region maps is passed over, as a list outlives no layout it was
// not recorded for. It returns nil once the list is done, or the first page it
// could not read or resolve.
func (s *Server) Prefetch(pages []int64) error {
	bufs := map[uint64][]byte{}
	last := ^uint64(0)
	for _, off := range pages {
		r, ok := regionAt(s.regions, off)
		if !ok {
			continue
		}
		page := r.Base + (uint64(off)-r.Offset)&^(r.PageSize-1)
		if page == last || s.wasRemoved(page) {
			continue
		}
		last = page
		if err := s.resolve(r, page, int64(r.Offset+page-r.Base), pageBuf(bufs, r.PageSize)); err != nil {
			return err
		}
	}
	return nil
}

// resolve maps the page at page, whose bytes are at off in the memory file,
// with buf to read them into.
func (s *Server) resolve(r Region, page uint64, off int64, buf []byte) error {
	zero, err := s.mem.Page(off, buf)
	if err != nil {
		return err
	}
	if zero {
		err = s.f.Zero(page, r.PageSize)
	} else {
		err = s.f.Copy(page, buf)
	}
	if err != nil {
		return fmt.Errorf("resolve the page at %#x: %w", page, err)
	}
	return nil
}

// touch gives off to the recorder the first time a fault reaches it.
func (s *Server) touch(off int64) {
	if s.record == nil || len(s.touched) == MaxPages {
		return
	}
	if _, seen := s.touched[off]; seen {
		return
	}
	s.touched[off] = struct{}{}
	s.record(off)
}

func (s *Server) wasRemoved(page uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.removed {
		if page >= r.Addr && page < r.End {
			return true
		}
	}
	return false
}

func pageBuf(bufs map[uint64][]byte, size uint64) []byte {
	buf, ok := bufs[size]
	if !ok {
		buf = make([]byte, size)
		bufs[size] = buf
	}
	return buf
}

// regionAt is the region that maps the memory file's byte at off.
func regionAt(regions []Region, off int64) (Region, bool) {
	for _, r := range regions {
		if off >= 0 && uint64(off) >= r.Offset && uint64(off)-r.Offset < r.Size {
			return r, true
		}
	}
	return Region{}, false
}

func regionOf(regions []Region, addr uint64) (Region, bool) {
	for _, r := range regions {
		if addr >= r.Base && addr-r.Base < r.Size {
			return r, true
		}
	}
	return Region{}, false
}
