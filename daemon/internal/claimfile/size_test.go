package claimfile

import (
	"testing"

	"github.com/stretchr/testify/assert"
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
