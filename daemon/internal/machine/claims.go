package machine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"
)

// FeatureClaims is the Guest Agent's feature of claim volumes (guest.md
// §Hello; ADR 0221). An agent that does not serve it would mount nothing for
// one, so a Machine with a claim is started only on a guest that names it.
const FeatureClaims = "claims/v1"

// The errors a Claims port returns, which the lifecycle maps to failed
// preconditions.
var (
	// ErrClaimHeld is a claim's disk another VM of the node has.
	ErrClaimHeld = errors.New("the disk of the claim is in use by another VM")
	// ErrClaimRefused is a claim whose filesystem holds no disk of ours and
	// cannot take one, or holds one that is damaged. Nothing of it is changed.
	ErrClaimRefused = errors.New("the claim is refused")
	// ErrClaimAbsent is a claim that holds no disk, asked for without making one.
	ErrClaimAbsent = errors.New("the claim holds no disk")
)

// ClaimMark names one state of a claim's disk: which disk it is, by its ext4's
// UUID, and its generation, a random value drawn anew before a VM may write to
// it. Generations are compared for equality alone: a counter would come back to
// a snapshot's value on a backup of the claim that was put back and written.
type ClaimMark struct {
	Disk       string
	Generation string
}

// SnapshotClaim is what a snapshot records of a claim volume.
type SnapshotClaim struct {
	Volume string
	Mark   ClaimMark
}

// ClaimPath is where a claim volume of a restored Machine is mounted on the
// node.
type ClaimPath struct {
	Volume   string
	HostPath string
}

// Claims keeps one disk in the filesystem of each claim the node has mounted
// (ADR 0221).
type Claims interface {
	// Take locks the disk of the claim mounted at path. A capacity makes the
	// disk a claim has not and grows one the claim has outgrown; a capacity of
	// zero takes the disk as it is, or returns ErrClaimAbsent. The caller closes
	// the claim it is given.
	Take(ctx context.Context, path string, capacity uint64) (Claim, error)
	// Renew draws a new generation for the disk at path, which a VM of the
	// caller's holds, and returns its mark once it is written out.
	Renew(ctx context.Context, path string) (ClaimMark, error)
}

// Claim is the locked disk of a claim.
type Claim interface {
	// Mark is the disk as it was taken, or as Renew left it.
	Mark() ClaimMark
	// Image is the path of the disk's file.
	Image() string
	// Lock is the locked file. The lock is held while any process has it open.
	Lock() *os.File
	// Give makes the disk's file the user's alone.
	Give(user User) error
	// Renew draws a new generation and returns once it is written out.
	Renew() error
	Close() error
}

// WithClaims gives the lifecycle the node's claims. Without them a Machine with
// a claim volume is ErrUnsupported.
func WithClaims(c Claims) Option {
	return func(s *service) { s.claims = c }
}

// claimVolumes are the claim volumes of the Pod, in order.
func (p *PodSpec) claimVolumes() []Volume {
	if p == nil {
		return nil
	}
	var out []Volume
	for _, v := range p.Volumes {
		if v.Medium == VolumeClaim {
			out = append(out, v)
		}
	}
	return out
}

// heldClaim is a claim volume with its disk locked for a boot or a restore.
type heldClaim struct {
	volume string
	Claim
}

type heldClaims []heldClaim

// close lets the disks go. The supervisor of a started VMM has the locks by
// then, so they stay locked while it runs.
func (h heldClaims) close() {
	for _, c := range h {
		_ = c.Close()
	}
}

func (h heldClaims) give(user User) error {
	for _, c := range h {
		if err := c.Give(user); err != nil {
			return fmt.Errorf("give the disk of claim volume %q to the VMM: %w", c.volume, err)
		}
	}
	return nil
}

// renew draws new generations before a VM's vCPUs run on the disks.
func (h heldClaims) renew() error {
	for _, c := range h {
		if err := c.Renew(); err != nil {
			return fmt.Errorf("renew the generation of claim volume %q: %w", c.volume, err)
		}
	}
	return nil
}

func (h heldClaims) devices() []BlockDevice {
	var out []BlockDevice
	for _, c := range h {
		out = append(out, BlockDevice{Path: c.Image()})
	}
	return out
}

func (h heldClaims) locks() []*os.File {
	var out []*os.File
	for _, c := range h {
		out = append(out, c.Lock())
	}
	return out
}

