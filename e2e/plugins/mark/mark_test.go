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
			heard = append(heard, finder.Take(part, at)...)
			at++
		}
		came := func(first int) time.Duration { return time.Duration(first / piece) }
		for i := range heard {
			heard[i].Pause = 0
		}
		require.Equal(t, []Heard{
			{1, 0, Samples, came(5), 0}, {Count, 0, Samples, came(5 + Samples + 3), 0}, {Count, 0, Samples, came(5 + 2*Samples + 3), 0},
		}, heard, "in pieces of %d", piece)
	}
}

func TestWhatIsMissingIsAnErrorUnlessTheSoundStoodStill(t *testing.T) {
	seven, eight := Sound(7), Sound(8)
	silence := make([]int16, 1)
	for name, c := range map[string]struct {
		sound   []int16
		pause   time.Duration
		missing int
		wrong   string
	}{
		"all of it":                    {slices.Concat(seven, silence, eight), Still, 0, ""},
		"with silence in a mark":       {slices.Concat(seven[:10], silence, seven[10:], silence, eight), Still - 1, 0, ""},
		"one sample missing":           {slices.Concat(seven[:3], seven[4:], silence, eight), Still - 1, 1, "sample 4 of mark 7 comes where sample 3"},
		"one missing after a pause":    {slices.Concat(seven[:3], seven[4:], silence, eight), Still, 1, ""},
		"from one mark into the next":  {slices.Concat(seven[:60], eight[2:]), Still, 6, ""},
		"twice, and a pause before it": {slices.Concat(seven, seven, eight), Still, 0, "sample 0 of mark 7 comes where sample 0 of mark 8"},
		"no end":                       {slices.Concat(seven, silence, eight[:60]), Still, 0, "it ended 4 samples before the end of mark 8"},
	} {
		t.Run(name, func(t *testing.T) {
			// The pause comes after the first sample, so what follows the first piece knows of it.
			var finder Finder
			heard := slices.Concat(finder.Take(c.sound[:1], 1), finder.Take(append(slices.Clone(c.sound[1:]), 0), 1+c.pause))
			missing, err := Missing(heard, 7, 8)
			if c.wrong != "" {
				require.ErrorContains(t, err, c.wrong)
				return
			}
			require.NoError(t, err)
			require.Equal(t, c.missing, missing)
		})
	}
}
