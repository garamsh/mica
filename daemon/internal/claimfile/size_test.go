package claimfile

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestImageSize(t *testing.T) {
	const gib = 1 << 30
	for name, tt := range map[string]struct {
		capacity, space uint64
		want            int64
	}{
		"the claim is smaller than its filesystem": {10 * gib, 500 * gib, 10*gib - 160<<20},
		"the filesystem is smaller than the claim": {500 * gib, 10 * gib, 10*gib - 160<<20},
		"a small claim keeps 16 MiB back":          {gib / 4, gib, gib/4 - 16<<20},
		"no room":                                  {gib, 16 << 20, 0},
	} {
		t.Run(name, func(t *testing.T) { assert.Equal(t, tt.want, imageSize(tt.capacity, tt.space)) })
	}
}

// The space an image takes is its own to keep: without it a claim that is
// partly full would grow by too little or not at all.
func TestRoom_CountsWhatTheImageOccupies(t *testing.T) {
	const tib = 1 << 40
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer root.Close()
	empty, err := room(root, 1<<60, 0)
	require.NoError(t, err)
	// Other processes use the filesystem meanwhile, by less than half of it.
	full, err := room(root, 1<<60, tib)
	require.NoError(t, err)
	assert.Greater(t, full-empty, int64(tib/2))
}