func (h heldClaims) uuid(volume string) string {
	for _, c := range h {
		if c.volume == volume {
			return c.Mark().Disk
		}
	}
	return ""
}

// takeClaims locks the disks of the Machine's claims for a boot, which makes
// and grows them. Two claims that are clones of each other are refused: the
// guest finds each by its UUID.
func (s *service) takeClaims(ctx context.Context, m Machine) (heldClaims, error) {
	var held heldClaims
	for _, v := range m.Pod.claimVolumes() {
		if s.claims == nil {
			return nil, fail(ErrUnsupported, "the node carries no claim volumes")
		}
		c, err := s.claims.Take(ctx, v.HostPath, v.SizeBytes)
		if err != nil {
			held.close()
			return nil, claimFailure(v.Name, err)
		}
		if i := slices.IndexFunc(held, func(h heldClaim) bool { return h.Mark().Disk == c.Mark().Disk }); i >= 0 {
			_ = c.Close()
			held.close()
			return nil, fail(ErrPreconditionFailed, "claim volumes %q and %q hold copies of one disk, which a VM cannot tell apart", held[i].volume, v.Name)
		}
		held = append(held, heldClaim{volume: v.Name, Claim: c})
	}
	return held, nil
}

// takeMarked locks the disks of a snapshot's claims for a restore, and refuses,
// naming the volume, one that is not in the state the snapshot recorded. pod is
// the restored Machine's, whose claims are at their new paths.
func (s *service) takeMarked(ctx context.Context, pod *PodSpec, marks []SnapshotClaim) (heldClaims, error) {
	var held heldClaims
	for _, v := range pod.claimVolumes() {
		if s.claims == nil {
			held.close()
			return nil, fail(ErrUnsupported, "the node carries no claim volumes")
		}
		c, err := s.claims.Take(ctx, v.HostPath, 0)
		if errors.Is(err, ErrClaimAbsent) {
			held.close()
			return nil, staleVolume(v.Name, "the claim of volume %q holds no disk: it is not the one the snapshot was made with", v.Name)
		}
		if err != nil {
			held.close()
			return nil, claimFailure(v.Name, err)
		}
		held = append(held, heldClaim{volume: v.Name, Claim: c})
		i := slices.IndexFunc(marks, func(r SnapshotClaim) bool { return r.Volume == v.Name })
		switch got := c.Mark(); {
		case i < 0 || marks[i].Mark.Disk != got.Disk:
			held.close()
			return nil, staleVolume(v.Name, "the disk of claim volume %q is not the one the snapshot was made with", v.Name)
		case marks[i].Mark.Generation != got.Generation:
			held.close()
			return nil, staleVolume(v.Name, "the disk of claim volume %q is not as the snapshot recorded it: a VM could write to it since, or an older copy of it was put back", v.Name)
		}
	}
	return held, nil
}

// renewClaims draws a new generation for each claim of a Machine that has a
// VMM, and returns the marks.
func (s *service) renewClaims(ctx context.Context, m Machine) ([]SnapshotClaim, error) {
	var marks []SnapshotClaim
	for _, v := range m.Pod.claimVolumes() {
		if s.claims == nil {
			return nil, fail(ErrUnsupported, "the node carries no claim volumes")
		}
		mark, err := s.claims.Renew(ctx, v.HostPath)
		if err != nil {
			return nil, fmt.Errorf("renew the generation of claim volume %q: %w", v.Name, err)
		}
		marks = append(marks, SnapshotClaim{Volume: v.Name, Mark: mark})
	}
	return marks, nil
}

func claimFailure(volume string, err error) *Error {
	kind := ErrFailed
	if errors.Is(err, ErrClaimHeld) || errors.Is(err, ErrClaimRefused) || errors.Is(err, ErrClaimAbsent) {
		kind = ErrPreconditionFailed
	}
	return fail(kind, "claim volume %q: %v", volume, err)
}

// staleVolume is a refused restore the client can boot instead of.
func staleVolume(volume, format string, args ...any) *Error {
	e := fail(ErrPreconditionFailed, format, args...)
	e.StaleVolume = volume
	return e
}

