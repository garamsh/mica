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
	// Still is how long no sound comes for only where the sound server stood still, three times as long as
	// it takes for a piece.
	Still = 8 * time.Millisecond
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
	// Pause is the longest that no sound came for since the piece before it was heard.
	Pause time.Duration
}

// Last answers whether nothing comes after it.
func (h Heard) Last() bool { return h.Number == Count && h.From+h.Samples == Samples }

// Missing answers how many samples of the marks from first to last were not heard. A sound server that stood
// still drops some of what it was to pass on meanwhile, so it is an error only where none stood still: that,
// and a sample that comes twice or before an earlier one.
func Missing(heard []Heard, first, last int) (int, error) {
	missing, next := 0, first*Samples
	for _, h := range heard {
		begins := h.Number*Samples + h.From
		if begins < next || begins > next && h.Pause < Still {
			return missing, fmt.Errorf("sample %d of mark %d comes where sample %d of mark %d was to, with no pause above %v",
				h.From, h.Number, next%Samples, next/Samples, h.Pause)
		}
		missing += begins - next
		next = begins + h.Samples
	}
	if end := (last + 1) * Samples; next != end {
		return missing, fmt.Errorf("it ended %d samples before the end of mark %d", end-next, last)
	}
	return missing, nil
}

// Finder finds the marks in a sound.
type Finder struct {
	now   Heard
	at    time.Duration
	pause time.Duration
}

// Take answers the marks, and the pieces of them, that ended in the next piece of the sound.
func (f *Finder) Take(piece []int16, at time.Duration) []Heard {
	if f.at > 0 {
		f.pause = max(f.pause, at-f.at)
	}
	f.at = at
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
			f.now = Heard{Number: number, From: place, At: at, Pause: f.pause}
			f.pause = 0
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
