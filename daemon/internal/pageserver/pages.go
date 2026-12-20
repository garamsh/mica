package pageserver

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// A page list is the order in which a guest first touched the pages of its
// memory file (ADR 0181): the eight bytes of pagesMagic, then one offset into
// the memory file per page, each a little-endian uint64 that is a multiple of
// MinPage. The page server writes one while it records a restore and reads one
// to fetch its pages before the guest asks for them.
const pagesMagic = "mvmpgl01"

// MinPage is the smallest page a guest region has, which every offset of a
// page list is a multiple of.
const MinPage = 4 << 10

// MaxPages is the most offsets a page list holds: 1 GiB of 4 KiB pages. A
// recording stops there, and a longer list is refused.
const MaxPages = 1 << 18

// ReadPages reads a page list of a memory file of fileSize bytes. It refuses a
// list without the magic, with a partial offset, with more than MaxPages
// offsets, or with an offset that is not a multiple of MinPage or lies past
// the file.
func ReadPages(r io.Reader, fileSize int64) ([]int64, error) {
	raw, err := io.ReadAll(io.LimitReader(r, int64(len(pagesMagic))+8*MaxPages+1))
	if err != nil {
		return nil, fmt.Errorf("read the page list: %w", err)
	}
	if !bytes.HasPrefix(raw, []byte(pagesMagic)) {
		return nil, errors.New("the page list does not start with its magic")
	}
	raw = raw[len(pagesMagic):]
	switch {
	case len(raw) > 8*MaxPages:
		return nil, fmt.Errorf("the page list holds more than %d offsets", MaxPages)
	case len(raw)%8 != 0:
		return nil, fmt.Errorf("the page list ends inside an offset (%d bytes after its magic)", len(raw))
	}
	pages := make([]int64, 0, len(raw)/8)
	for i := 0; i < len(raw); i += 8 {
		off := binary.LittleEndian.Uint64(raw[i:])
		if off%MinPage != 0 || fileSize <= 0 || off >= uint64(fileSize) {
			return nil, fmt.Errorf("offset %d of the page list (%d) is not a page of the %d-byte memory file", i/8, off, fileSize)
		}
		pages = append(pages, int64(off))
	}
	return pages, nil
}

// WritePages writes pages as a page list.
func WritePages(w io.Writer, pages []int64) error {
	pw, err := NewPageWriter(w)
	if err != nil {
		return err
	}
	for _, off := range pages {
		if err := pw.Add(off); err != nil {
			return err
		}
	}
	return pw.Flush()
}

// PageWriter writes a page list an offset at a time, buffered until Flush.
type PageWriter struct {
	w *bufio.Writer
	n int
}

// NewPageWriter writes the list's magic to w and returns the writer of its
// offsets.
func NewPageWriter(w io.Writer) (*PageWriter, error) {
	bw := bufio.NewWriterSize(w, 64<<10)
	if _, err := bw.WriteString(pagesMagic); err != nil {
		return nil, err
	}
	return &PageWriter{w: bw}, nil
}

// Add appends off, a multiple of MinPage, and reports errFull once the list
// holds MaxPages offsets.
func (p *PageWriter) Add(off int64) error {
	switch {
	case off < 0 || off%MinPage != 0:
		return fmt.Errorf("the offset %d is not a page's", off)
	case p.n == MaxPages:
		return errFull
	}
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], uint64(off))
	if _, err := p.w.Write(b[:]); err != nil {
		return err
	}
	p.n++
	return nil
}

// Flush writes what Add buffered.
func (p *PageWriter) Flush() error { return p.w.Flush() }

// errFull is a page list that holds MaxPages offsets already.
var errFull = fmt.Errorf("the page list holds %d offsets", MaxPages)

// OpenRegular opens path with flags and mode without following a symbolic link
// at it, and refuses anything but a regular file. A page list lies in a run
// directory the VMM's user can write, so it is never opened through a link
// that user put there.
func OpenRegular(path string, flags int, mode uint32) (*os.File, error) {
	fd, err := unix.Open(path, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, mode)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a regular file", path)
	}
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
}
