package hostnet

import (
	"errors"

	"github.com/vishvananda/netlink"
)

// dumpTries bounds how often dump reads before it gives up.
const dumpTries = 10

// dump returns what read, a netlink dump, lists. The kernel marks a dump
// interrupted when what it lists changes while it is read, and the result is
// then partial, so dump discards it and reads again, at most dumpTries times.
func dump[T any](read func() ([]T, error)) ([]T, error) {
	for try := 1; ; try++ {
		listed, err := read()
		if err == nil {
			return listed, nil
		}
		if try == dumpTries || !errors.Is(err, netlink.ErrDumpInterrupted) {
			return nil, err
		}
	}
}
