package pageserver

import (
	"encoding/binary"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/garamsh/mvmd/daemon/internal/machine"
)

func TestDecode_ReadsAFaultAndARemoval(t *testing.T) {
	var m [uffdMsgSize]byte
	m[0] = uffdEventPagefault
	binary.NativeEndian.PutUint64(m[16:24], 0x7f0000001234)
	assert.Equal(t, Event{Kind: PageFault, Addr: 0x7f0000001234}, decode(m))

	m = [uffdMsgSize]byte{}
	m[0] = uffdEventRemove
	binary.NativeEndian.PutUint64(m[8:16], 0x1000)
	binary.NativeEndian.PutUint64(m[16:24], 0x3000)
	assert.Equal(t, Event{Kind: Remove, Addr: 0x1000, End: 0x3000}, decode(m))

	m[0] = 0x13 // UFFD_EVENT_FORK
	assert.Equal(t, Other, decode(m).Kind)
}

// handshake connects to the socket as the VMM does and sends the regions with
// the descriptors as one message.
func handshake(t *testing.T, socket string, regions string, fds ...int) {
	t.Helper()
	c, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: socket, Net: "unix"})
	require.NoError(t, err)
	defer c.Close()
	var oob []byte
	if len(fds) > 0 {
		oob = unix.UnixRights(fds...)
	}
	_, _, err = c.WriteMsgUnix([]byte(regions), oob, nil)
	require.NoError(t, err)
}

func TestAccept_TakesTheDescriptorAndTheRegions(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "memory.sock")
	l, err := listen(socket)
	require.NoError(t, err)
	defer l.Close()
	info, err := os.Stat(socket)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer r.Close()
	defer w.Close()
	go handshake(t, socket, `[{"base_host_virt_addr":65536,"size":4096,"offset":0,"page_size":4096,"page_size_kib":4096}]`, int(r.Fd()))
	u, regions, err := Accept(l, 4096)
	require.NoError(t, err)
	defer u.Close()
	assert.Equal(t, []Region{{Base: 65536, Size: 4096, PageSize: 4096}}, regions)
	assert.NotEqual(t, int(r.Fd()), u.fd, "the descriptor is the server's own copy")
}

func TestAccept_RefusesAHandshakeWithoutOneDescriptor(t *testing.T) {
	regions := `[{"base_host_virt_addr":65536,"size":4096,"offset":0,"page_size":4096}]`
	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer r.Close()
	defer w.Close()
	for name, fds := range map[string][]int{"none": nil, "two": {int(r.Fd()), int(w.Fd())}} {
		socket := filepath.Join(t.TempDir(), "memory.sock")
		l, err := listen(socket)
		require.NoError(t, err)
		go handshake(t, socket, regions, fds...)
		_, _, err = Accept(l, 4096)
		assert.Error(t, err, name)
		l.Close()
	}
}

// Next calls the OnIdle function when no message is queued, before it waits.
func TestUffd_NextCallsOnIdleBeforeItWaits(t *testing.T) {
	var p [2]int
	require.NoError(t, unix.Pipe2(p[:], unix.O_NONBLOCK|unix.O_CLOEXEC))
	defer unix.Close(p[1])
	u := &Uffd{fd: p[0]}
	defer u.Close()
	var m [uffdMsgSize]byte
	m[0] = uffdEventPagefault
	binary.NativeEndian.PutUint64(m[16:24], 0x5000)
	idle := 0
	u.OnIdle(func() {
		idle++
		_, err := unix.Write(p[1], m[:])
		require.NoError(t, err)
	})
	ev, err := u.Next()
	require.NoError(t, err)
	assert.Equal(t, Event{Kind: PageFault, Addr: 0x5000}, ev)
	assert.Equal(t, 1, idle)
}

func writeList(t *testing.T, path string, pages ...int64) {
	t.Helper()
	f, err := os.Create(path)
	require.NoError(t, err)
	require.NoError(t, WritePages(f, pages))
	require.NoError(t, f.Close())
}

// A list beside the socket is read for the server to fetch ahead; a damaged
// one, or one behind a link, is left; without one, the marker has the guest's
// first touches recorded in a fresh list, flushed when the recorder is.
func TestPagesBeside(t *testing.T) {
	dir := t.TempDir()
	pages, rec := pagesBeside(dir, 4*page)
	assert.Nil(t, pages)
	assert.Nil(t, rec, "neither a list nor a recording asked for")

	writeList(t, filepath.Join(dir, machine.PrefetchPages), 2*page, 0)
	require.NoError(t, os.WriteFile(filepath.Join(dir, machine.RecordPages), nil, 0o444))
	pages, rec = pagesBeside(dir, 4*page)
	assert.Equal(t, []int64{2 * page, 0}, pages)
	assert.Nil(t, rec, "a restore given a list records none")

	pages, _ = pagesBeside(dir, page)
	assert.Nil(t, pages, "a list past the memory file is not fetched")

	other := filepath.Join(t.TempDir(), "list")
	writeList(t, other, 0)
	require.NoError(t, os.Remove(filepath.Join(dir, machine.PrefetchPages)))
	require.NoError(t, os.Symlink(other, filepath.Join(dir, machine.PrefetchPages)))
	pages, rec = pagesBeside(dir, 4*page)
	assert.Nil(t, pages, "a list behind a link is not read")
	assert.Nil(t, rec)

	require.NoError(t, os.Remove(filepath.Join(dir, machine.PrefetchPages)))
	require.NoError(t, os.WriteFile(filepath.Join(dir, machine.TouchedPages), []byte("an earlier run's"), 0o600))
	pages, rec = pagesBeside(dir, 4*page)
	require.NotNil(t, rec)
	assert.Nil(t, pages)
	rec.add(page)
	rec.add(3 * page)
	rec.flush()
	f, err := os.Open(filepath.Join(dir, machine.TouchedPages))
	require.NoError(t, err)
	got, err := ReadPages(f, 4*page)
	f.Close()
	require.NoError(t, err)
	assert.Equal(t, []int64{page, 3 * page}, got, "a fresh list of the pages added")
	rec.close()
}
