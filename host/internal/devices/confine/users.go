package confine

import (
	"errors"
	"fmt"
	"math"
	"sync"
)

// Users are numeric users, each with the group of the same number, that own nothing on the host and
// that nothing else there runs as. The kernel counts some of what a process holds for its user, such
// as the descriptors it sent that nobody received yet, so two processes of one user could keep each
// other from going on.
type Users struct {
	First, Count uint32
}

func (u Users) check() error {
	if u.First == 0 {
		return errors.New("a confined process does not run as root")
	}
	// The highest number stands for no user.
	if u.Count == 0 || u.Count > math.MaxUint32-u.First {
		return fmt.Errorf("%d users from %d on are none to run confined processes as", u.Count, u.First)
	}
	return nil
}

// users gives each process that runs a user of its own.
type users struct {
	of Users

	mu    sync.Mutex
	next  uint32
	taken map[uint32]bool
}

// take answers the free user that was not used for the longest time: what the kernel counts for one
// may outlast its process, for as long as mica-node keeps the connection.
func (u *users) take() (uint32, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for range u.of.Count {
		user := u.of.First + u.next
		u.next = (u.next + 1) % u.of.Count
		if !u.taken[user] {
			u.taken[user] = true
			return user, nil
		}
	}
	return 0, fmt.Errorf("each of the %d users for confined processes has one that runs", u.of.Count)
}

func (u *users) free(user uint32) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.taken, user)
}
