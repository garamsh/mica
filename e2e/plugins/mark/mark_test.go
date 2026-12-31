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
		require.Equal(t, []Heard{
			{1, 0, Samples, came(5)}, {Count, 0, Samples, came(5 + Samples + 3)}, {Count, 0, Samples, came(5 + 2*Samples + 3)},
		}, heard, "in pieces of %d", piece)
	}
}

func TestWhatIsMissingIsCountedAndWhatComesTwiceIsAnError(t *testing.T) {
	seven, eight, silence := Sound(7), Sound(8), make([]int16, 1)
	for name, c := range map[string]struct {
		sound   []int16
		missing int
		wrong   string
	}{
		"all of it":              {slices.Concat(seven, silence, eight), 0, ""},
		"silence in a mark":      {slices.Concat(seven[:10], silence, seven[10:], eight), 0, ""},
		"a sample":               {slices.Concat(seven[:3], seven[4:], eight), 1, ""},
		"an end and a beginning": {slices.Concat(seven[:60], eight[2:]), 6, ""},
		"the first mark":         {eight, Samples, ""},
		"the last sample":        {slices.Concat(seven, eight[:Samples-1]), 1, ""},
		"everything":             {silence, 2 * Samples, ""},
		"a mark twice":           {slices.Concat(seven, seven, eight), 0, "sample 0 of mark 7 comes after sample 63 of mark 7"},
		"a sample twice":         {slices.Concat(seven[:9], seven[8:], eight), 0, "sample 8 of mark 7 comes after sample 8 of mark 7"},
		"an earlier mark":        {slices.Concat(eight, seven), 0, "sample 0 of mark 7 comes after sample 63 of mark 8"},
	} {
		t.Run(name, func(t *testing.T) {
			var finder Finder
			missing, err := Missing(finder.Take(append(c.sound, 0), 1), 7, 8)
			if c.wrong != "" {
				require.EqualError(t, err, c.wrong)
				return
			}
			require.NoError(t, err)
			require.Equal(t, c.missing, missing)
		})
	}
}
