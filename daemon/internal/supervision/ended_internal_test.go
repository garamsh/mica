package supervision

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/daemon/internal/statedir"
)

// A supervisor whose VMM was gone after its start is reported with the end of
// its own log, which holds what its virtiofsd wrote, and the end of the VMM's.
func TestEndedTail_GivesTheEndOfTheSupervisorsAndTheVMMsLogs(t *testing.T) {
	dir := t.TempDir()
	run := statedir.Run(dir)
	require.NoError(t, os.Mkdir(run, 0o700))
	early := "an early line of the supervisor"
	require.NoError(t, os.WriteFile(statedir.SupervisorLog(dir),
		[]byte(early+"\n"+strings.Repeat("a line of the supervisor\n", 200)+"virtiofsd: Error entering sandbox\nvirtiofsd ended; ending the namespace\n"), 0o600))
	require.NoError(t, os.WriteFile(statedir.VMMLog(run), []byte("Error booting VM: the virtio-fs device\n"), 0o600))

	got := endedTail(context.Background(), dir, run)
	assert.Contains(t, got, "virtiofsd: Error entering sandbox\nvirtiofsd ended; ending the namespace\nthe VMM's log ends with:\nError booting VM: the virtio-fs device")
	assert.NotContains(t, got, early, "only the end of the supervisor's log")
}

// The VMM's log is in the run directory, which the VMM's user owns: a link put
// there in its place is not followed, and the control, the file itself, is read.
func TestEndedTail_DoesNotFollowALinkInPlaceOfTheVMMsLog(t *testing.T) {
	dir := t.TempDir()
	run := statedir.Run(dir)
	require.NoError(t, os.Mkdir(run, 0o700))
	secret := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.WriteFile(secret, []byte("a host file the VMM's user cannot read"), 0o600))
	require.NoError(t, os.Symlink(secret, statedir.VMMLog(run)))

	assert.NotContains(t, endedTail(context.Background(), dir, run), "a host file")

	require.NoError(t, os.Remove(statedir.VMMLog(run)))
	require.NoError(t, os.WriteFile(statedir.VMMLog(run), []byte("a host file's name in the VMM's own log"), 0o600))
	assert.Contains(t, endedTail(context.Background(), dir, run), "a host file's name in the VMM's own log", "the control: the log itself is read")
}
