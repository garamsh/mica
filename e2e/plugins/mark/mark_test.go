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
			{1, 0, Samples, came(5)}, {Count, 0, Samples, came(5 + Samples + 3)}, {Count, 0, Samples, came(5 + 2*Samples + 3)},
		}, heard, "in pieces of %d", piece)
	}
}

func TestAMarkThatSilenceCutsIsHeardInPiecesAndOneThatMissesASampleIsWrong(t *testing.T) {
	var finder Finder
	heard, err := finder.Take(slices.Concat(Sound(7)[:10], []int16{0}, Sound(7)[10:], []int16{0}), 1)
	require.NoError(t, err)
	require.Equal(t, []Heard{{7, 0, 10, 1}, {7, 10, Samples - 10, 1}}, heard)
	_, err = finder.Take(slices.Delete(Sound(7), 3, 4), 2)
	require.ErrorContains(t, err, "sample 4 of mark 7 follows sample 2 of mark 7")
}
