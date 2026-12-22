package pageserver

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// Main is the page server: it loads the memory from the chunk index, listens
// on socket for the VMM, takes its userfaultfd and regions, and answers their
// faults until the VMM's memory is gone. Beside the socket, a page list at
// machine.PrefetchPages has its pages resolved ahead of the guest as it runs;
// without one, machine.RecordPages there has it record the order the guest
// first touches its pages in a page list at machine.TouchedPages (ADR 0181). It is given the index, the directory
// that holds the chunks by digest and the socket, in that order. The socket
// appears at its name only once it is listening, so a VMM asked to load the
// snapshot after it appears finds it ready. It returns the exit code; every
// return while the VMM runs is a failure, since the guest's untouched pages
// would read as zeros without it.
func Main(args []string) int {
	fail := func(format string, a ...any) int {
		fmt.Fprintf(os.Stderr, "micad-supervisor: serve the guest's memory: "+format+"\n", a...)
		return 1
	}
	if len(args) != 3 {
		return fail("it is given the chunk index, the chunk directory and the socket")
	}
	index, chunks, socket := args[0], args[1], args[2]
	mem, err := LoadIndex(index, chunks)
	if err != nil {
		return fail("%v", err)
	}
	defer mem.Close()
	l, err := listen(socket)
	if err != nil {
		return fail("listen on %s: %v", socket, err)
	}
	// The list is read while the VMM loads the rest of its snapshot.
	pages, rec := pagesBeside(filepath.Dir(socket), mem.Size())
	u, regions, err := Accept(l, mem.Size())
	// One VMM connects once: no later connection is taken.
	l.Close()
	_ = os.Remove(socket)
	if err != nil {
		return fail("%v", err)
	}
	defer u.Close()
	srv := NewServer(u, mem, regions)
	if rec != nil {
		defer rec.close()
		srv.Record(rec.add)
		u.OnIdle(rec.flush)
	}
	if pages != nil {
		go func() {
			if err := srv.Prefetch(pages); err != nil {
				warn("stopped fetching the page list's pages ahead of the guest: %v", err)
			}
		}()
	}
	err = srv.Serve()
	if errors.Is(err, os.ErrClosed) {
		return 0
	}
	return fail("%v", err)
}

// listen makes the socket under a name of its own and renames it to path once
// it listens, readable and writable by its owner alone.
func listen(path string) (*net.UnixListener, error) {
	tmp := path + ".new"
	_ = os.Remove(tmp)
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: tmp, Net: "unix"})
	if err != nil {
		return nil, err
	}
	l.SetUnlinkOnClose(false)
	if err := os.Chmod(tmp, 0o600); err != nil {
		return nil, errors.Join(err, l.Close(), os.Remove(tmp))
	}
	if err := os.Rename(tmp, path); err != nil {
		return nil, errors.Join(err, l.Close(), os.Remove(tmp))
	}
	return l, nil
}

// warn writes what the page server goes on without: a page list it cannot
// read or write costs the restore its head start, never its guest.
func warn(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "micad-supervisor: serve the guest's memory: "+format+"\n", a...)
}

// pagesBeside reads the page list to fetch ahead from dir, or, when it holds
// none and asks for a recording, makes the recorder of the guest's first
// touches there. Neither is a failure of the restore when it cannot be had.
func pagesBeside(dir string, fileSize int64) ([]int64, *recorder) {
	f, err := OpenRegular(filepath.Join(dir, machine.PrefetchPages), unix.O_RDONLY, 0)
	switch {
	case err == nil:
		defer f.Close()
		pages, err := ReadPages(f, fileSize)
		if err != nil {
			warn("fetch no page ahead of the guest: %v", err)
			return nil, nil
		}
		return pages, nil
	case !errors.Is(err, os.ErrNotExist):
		warn("fetch no page ahead of the guest: %v", err)
		return nil, nil
	}
	if _, err := os.Lstat(filepath.Join(dir, machine.RecordPages)); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			warn("record no page the guest touches: %v", err)
		}
		return nil, nil
	}
	path := filepath.Join(dir, machine.TouchedPages)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		warn("record no page the guest touches: %v", err)
		return nil, nil
	}
	f, err = OpenRegular(path, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0o600)
	if err != nil {
		warn("record no page the guest touches: %v", err)
		return nil, nil
	}
	w, err := NewPageWriter(f)
	if err == nil {
		err = w.Flush()
	}
	if err != nil {
		warn("record no page the guest touches: %v", errors.Join(err, f.Close()))
		return nil, nil
	}
	return nil, &recorder{f: f, w: w}
}

// recorder writes the offsets the server records to a page list, flushed
// whenever no fault is queued, so a snapshot of the paused guest finds every
// page touched before it. It stops at its first failure, which it reports.
type recorder struct {
	f      *os.File
	w      *PageWriter
	failed bool
}

func (r *recorder) add(off int64) {
	if !r.failed {
		r.fail(r.w.Add(off))
	}
}

func (r *recorder) flush() {
	if !r.failed {
		r.fail(r.w.Flush())
	}
}

func (r *recorder) fail(err error) {
	if err != nil {
		r.failed = true
		warn("stopped recording the pages the guest touches: %v", err)
	}
}

func (r *recorder) close() {
	r.flush()
	if err := r.f.Close(); !r.failed {
		r.fail(err)
	}
}
