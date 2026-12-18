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
