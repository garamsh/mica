package h264

import "hash/maphash"

// motion is how far away in the picture before a macroblock is found, in whole samples.
type motion struct{ x, y int }

const (
	// farthest is the most rows a level lets a macroblock be found away.
	farthest = 511 - block
	// strip is how wide the parts of rows are that are compared to find what was scrolled.
	strip = 128
	// scrolledRows is how many rows have to be found at one distance.
	scrolledRows = 16
)

// scrolled answers how far most of what changed moved up or down, or no motion.
func (e *Encoder) scrolled() motion {
	left, top, right, bottom := e.across, e.down, 0, 0
	for i, changed := range e.changed {
		if changed {
			x, y := i%e.across, i/e.across
			left, top, right, bottom = min(left, x), min(top, y), max(right, x+1), max(bottom, y+1)
		}
	}
	if (bottom-top)*block < 2*scrolledRows {
		return motion{}
	}
	stride := e.across * block
	seed := maphash.MakeSeed()
	votes, found := map[int]int{}, 0
	for x := left * block; x < right*block; x += strip {
		width := min(strip, right*block-x)
		// Rows that are found once: a blank one says nothing.
		at := map[uint64]int{}
		row := func(of []byte, y int) uint64 { return maphash.Bytes(seed, of[y*stride+x:y*stride+x+width]) }
		for y := top * block; y < bottom*block; y++ {
			h := row(e.before, y)
			if _, there := at[h]; there {
				at[h] = -1
			} else {
				at[h] = y
			}
		}
		for y := top * block; y < bottom*block; y++ {
			if was, there := at[row(e.source.y, y)]; there && was >= 0 {
				votes[was-y]++
			}
		}
	}
	var best motion
	for y, n := range votes {
		if y != 0 && y <= farthest && y >= -farthest && (n > found || n == found && y < best.y) {
			best, found = motion{y: y}, n
		}
	}
	if found < scrolledRows {
		return motion{}
	}
	return best
}

// difference answers how much a macroblock differs from another place, and gives up above most.
func difference(a, b []byte, stride, most int) int {
	sum := 0
	for range block {
		p, q := a[:block:block], b[:block:block]
		for i := range p {
			d := int(p[i]) - int(q[i])
			if d < 0 {
				d = -d
			}
			sum += d
		}
		if sum > most {
			return sum
		}
		if len(a) < stride || len(b) < stride {
			return sum
		}
		a, b = a[stride:], b[stride:]
	}
	return sum
}
