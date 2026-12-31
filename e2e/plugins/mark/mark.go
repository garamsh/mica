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

// Last answers whether nothing comes after it.
func (h Heard) Last() bool { return h.Number == Count && h.From+h.Samples == Samples }

// Finder finds the marks in a sound.
type Finder struct {
	now Heard
}

// Take answers the marks that ended in the next piece of the sound. It fails for a sample that follows
// another than the one before it in its mark.
func (f *Finder) Take(piece []int16, at time.Duration) ([]Heard, error) {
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
		if place == 0 {
			end()
		}
		if f.now.Samples == 0 {
			f.now = Heard{Number: number, From: place, At: at}
		}
		if number != f.now.Number || place != f.now.From+f.now.Samples {
			return ended, fmt.Errorf("sample %d of mark %d follows sample %d of mark %d", place, number, f.now.From+f.now.Samples-1, f.now.Number)
		}
		f.now.Samples++
	}
	return ended, nil
}

// Now is the time on the clock of the machine that asks.
func Now() time.Duration {
	var at unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &at); err != nil {
		panic(err)
	}
	return time.Duration(at.Nano())
}
