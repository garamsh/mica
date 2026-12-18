package pageserver

import (
	"errors"
	"fmt"
	"net"
	"os"
)

// Main is the page server: it loads the memory from the chunk index, listens
// on socket for the VMM, takes its userfaultfd and regions, and answers their
// faults until the VMM's memory is gone. It is given the index, the directory
// that holds the chunks by digest and the socket, in that order. The socket
// appears at its name only once it is listening, so a VMM asked to load the
// snapshot after it appears finds it ready. It returns the exit code; every
// return while the VMM runs is a failure, since the guest's untouched pages
// would read as zeros without it.
func Main(args []string) int {
	fail := func(format string, a ...any) int {
		fmt.Fprintf(os.Stderr, "mvmd-supervisor: serve the guest's memory: "+format+"\n", a...)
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
	u, regions, err := Accept(l, mem.Size())
	// One VMM connects once: no later connection is taken.
	l.Close()
	_ = os.Remove(socket)
	if err != nil {
		return fail("%v", err)
	}
	defer u.Close()
	err = Serve(u, mem, regions)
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
