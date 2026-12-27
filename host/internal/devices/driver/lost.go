package driver

import (
	"math"
	"slices"

	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
)

// lost is what the events said that a stop left out, for those that come after it to say. A picture or a
// tree is not kept to be told late, since it would be taken to show the actions whose ends came
// meanwhile: the link asks for a new one. A state cannot be asked for, so the latest is kept.
type lost struct {
	after  []uint64
	before uint64
	state  *driverv1alpha1.DriverEvent
	// whole says that a whole picture or tree has to be asked for.
	whole bool
	// frames is how many pictures were left out, with those the driver did before them.
	frames uint64
}

// add takes in an event that is left out.
func (l *lost) add(e *driverv1alpha1.DriverEvent, before uint64) {
	l.after, l.before = l.names(e, before)
	switch {
	case e.GetFrame() != nil:
		l.whole, l.frames = true, plus(l.frames, plus(e.GetFrame().GetSkipped(), 1))
	case e.GetTree() != nil:
		l.whole = true
	default:
		l.state = e
	}
}

// into has an event that is told say what those before it did, and answers its before.
func (l *lost) into(e *driverv1alpha1.DriverEvent, before uint64) uint64 {
	e.After, before = l.names(e, before)
	l.after, l.before = nil, 0
	switch f := e.GetFrame(); {
	case f != nil && l.frames > 0:
		// What the driver says changed is since a picture nobody saw.
		f.Damage, f.Skipped = nil, plus(f.GetSkipped(), l.frames)
		l.frames = 0
	case f == nil && e.GetTree() == nil:
		l.state = nil
	}
	return before
}

// names answers the actions the events left out named and those of e, as one event names them.
func (l *lost) names(e *driverv1alpha1.DriverEvent, before uint64) ([]uint64, uint64) {
	before = max(before, l.before)
	if len(l.after) == 0 {
		return e.GetAfter(), before
	}
	all := slices.Concat(l.after, e.GetAfter())
	slices.Sort(all)
	if n := len(all) - maxNamed; n > 0 {
		all = slices.Clone(all[n:])
		before = max(before, all[0])
	}
	return all, before
}

func plus(a, b uint64) uint64 {
	if a > math.MaxUint64-b {
		return math.MaxUint64
	}
	return a + b
}
