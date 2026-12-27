package computer

import "time"

// How a driver, or the computer's process, that ends is started again (docs/architecture/device-driver.md
// §Restart).
const (
	firstWait = 250 * time.Millisecond
	mostWait  = 30 * time.Second
	// steady is how long one is up before its end counts as the first again.
	steady = time.Minute
	// mostEnds is the end in a row that is not answered with another start.
	mostEnds = 10
)

// retry counts the ends in a row.
type retry struct{ ends int }

// after answers how long to wait after one that was up for so long ended, and false when it is given
// up.
func (r *retry) after(up time.Duration) (time.Duration, bool) {
	if up >= steady {
		r.ends = 0
	}
	r.ends++
	if r.ends >= mostEnds {
		return 0, false
	}
	return min(firstWait<<(r.ends-1), mostWait), true
}
