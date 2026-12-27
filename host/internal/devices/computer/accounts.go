package computer

import (
	"slices"
	"time"

	"github.com/garamsh/mica/host/internal/devices"
)

// The bounds of CC-42 and the room above them that is kept for a person, in pools of the computer's
// largest picture for one reader.
const (
	callerPools = 2
	allPools    = 2 * callerPools
	// newPools bounds the pools the requests of one caller open in a minute.
	newPools = 8
)

// slotsOf is how many slots a pool for so many readers has: one more is written and one waits.
func slotsOf(readers uint32) uint32 { return readers + 2 }

// processBytes is what the process needs beside its pictures.
const processBytes = 512 << 20

// MemoryLimit is the limit of a computer's process whose monitor has slots of a size, 0 without one:
// the pools of the callers and of a person, whose slots count for it while a client keeps them, and
// the copies of the newest picture.
func MemoryLimit(slotBytes uint64) uint64 {
	const pools, copies = allPools + 1, 3
	return processBytes + (pools*uint64(slotsOf(1))+copies)*slotBytes
}

// share is a pool that counts: one that is open, or that a client closed and may still hold.
type share struct {
	caller, session string
	slots           uint32
	// kept is a pool in the room for a person.
	kept bool
}

// accounts is what the callers' pools take, counted in slots, since every slot of a computer has the
// same size. A pool the computer replaced by itself is the same share.
type accounts struct {
	shares []*share
	opened map[string][]time.Time
}

// open counts a new pool, or answers devices.ErrLimit.
func (a *accounts) open(o devices.MonitorOptions, now time.Time) (*share, error) {
	s := &share{caller: o.Caller, session: o.Session, slots: slotsOf(o.Readers)}
	for caller, times := range a.opened {
		if times = slices.DeleteFunc(times, func(t time.Time) bool { return now.Sub(t) >= time.Minute }); len(times) == 0 {
			delete(a.opened, caller)
		} else {
			a.opened[caller] = times
		}
	}
	if len(a.opened[o.Caller]) >= newPools {
		return nil, devices.ErrLimit
	}
	var callers, all uint32
	kept := false
	for _, have := range a.shares {
		switch {
		case have.kept:
			kept = kept || have.caller == o.Caller
		case have.caller == o.Caller:
			callers += have.slots
			fallthrough
		default:
			all += have.slots
		}
	}
	if callers+s.slots > callerPools*slotsOf(1) || all+s.slots > allPools*slotsOf(1) {
		if !o.ForPerson || o.Readers != 1 || kept {
			return nil, devices.ErrLimit
		}
		s.kept = true
	}
	if a.opened == nil {
		a.opened = map[string][]time.Time{}
	}
	a.opened[o.Caller] = append(a.opened[o.Caller], now)
	a.shares = append(a.shares, s)
	return s, nil
}

// sessionEnded stops counting what the session's pools take. A watch it left open is closed by the
// caller.
func (a *accounts) sessionEnded(session string) {
	a.shares = slices.DeleteFunc(a.shares, func(s *share) bool { return s.session == session })
}
