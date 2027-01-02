package unixsocket_test

import (
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/host/internal/unixsocket"
)

// dir answers a directory whose path is short enough for the 107 bytes that a
// socket's may take.
func dir(t *testing.T) string {
	t.Helper()
	made, err := os.MkdirTemp("", "socket")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(made) })
	return made
}

func permissions(t *testing.T, path string) fs.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	return info.Mode().Perm()
}

func TestListen_GivesTheSocketAndItsDirectoryTheirPermissions(t *testing.T) {
	for mode, want := range map[fs.FileMode]fs.FileMode{0o600: 0o700, 0o660: 0o755, 0o666: 0o755} {
		path := filepath.Join(dir(t), "run", "a.sock")
		lis, err := unixsocket.Listen(path, mode)
		require.NoError(t, err)
		defer lis.Close()
		assert.Equal(t, mode, permissions(t, path))
		assert.Equal(t, want, permissions(t, filepath.Dir(path)), "the directory of %o", mode)
	}
}

func TestListen_TakesThePlaceOfASocketThatWasLeft(t *testing.T) {
	path := filepath.Join(dir(t), "a.sock")
	left, err := unixsocket.Listen(path, 0o600)
	require.NoError(t, err)
	left.(*net.UnixListener).SetUnlinkOnClose(false)
	require.NoError(t, left.Close())
	lis, err := unixsocket.Listen(path, 0o600)
	require.NoError(t, err)
	defer lis.Close()
	conn, err := net.Dial("unix", path)
	require.NoError(t, err)
	_ = conn.Close()
}

func TestListen_LeavesWhatIsNoSocketOfAnEarlierRun(t *testing.T) {
	path := filepath.Join(dir(t), "a.sock")
	require.NoError(t, os.MkdirAll(filepath.Join(path, "held"), 0o700))
	_, err := unixsocket.Listen(path, 0o600)
	require.ErrorContains(t, err, "remove the old socket")

	file := filepath.Join(dir(t), "a.sock")
	require.NoError(t, os.WriteFile(file, []byte("kept"), 0o600))
	_, err = unixsocket.Listen(file, 0o600)
	require.ErrorContains(t, err, "is no socket")
	held, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, "kept", string(held))
}