// placeClaims is the Pod with its claims at the paths a restore names. A path
// for a volume the snapshot has not is refused.
func placeClaims(pod *PodSpec, paths []ClaimPath) (*PodSpec, error) {
	pod = pod.clone()
	for _, p := range paths {
		if v, ok := pod.volume(p.Volume); !ok || v.Medium != VolumeClaim {
			return nil, staleVolume(p.Volume, "the snapshot has no claim volume %q", p.Volume)
		}
		i := slices.IndexFunc(pod.Volumes, func(v Volume) bool { return v.Name == p.Volume })
		pod.Volumes[i].HostPath = p.HostPath
	}
	return pod, nil
}

const (
	// freezeBound is how long a pause may take from before the guest is asked to
	// freeze its claims to the VMM's confirmed pause. The guest thaws itself 10
	// seconds after it was asked (guest.md), by a clock that began later, so a
	// pause within the bound is over a frozen filesystem.
	freezeBound = 5 * time.Second
	// pauseAttempts is how many times a pause that outlasts freezeBound is tried.
	pauseAttempts = 3
)

// pauseVM pauses the Machine's VM. One with claims first has the guest write
// their filesystems out and freeze them, so its disks hold everything it was
// given; a pause that fails or outlasts freezeBound is undone and tried again,
// and the VM runs, thawed, when the last attempt fails. Writing out can outlast
// the caller, and a VM nobody waits for would stay paused, so the pause fails
// once caller has ended.
func (s *service) pauseVM(ctx, caller context.Context, m Machine) error {
	if len(m.Pod.claimVolumes()) == 0 {
		return s.driver.Pause(ctx, m.ID)
	}
	var err error
	for range pauseAttempts {
		if err = s.pauseFrozen(ctx, caller, m.ID); err == nil || caller.Err() != nil {
			return err
		}
	}
	return err
}

func (s *service) pauseFrozen(ctx, caller context.Context, id MachineID) error {
	// Writing out takes as long as there is data, so it is not within the bound.
	syncCtx, cancelSync := context.WithCancel(ctx)
	defer cancelSync()
	defer context.AfterFunc(caller, cancelSync)()
	if err := s.guest.SyncClaims(syncCtx, id); err != nil {
		return fmt.Errorf("the guest could not write its claims out: %w", errors.Join(err, caller.Err()))
	}
	if err := caller.Err(); err != nil {
		return fmt.Errorf("the caller no longer waits for the pause: %w", err)
	}
	begun := s.monotonic()
	freezeCtx, cancel := context.WithTimeout(ctx, s.freezeBound)
	defer cancel()
	if err := s.guest.FreezeClaims(freezeCtx, id); err != nil {
		// It may have frozen and not answered in time.
		undo, done := s.compensating(ctx)
		defer done()
		return errors.Join(fmt.Errorf("the guest could not freeze its claims: %w", err), s.thawClaims(undo, id))
	}
	err := s.driver.Pause(freezeCtx, id)
	if err == nil {
		took := s.monotonic().Sub(begun)
		switch gone := caller.Err(); {
		case gone != nil:
			err = fmt.Errorf("the caller no longer waits for the pause: %w", gone)
		case took > s.freezeBound:
			err = fmt.Errorf("the pause took %s, longer than the %s its claims are sure to stay frozen", took, s.freezeBound)
		default:
			return nil
		}
	}
	// The VMM may have paused and not answered in time.
	ctx, done := s.compensating(ctx)
	defer done()
	if resumeErr := s.driver.Resume(ctx, id); resumeErr != nil {
		err = fmt.Errorf("%w; resuming the VM: %w", err, resumeErr)
	}
	return errors.Join(err, s.thawClaims(ctx, id))
}

// thawClaims has the guest thaw its claims.
func (s *service) thawClaims(ctx context.Context, id MachineID) error {
	if err := s.guest.ThawClaims(ctx, id); err != nil {
		return fmt.Errorf("the guest could not thaw its claims, which it does itself within seconds: %w", err)
	}
	return nil
}

// resumeVM resumes the Machine's VM. The generation of each claim is renewed
// first, since a snapshot taken before is older than what the VM writes next.
func (s *service) resumeVM(ctx context.Context, m Machine) error {
	if len(m.Pod.claimVolumes()) == 0 {
		return s.driver.Resume(ctx, m.ID)
	}
	if _, err := s.renewClaims(ctx, m); err != nil {
		return err
	}
	if err := s.driver.Resume(ctx, m.ID); err != nil {
		return err
	}
	// The VM runs, and the guest thaws by itself when this did not reach it.
	_ = s.thawClaims(ctx, m.ID)
	return nil
}
