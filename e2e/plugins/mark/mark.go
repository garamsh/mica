// Package mark is a sound that is short enough to say when it was heard: each of its samples says which mark
// it is of and its place in it. The program e2e/plugins/sound and the test of the sound plugin know it.
package mark

import (
	"fmt"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// Samples is how many a mark has, 1.3 ms.
	Samples = 64
	// Count is how many marks there are, from 1.
	Count = 500
)

// Sound answers a mark. None of its samples is silence.
func Sound(number int) []int16 {
	samples := make([]int16, Samples)
	for i := range samples {
		samples[i] = int16(number*Samples + i)
	}
	return samples
}

// Heard is a mark that was heard, or a piece of one that silence cut.
type Heard struct {
	Number int
	// From is the place of its first sample in the mark, and Samples how many it has.
	From, Samples int
	// At is when the piece of sound with its first sample came.
	At time.Duration
}

// Missing answers how many samples of the marks from first to last were not heard. It fails for one that
// comes twice or before an earlier one.
func Missing(heard []Heard, first, last int) (int, error) {
	missing, next := 0, first*Samples
	for _, h := range heard {
		begins := h.Number*Samples + h.From
		if begins < next {
			return 0, fmt.Errorf("sample %d of mark %d comes after sample %d of mark %d", h.From, h.Number, (next-1)%Samples, (next-1)/Samples)
		}
		missing += begins - next
		next = begins + h.Samples
	}
	return missing + (last+1)*Samples - next, nil
}

// Finder finds the marks in a sound.
type Finder struct {
	now Heard
}

// Take answers the marks, and the pieces of them, that ended in the next piece of the sound.
func (f *Finder) Take(piece []int16, at time.Duration) []Heard {
	var ended []Heard
	end := func() {
		if f.now.Samples > 0 {
			ended = append(ended, f.now)
		}
		f.now = Heard{}
	}
	for _, s := range piece {
		if s == 0 {
			end()
			continue
		}
		number, place := int(s)/Samples, int(s)%Samples
		if number != f.now.Number || place != f.now.From+f.now.Samples {
			end()
		}
		if f.now.Samples == 0 {
			f.now = Heard{Number: number, From: place, At: at}
		}
		f.now.Samples++
	}
	return ended
}

// Now is the time on the clock of the machine that asks.
func Now() time.Duration {
	var at unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &at); err != nil {
		panic(err)
	}
	return time.Duration(at.Nano())
}
