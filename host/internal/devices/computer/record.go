package computer

import (
	"slices"

	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
)

// maxDamage bounds the parts of a frame that changed.
const maxDamage = 256

// maxPictures bounds the pictures whose changes are remembered.
const maxPictures = 1024

// picture is what is remembered of one picture of the screen.
type picture struct {
	// damage is what changed since the one before it; empty means all of it may have.
	damage []*monitorv1alpha1.Rect
	// same says that no pixel did.
	same bool
	// skipped is how many the driver left out before it.
	skipped uint64
}

// record is the pictures the screen showed one after another, without a gap. The number of a picture
// is higher than every one before it on the computer.
type record struct {
	pictures []picture
	// last is the number of the last of them, size its size, and at when it was made, on the guest's
	// clock.
	last uint64
	size *monitorv1alpha1.Size
	at   uint64
}

// forget begins the record again, as when the screen is watched by nobody.
func (r *record) forget() { r.pictures, r.size = nil, nil }

// add notes a picture, with what the process found to differ from the one before it.
func (r *record) add(f *monitorv1alpha1.Frame, same bool, at uint64) {
	damage := f.GetDamage()
	if r.size.GetWidth() != f.GetSize().GetWidth() || r.size.GetHeight() != f.GetSize().GetHeight() {
		damage, same = nil, false
	}
	r.last++
	r.size, r.at = f.GetSize(), at
	r.pictures = append(r.pictures, picture{damage: damage, same: same, skipped: f.GetSkipped()})
	if n := len(r.pictures); n > maxPictures {
		r.pictures = slices.Delete(r.pictures, 0, n-maxPictures)
	}
}

// since answers the pictures after the one of that number, and false when they are not all known.
func (r *record) since(number uint64) ([]picture, bool) {
	first := r.last - uint64(len(r.pictures)) + 1
	if len(r.pictures) == 0 || number < first || number > r.last {
		return nil, false
	}
	return r.pictures[number-first+1:], true
}

// between answers what changed between the picture of that number and the last, empty for all of it, and
// how many pictures were left out between the two.
func (r *record) between(number uint64) (damage []*monitorv1alpha1.Rect, skipped uint64) {
	after, known := r.since(number)
	if !known || len(after) == 0 {
		return nil, 0
	}
	whole := false
	for _, p := range after {
		whole = whole || !p.same && len(p.damage) == 0
		damage = append(damage, p.damage...)
		skipped += min(p.skipped, 1<<32) // The guest's word, which must not run over.
	}
	if whole || len(damage) > maxDamage {
		damage = nil
	}
	return damage, skipped + uint64(len(after)) - 1
}

// unchanged answers whether area is now as the picture of that number showed it.
func (r *record) unchanged(number uint64, area *monitorv1alpha1.Rect) (same, known bool) {
	after, known := r.since(number)
	if !known {
		return false, false
	}
	for _, p := range after {
		if !p.same && len(p.damage) == 0 || slices.ContainsFunc(p.damage, func(d *monitorv1alpha1.Rect) bool { return meet(d, area) }) {
			return false, true
		}
	}
	return true, true
}

func meet(a, b *monitorv1alpha1.Rect) bool {
	within := func(at, length, other, others uint32) bool {
		return uint64(at) < uint64(other)+uint64(others) && uint64(other) < uint64(at)+uint64(length)
	}
	return within(a.GetX(), a.GetWidth(), b.GetX(), b.GetWidth()) && within(a.GetY(), a.GetHeight(), b.GetY(), b.GetHeight())
}
