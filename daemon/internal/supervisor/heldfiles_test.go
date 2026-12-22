package supervisor

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// heldFilesHelper names the test process that stands for a supervisor passed
// one file: it keeps it open, starts a child as it starts a VMM, and ends.
const heldFilesHelper = "MICA_HELD_FILES_HELPER"

func TestMain_AHeldFileStaysOpenInWhatTheSupervisorStarted(t *testing.T) {
	if os.Getenv(heldFilesHelper) != "" {
		if err := keepOpen(1); err != nil {
			t.Fatal(err)
		}
		vmm := exec.Command("cat")
		vmm.Stdin = os.Stdin
		if err := vmm.Start(); err != nil {
			t.Fatal(err)
		}
		return // The supervisor ends before its VMM does.
	}
	path := filepath.Join(t.TempDir(), "lock")
	lock, err := os.Create(path)
	require.NoError(t, err)
	require.NoError(t, unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB))

	r, w, err := os.Pipe()
	require.NoError(t, err)
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), heldFilesHelper+"=1")
	cmd.Stdin, cmd.ExtraFiles = r, []*os.File{lock}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	require.NoError(t, r.Close())
	require.NoError(t, lock.Close())

	other, err := os.Open(path)
	require.NoError(t, err)
	defer other.Close()
	assert.ErrorIs(t, unix.Flock(int(other.Fd()), unix.LOCK_EX|unix.LOCK_NB), unix.EWOULDBLOCK, "the VMM has the file open")
	require.NoError(t, w.Close()) // The VMM ends at the end of its input.
	require.Eventually(t, func() bool {
		return !errors.Is(unix.Flock(int(other.Fd()), unix.LOCK_EX|unix.LOCK_NB), unix.EWOULDBLOCK)
	}, 10*time.Second, 10*time.Millisecond)
}
