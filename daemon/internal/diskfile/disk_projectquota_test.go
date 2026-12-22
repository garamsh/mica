package diskfile_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/diskfile"
)

// features is the "Filesystem features" line dumpe2fs prints of the root disk.
func features(t *testing.T, path string) string {
	t.Helper()
	dumpe2fs, err := exec.LookPath("dumpe2fs")
	if err != nil {
		t.Skip("dumpe2fs is not installed")
	}
	out, err := exec.Command(dumpe2fs, "-h", path).CombinedOutput()
	require.NoError(t, err, "dumpe2fs output: %s", out)
	return string(out)
}

// A Pod-form Machine's root disk is formatted with project quotas, which its
// containers' writable layers are bounded by (ADR 0193); any other root disk
// is not.
func TestCreateRoot_ProjectQuotaIsForThePodFormOnly(t *testing.T) {
	dir := t.TempDir()
	d, err := diskfile.NewDisk(dir, mkfsPath)
	require.NoError(t, err)

	pod := owner("pod")
	pod.ProjectQuota = true
	podDisk, _, err := d.CreateRoot(context.Background(), pod, 64<<20)
	require.NoError(t, err)
	assert.Contains(t, features(t, filepath.Join(dir, string(podDisk))), "project", "the Pod-form root disk has project quotas")

	plain, _, err := d.CreateRoot(context.Background(), owner("plain"), 64<<20)
	require.NoError(t, err)
	assert.NotContains(t, features(t, filepath.Join(dir, string(plain))), "Project quota inode", "an image-form root disk has none")
}
