package memory

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// Claims is an in-memory machine.Claims. Its steps are "take", "give" and
// "renew". A disk's lock is a real one, on a file in memory, so it is held as
// long as anything has the locked file open.
type Claims struct {
	Failures

	mu    sync.Mutex
	disks map[string]*claimDisk
	drawn int
}

type claimDisk struct {
	mark     machine.ClaimMark
	capacity uint64
	given    machine.User
	lockFD   int
}

// NewClaims returns a Claims whose claims hold no disk.
func NewClaims() *Claims { return &Claims{disks: map[string]*claimDisk{}} }

type claim struct {
	of   *Claims
	path string
	lock *os.File
}

// Take implements machine.Claims.
func (c *Claims) Take(_ context.Context, path string, capacity uint64) (machine.Claim, error) {
	if err := c.Enter("take"); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	d := c.disks[path]
	switch {
	case d == nil && capacity == 0:
		return nil, machine.ErrClaimAbsent
	case d == nil:
		fd, err := unix.MemfdCreate("claim-lock", unix.MFD_CLOEXEC)
		if err != nil {
			return nil, err
		}
		d = &claimDisk{mark: machine.ClaimMark{Disk: fmt.Sprintf("disk-%d", len(c.disks)), Generation: c.draw()}, lockFD: fd}
		c.disks[path] = d
	}
	lock, err := os.Open(fmt.Sprintf("/proc/self/fd/%d", d.lockFD))
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		lock.Close()
		return nil, machine.ErrClaimHeld
	}
	d.capacity = max(d.capacity, capacity)
	return &claim{of: c, path: path, lock: lock}, nil
}

// draw answers a generation no disk had; the caller holds c.mu.
func (c *Claims) draw() string {
	c.drawn++
	return fmt.Sprintf("generation-%d", c.drawn)
}

// Renew implements machine.Claims.
func (c *Claims) Renew(_ context.Context, path string) (machine.ClaimMark, error) {
	if err := c.Enter("renew"); err != nil {
		return machine.ClaimMark{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.disks[path].mark.Generation = c.draw()
	return c.disks[path].mark, nil
}

// Mark is the state of the disk at path.
func (c *Claims) Mark(path string) machine.ClaimMark {
	c.mu.Lock()
	defer c.mu.Unlock()
	if d := c.disks[path]; d != nil {
		return d.mark
	}
	return machine.ClaimMark{}
}

// Move is a claim's filesystem mounted at another path, as for another Pod.
func (c *Claims) Move(from, to string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.disks[to] = c.disks[from]
	delete(c.disks, from)
}

// Clone makes the disk at to a copy of the one at from.
func (c *Claims) Clone(from, to string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.disks[to].mark = c.disks[from].mark
}

// SetMark gives the disk at path the state mark, as a backup of the claim's
// filesystem that is put back does.
func (c *Claims) SetMark(path string, mark machine.ClaimMark) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.disks[path].mark = mark
}

// Capacity is the largest capacity the disk at path was taken with, and Given
// the user its file was given last.
func (c *Claims) Capacity(path string) uint64 { return (&claim{of: c, path: path}).disk().capacity }

func (c *Claims) Given(path string) machine.User { return (&claim{of: c, path: path}).disk().given }

func (c *claim) disk() *claimDisk {
	c.of.mu.Lock()
	defer c.of.mu.Unlock()
	return c.of.disks[c.path]
}

func (c *claim) Mark() machine.ClaimMark { return c.of.Mark(c.path) }
func (c *claim) Image() string           { return c.path + "/disk.img" }
func (c *claim) Lock() *os.File          { return c.lock }

func (c *claim) Give(user machine.User) error {
	if err := c.of.Enter("give"); err != nil {
		return err
	}
	c.disk().given = user
	return nil
}

func (c *claim) Renew() error {
	_, err := c.of.Renew(context.Background(), c.path)
	return err
}

func (c *claim) Close() error {
	return c.lock.Close()
}

// KeepOpen returns the files a supervisor is started with as a process that
// inherits them has them.
func KeepOpen(files []*os.File) []*os.File {
	var kept []*os.File
	for _, f := range files {
		if fd, err := unix.FcntlInt(f.Fd(), unix.F_DUPFD_CLOEXEC, 0); err == nil {
			kept = append(kept, os.NewFile(uintptr(fd), f.Name()))
		}
	}
	return kept
}

// LetGo closes what KeepOpen returned.
func LetGo(files []*os.File) {
	for _, f := range files {
		_ = f.Close()
	}
}

// claimStep records what the guest was asked of its claims.
func (g *Guest) claimStep(ctx context.Context, id machine.MachineID, step string, frozen bool) error {
	if err := g.enter(step); err != nil {
		return err
	}
	g.mu.Lock()
	at := g.atClaimStep[step]
	g.mu.Unlock()
	if at != nil {
		if err := at(ctx); err != nil {
			return err
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.frozen == nil {
		g.frozen, g.claimSteps = map[machine.MachineID]bool{}, map[machine.MachineID][]string{}
	}
	g.frozen[id] = frozen
	g.claimSteps[id] = append(g.claimSteps[id], step)
	return nil
}

// AtClaimStep has f run in the guest's step with the step's context. Its error
// fails the step.
func (g *Guest) AtClaimStep(step string, f func(context.Context) error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.atClaimStep == nil {
		g.atClaimStep = map[string]func(context.Context) error{}
	}
	g.atClaimStep[step] = f
}

// SyncClaims implements machine.Guest.
func (g *Guest) SyncClaims(ctx context.Context, id machine.MachineID) error {
	return g.claimStep(ctx, id, "sync-claims", g.ClaimsFrozen(id))
}

// FreezeClaims implements machine.Guest.
func (g *Guest) FreezeClaims(ctx context.Context, id machine.MachineID) error {
	return g.claimStep(ctx, id, "freeze-claims", true)
}

// ThawClaims implements machine.Guest.
func (g *Guest) ThawClaims(ctx context.Context, id machine.MachineID) error {
	return g.claimStep(ctx, id, "thaw-claims", false)
}

// ClaimsFrozen is whether the guest's claims are frozen.
func (g *Guest) ClaimsFrozen(id machine.MachineID) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.frozen[id]
}

// ClaimSteps are what the guest was asked of its claims, in order.
func (g *Guest) ClaimSteps(id machine.MachineID) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.claimSteps[id])
}
