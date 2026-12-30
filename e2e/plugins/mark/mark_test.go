package mark

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAMarkIsFoundWhereverTheSoundIsCut(t *testing.T) {
	sound := slices.Concat(make([]int16, 5), Sound(1), make([]int16, 3), Sound(Count), Sound(Count), make([]int16, 1))
	for piece := 1; piece <= len(sound); piece++ {
		var finder Finder
		var heard []Heard
		at := time.Duration(0)
		for part := range slices.Chunk(sound, piece) {
			ended, err := finder.Take(part, at)
			require.NoError(t, err)
			heard = append(heard, ended...)
			at++
		}
		came := func(first int) time.Duration { return time.Duration(first / piece) }
		require.Equal(t, []Heard{
			{1, Samples, came(5)}, {Count, Samples, came(5 + Samples + 3)}, {Count, Samples, came(5 + 2*Samples + 3)},
		}, heard, "in pieces of %d", piece)
	}
}

func TestAMarkWithoutItsEndIsHeardCutAndOneWithoutItsStartIsWrong(t *testing.T) {
	var finder Finder
	heard, err := finder.Take(append(Sound(7)[:10], 0), 1)
	require.NoError(t, err)
	require.Equal(t, []Heard{{7, 10, 1}}, heard)
	_, err = finder.Take(Sound(7)[1:], 2)
	require.ErrorContains(t, err, "sample 1 of mark 7 follows 0 samples of mark 0")
	finder = Finder{}
	_, err = finder.Take(slices.Delete(Sound(7), 3, 4), 3)
	require.ErrorContains(t, err, "sample 4 of mark 7 follows 3 samples of mark 7")
}
