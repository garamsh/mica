package machine

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
)

// catchUpEntropy is the bytes of entropy a restore sends its guest, within the
// 32 to 256 ADR 0016 allows.
const catchUpEntropy = 64

func (s *service) Snapshot(ctx context.Context, id MachineID, snapshot SnapshotID, request RequestID) error {
	defer s.lock(id)()
	ctx, cancel := s.accepted(ctx, 0)
	defer cancel()
	switch {
	case id == "":
		return fail(ErrInvalid, "the Machine identifier is empty")
	case snapshot == "":
		return fail(ErrInvalid, "the snapshot identifier is empty")
	case request == "":
		return fail(ErrInvalid, "the request ID is empty")
	}
	// No restore reads the snapshot until this call has finished with it: not
	// while the guest is still paused, and not if the call then fails.
	defer s.snapLocks.Lock(snapshot, true)()

	switch held, err := s.snapshots.Record(ctx, snapshot); {
	case err == nil:
		if held.Request == request && held.Machine == id {
			return nil
		}
		return fail(ErrConflict, "snapshot %q exists under another request ID or another Machine", snapshot)
	case !errors.Is(err, ErrSnapshotAbsent):
		return fail(ErrFailed, "look up snapshot %q: %v", snapshot, err)
	}

	rec, err := s.machine(id)
	if err != nil {
		return err
	}
	m := *rec.Machine
	if err := m.requireAgent("snapshot"); err != nil {
		return err
	}
	if m.HostDirectory != nil {
		return fail(ErrPreconditionFailed, "Machine %q has a host directory, which a snapshot cannot hold", id)
	}
	info := s.driver.Info()
	if !info.has(CapabilitySnapshot) {
		return fail(ErrUnsupported, "the Driver %s does not support snapshot", info.Name)
	}
	switch m.State {
	case StateRunning, StatePaused:
	default:
		return fail(ErrPreconditionFailed, "Machine %q is %s; snapshot needs Running or Paused", id, m.State)
	}
	if err := s.requireFound(id); err != nil {
		return fail(ErrFailed, "snapshot: %v", err)
	}
	if m.State != StatePaused && len(m.Pod.claimVolumes()) > 0 {
		// The VM would run on after the snapshot and write to the claims, which
		// would leave the snapshot stale at once (ADR 0221).
		return fail(ErrPreconditionFailed, "Machine %q has a claim volume and is %s; its snapshot needs it Paused", id, m.State)
	}
	if m.KernelDigest == "" {
		return fail(ErrPreconditionFailed, "Machine %q records no kernel digest, so a snapshot of it could not be restored; restart it, which records one", id)
	}
	written, err := s.snapshotPlace(ctx, id)
	if err != nil {
		return fail(ErrFailed, "wait for the snapshots under way: %v", err)
	}
	// The wait is not part of the time the snapshot has.
	ctx, cancelWriting := s.accepted(ctx, 0)
	defer cancelWriting()
	// The guest is held paused for the whole capture, so its memory and its
	// disk are one pair. The Machine's recorded state does not change: it is
	// returned to what it was.
	resume := m.State == StateRunning
	if resume {
		if err := s.driver.Pause(ctx, id); err != nil {
			written()
			return fail(ErrFailed, "pause for the snapshot: %v", err)
		}
	}
	captured := s.capture(ctx, m, snapshot, request, info)
	written()
	if resume {
		// Returning the guest to Running is compensation for the pause, whatever
		// became of the capture.
		ctx, cancel := s.compensating(ctx)
		defer cancel()
		if err := s.driver.Resume(ctx, id); err != nil {
			reason := fmt.Sprintf("the Machine could not be returned to Running after the snapshot: %v", err)
			if captured == nil {
				if rmErr := s.snapshots.Remove(ctx, snapshot); rmErr != nil {
					reason += fmt.Sprintf("; the snapshot could not be removed: %v", rmErr)
				}
			}
			faulted := m.clone()
			faulted.State = StateFaulted
			faulted.FailureReason = reason
			if err := s.commit(ctx, rec, faulted); err != nil {
				return s.unrecorded(rec, err)
			}
			return fail(ErrFailed, "%s", reason)
		}
	}
	return captured
}

// snapshotsAtOnce is how many snapshots are written at once. Each writes the
// whole memory of a Machine and a copy of its root disk, and holds its guest
// paused meanwhile: many side by side share the node's disk and all take long,
// while with one a small Machine would wait for a large one.
const snapshotsAtOnce = 4

// snapshotPlace waits for a place among the snapshots written at once, which
// written gives back. It is taken before the guest is paused, so that none is
// paused for the wait, and is held for the writing alone. A stop of the Machine,
// whose lock the caller holds, ends the wait.
func (s *service) snapshotPlace(ctx context.Context, id MachineID) (written func(), err error) {
	ctx, done := s.untilStop(ctx, id)
	defer done()
	select {
	case s.snapshotting <- struct{}{}:
		return func() { <-s.snapshotting }, nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

// capture has the Driver write the paused Machine and hands the files, with a
// copy of its root disk, to the Snapshot Store with the record of what they
// are compatible with. It returns nil only when the snapshot exists.
func (s *service) capture(ctx context.Context, m Machine, snapshot SnapshotID, request RequestID, info DriverInfo) error {
	// The guest's filesystems are frozen since the pause. The generation is
	// renewed here, so no copy of a claim made before the pause has the one the
	// snapshot records.
	claims, err := s.renewClaims(ctx, m)
	if err != nil {
		return asFailure(err)
	}
	taken, err := s.driver.Snapshot(ctx, m.ID)
	if errors.Is(err, ErrPreconditionFailed) {
		return fail(ErrPreconditionFailed, "snapshot: %v", err)
	}
	if err != nil {
		return fail(ErrFailed, "snapshot: %v", err)
	}
	disk, err := s.disks.Locate(ctx, m.RootDisk)
	if err != nil {
		return locateFailure(err, ErrDiskAbsent, "disk %q", m.RootDisk)
	}
	disks, err := s.describeDisks(ctx, m.Disks)
	if err != nil {
		return err
	}
	spec := SnapshotSpec{
		Image: m.Image, Resources: m.Resources, Ceiling: m.Ceiling, BootMemoryBytes: m.BootMemoryBytes, RootDiskBytes: m.RootDiskBytes,
		Command: cloneNonEmpty(m.Command), Args: cloneNonEmpty(m.Args), Env: cloneNonEmpty(m.Env), User: m.Spec.User, Files: cloneFiles(m.Files), WorkingDir: m.WorkingDir, Probes: cloneProbes(m.Probes), Annotations: cloneAnnotations(m.Annotations), Pod: m.Pod.clone(),
	}
	record := Snapshot{
		ID: snapshot, Machine: m.ID, Request: request, Spec: spec, RootDiskUUID: m.RootDiskUUID, MAC: m.Network.MAC, Entrypoint: m.Entrypoint, Agent: m.Agent.clone(),
		Compat:            SnapshotCompat{Driver: info.Name, Version: m.runningVMM(info), CPUModel: info.CPUModel, KernelDigest: m.KernelDigest, KernelName: m.Kernel},
		Disks:             disks,
		Layers:            slices.Clone(m.Layers),
		SharedMemoryBytes: m.SharedMemoryBytes,
		Images:            slices.Clone(m.Images),
		Containers:        cloneContainers(m.Containers),
		Claims:            claims,
		CreatedAt:         s.clock.Now(),
	}
	switch err := s.snapshots.Put(ctx, record, SnapshotFiles{State: taken.Files, RootDisk: disk}); {
	case errors.Is(err, ErrSnapshotExists):
		return fail(ErrConflict, "snapshot %q exists under another request ID or another Machine", snapshot)
	case err != nil:
		return fail(ErrFailed, "keep the snapshot: %v", err)
	}
	return nil
}

// describeDisks records what each attached disk's file shows while the guest is
// paused, the point the snapshot and its disks are one pair (ADR 0041).
func (s *service) describeDisks(ctx context.Context, attached []DiskAttachment) ([]SnapshotDisk, error) {
	var disks []SnapshotDisk
	for _, a := range attached {
		file, err := s.disks.Stat(ctx, a.Disk)
		if err != nil {
			return nil, locateFailure(err, ErrDiskAbsent, "disk %q", a.Disk)
		}
		disks = append(disks, SnapshotDisk{Disk: a.Disk, ReadOnly: a.ReadOnly, MountPath: a.MountPath, SizeBytes: file.SizeBytes, ModTime: file.ModTime})
	}
	return disks, nil
}

func (s *service) RestoreSnapshot(ctx context.Context, id MachineID, request RequestID, snapshot SnapshotID, policy NetworkPolicy, routed ...netip.Prefix) error {
	return s.RestoreSnapshotRef(ctx, id, request, SnapshotRef{ID: snapshot}, RestoreOptions{}, policy, routed...)
}

// RestoreOptions are the optional parts of a restore that a snapshot does not
// carry.
type RestoreOptions struct {
	// Cgroup is as Spec.Cgroup; empty keeps the node's own parents.
	Cgroup string
	// Hostname, when set, gives the guest a new identity with that hostname
	// and a machine ID drawn afresh (ADR 0172); empty keeps the snapshot's.
	Hostname string
	// Claims are where the snapshot's claim volumes are mounted now; one it does
	// not name is where it was at the snapshot.
	Claims []ClaimPath
}

func (s *service) RestoreSnapshotRef(ctx context.Context, id MachineID, request RequestID, ref SnapshotRef, opts RestoreOptions, policy NetworkPolicy, routed ...netip.Prefix) (err error) {
	cgroup := opts.Cgroup
	// After the Machine's lock is let go, and only for a call that failed, as
	// at Create.
	defer func() {
		if err != nil {
			s.forgetFailedAttempts(ctx)
		}
	}()
	defer s.lock(id)()
	ctx, cancel := s.accepted(ctx, 0)
	defer cancel()
	snapshot, err := s.resolve(ctx, ref)
	if err != nil {
		return err
	}
	asked := Request{ID: request, Snapshot: snapshot, Claims: slices.Clone(opts.Claims), Spec: Spec{Policy: policy.clone(), RoutedPrefixes: cloneNonEmpty(routed), Cgroup: cgroup, Hostname: opts.Hostname}}

	if rec, ok := s.lookup(id); ok {
		if rec.Request.ID == request && rec.Request.Snapshot == snapshot && slices.Equal(rec.Request.Claims, asked.Claims) && rec.Request.Spec.equal(asked.Spec) {
			if rec.Request.Failure != nil {
				return rec.Request.Failure
			}
			return nil
		}
		if rec.Machine != nil {
			return fail(ErrConflict, "Machine %q exists under another request ID or other parameters", id)
		}
		// Only a failed attempt is recorded, and no Machine exists: the
		// identifier is free again.
	}
	idErr := CheckMachineID(id)
	switch {
	case id == "":
		return fail(ErrInvalid, "the Machine identifier is empty")
	case idErr != nil:
		return fail(ErrInvalid, "the Machine identifier: %v", idErr)
	case request == "":
		return fail(ErrInvalid, "the request ID is empty")
	case snapshot == "":
		return fail(ErrInvalid, "the snapshot identifier is empty")
	}
	if cgroup != "" {
		if _, err := CgroupPath(cgroup); err != nil {
			return fail(ErrInvalid, "cgroup: %v", err)
		}
	}
	if opts.Hostname != "" {
		if err := CheckHostname(opts.Hostname); err != nil {
			return fail(ErrInvalid, "hostname: %v", err)
		}
	}
	if err := s.refuseOrphan(ctx, id); err != nil {
		return err
	}
	// Shared from the lookup until the files are no longer read, so a Snapshot
	// of it that is still running or that fails is never restored from, and
	// restores of one snapshot still run together.
	defer s.snapLocks.Lock(snapshot, false)()
	if err := policy.validate(); err != nil {
		return fail(ErrInvalid, "network policy: %v", err)
	}

	if err := ValidateRoutedPrefixes(routed); err != nil {
		return err
	}

	info := s.driver.Info()
	held, files, err := s.snapshots.Get(ctx, snapshot, info.IndexedState...)
	switch {
	case errors.Is(err, ErrSnapshotAbsent):
		return fail(ErrNotFound, "snapshot %q is not held by the node", snapshot)
	case err != nil:
		return fail(ErrFailed, "look up snapshot %q: %v", snapshot, err)
	case ref.Digest != "" && held.Digest != ref.Digest:
		return fail(ErrPreconditionFailed, "snapshot %q is not of digest %s", snapshot, ref.Digest)
	}
	if !held.Compat.compatible(info) {
		return fail(ErrPreconditionFailed, "snapshot %q was made by %s %s on %q; this node has %s %s on %q",
			snapshot, held.Compat.Driver, held.Compat.Version, held.Compat.CPUModel, info.Name, strings.Join(append([]string{info.Version}, info.Restores...), " or "), info.CPUModel)
	}
	if err := s.overLimits(held.Spec.Resources, held.Spec.Ceiling, ErrPreconditionFailed); err != nil {
		return err
	}
	// The guest's kernel is in the snapshot's memory, so the node need not
	// offer it (ADR 0209); only its digest must be known, to be recorded.
	if held.Compat.KernelDigest == "" {
		return fail(ErrPreconditionFailed, "snapshot %q records no kernel digest", snapshot)
	}
	// Shared until the record is set, as Create holds it.
	var images []BlockDevice
	if held.Spec.Pod != nil {
		for _, l := range held.Images {
			defer s.catalog.HoldImage(ImageDigest(l.Digest))()
			located, err := s.images.Locate(ctx, ImageDigest(l.Digest))
			if err != nil {
				return fail(ErrPreconditionFailed, "snapshot %q recorded the image %s, which the node does not hold: %v", snapshot, l.Digest, err)
			}
			images = append(images, imageDevice(ImageDigest(l.Digest), located))
		}
	} else {
		defer s.catalog.HoldImage(held.Spec.Image)()
		if _, err := s.images.Locate(ctx, held.Spec.Image); err != nil {
			return locateFailure(err, ErrImageAbsent, "image %s", held.Spec.Image)
		}
	}

	layers, err := s.restoredLayers(ctx, snapshot, held.Layers)
	if err != nil {
		return err
	}
	layers = append(layers, images...)
	if held.SharedMemoryBytes != 0 && s.sharedMemory == nil {
		return fail(ErrPreconditionFailed, "snapshot %q recorded shared memory and the node's configuration has no shared_memory section", snapshot)
	}

	if err := s.permitter.PermitStart(ctx, id); err != nil {
		return fail(ErrPreconditionFailed, "restoring is not permitted: %v", err)
	}

	// Before the claims are taken, which a VMM of an interrupted restore has
	// locked, and before a failure is recorded in place of the mark.
	if err := s.settleInterrupted(ctx, ctx, id); err != nil {
		return err
	}
	pod, err := placeClaims(held.Spec.Pod, opts.Claims)
	if err != nil {
		return err
	}
	claims, err := s.takeMarked(ctx, pod, held.Claims)
	if err != nil {
		return err
	}
	defer claims.close()

	// The disks are taken before anything is created, so a refusal leaves
	// nothing behind (ADR 0041).
	disks, err := s.takeDisks(ctx, id, held.Disks)
	if err != nil {
		return err
	}
	t := &taken{id: id, slots: disks}
	uid, err := s.uids.AllocateMachine(id)
	if err != nil {
		s.giveUp(ctx, t, "")
		return err
	}
	t.uid = true
	identity, err := s.network.Allocate(ctx, id, Want{MAC: held.MAC}, routed...)
	if errors.Is(err, ErrNoFreeAddress) {
		return fail(ErrPreconditionFailed, "%s", s.giveUp(ctx, t, fmt.Sprintf("allocate network: %v", err)))
	}
	// A routed prefix the node refuses is the request's fault, as in Create.
	if refusal := (*Error)(nil); errors.As(err, &refusal) && (refusal.Kind == ErrInvalid || refusal.Kind == ErrConflict) {
		if reason := s.giveUp(ctx, t, refusal.Reason); reason != refusal.Reason {
			return fail(ErrFailed, "%s", reason)
		}
		return refusal
	}
	if err != nil {
		return s.failRestore(ctx, t, asked, fail(ErrFailed, "%s", s.giveUp(ctx, t, fmt.Sprintf("allocate network: %v", err))))
	}
	t.network = true
	spec := Spec{
		Image: held.Spec.Image, Resources: held.Spec.Resources, Ceiling: held.Spec.Ceiling, RootDiskBytes: held.Spec.RootDiskBytes, Kernel: s.kernels.restored(held.Compat.KernelDigest, held.Compat.KernelName), Policy: policy.clone(),
		Command: cloneNonEmpty(held.Spec.Command), Args: cloneNonEmpty(held.Spec.Args), Env: cloneNonEmpty(held.Spec.Env), User: held.Spec.User, Files: cloneFiles(held.Spec.Files), WorkingDir: held.Spec.WorkingDir, Probes: cloneProbes(held.Spec.Probes), Annotations: cloneAnnotations(held.Spec.Annotations),
		RoutedPrefixes: cloneNonEmpty(routed), Cgroup: cgroup, Hostname: opts.Hostname, Pod: pod,
	}
	// The root disk's name is held before its file is published, so Delete
	// disk cannot remove it between the two.
	if busy, holder, ok := s.claim(id, RootDiskID(id)); !ok {
		return fail(ErrPreconditionFailed, "%s", s.giveUp(ctx, t, fmt.Sprintf("disk %q is %s", busy, holderIs(holder))))
	}
	t.slots = append(t.slots, RootDiskID(id))
	spec.Disks = attachments(held.Disks)
	m := Machine{ID: id, State: StateRunning, Spec: spec, BootMemoryBytes: held.Spec.BootMemoryBytes, RootDisk: RootDiskID(id), RootDiskUUID: held.RootDiskUUID, KernelDigest: held.Compat.KernelDigest, VMMVersion: held.Compat.Version, Entrypoint: held.Entrypoint, Agent: held.Agent.clone(), User: User{UID: uid, GID: uid}, Network: identity}
	m.Layers = slices.Clone(held.Layers)
	m.SharedMemoryBytes = held.SharedMemoryBytes
	m.beginRun()
	m.Images, m.Containers = slices.Clone(held.Images), cloneContainers(held.Containers)
	if err := s.recordRestoring(ctx, m, asked); err != nil {
		return fail(err.Kind, "%s", s.giveUp(ctx, t, err.Reason))
	}
	root, err := s.disks.CreateRootFrom(ctx, DiskOwner{ID: id, UID: uid, GID: uid}, files.RootDisk)
	if err != nil {
		return s.failRestore(ctx, t, asked, fail(ErrFailed, "%s", s.giveUp(ctx, t, fmt.Sprintf("create root disk: %v", err))))
	}
	t.root = root
	// The disks are the Machine's before any Driver opens them (ADR 0038). A
	// give that fails has given its own back.
	if err := s.give(ctx, DiskOwner{ID: id, UID: uid, GID: uid}, disks...); err != nil {
		return s.failRestore(ctx, t, asked, fail(ErrFailed, "%s", s.giveUp(ctx, t, err.Error())))
	}
	t.given = disks
	plan := s.restorePlan(m, request, files)
	plan.restoredLayers, plan.claims = layers, claims
	res := s.bringUp(ctx, plan)
	if res.failure != nil {
		return s.restoreFailed(ctx, m, t, asked, res)
	}

	rec := &Record{ID: id, Request: Request{ID: request, Snapshot: snapshot, Spec: asked.Spec, Claims: asked.Claims}}
	if err := s.store.Save(ctx, Record{ID: id, Machine: &m, Request: rec.Request}); err != nil {
		return s.restoreFailed(ctx, m, t, asked, s.unwind(ctx, id, res.begun, fail(ErrFailed, "record the Machine: %v", err)))
	}
	s.mu.Lock()
	s.records[id] = rec
	s.mu.Unlock()
	s.setMachine(rec, &m)
	return nil
}

// recordRestoring records that a restore has begun, before it makes its root
// disk and its VMM. A micad that ends during it leaves both: a VMM no record
// holds would run on as an orphan, with any claim locked (ADR 0071), and each
// of the two would refuse every repeat under id. settleInterrupted ends the one
// and removes the other. So a root disk that is there already, which this
// restore did not make, refuses it first. The caller holds the disk's slot.
func (s *service) recordRestoring(ctx context.Context, m Machine, asked Request) *Error {
	switch _, err := s.disks.Stat(ctx, m.RootDisk); {
	case err == nil:
		return fail(ErrPreconditionFailed, "create root disk: %v", ErrDiskExists)
	case !errors.Is(err, ErrDiskAbsent):
		return fail(ErrFailed, "read the root disk: %v", err)
	}
	asked.Interrupted, asked.Restoring = true, &m
	asked.Failure, asked.FailedAt = fail(ErrFailed, "micad ended during the restore"), s.clock.Now()
	if err := s.store.Save(ctx, Record{ID: m.ID, Request: asked}); err != nil {
		return fail(ErrFailed, "record the restore: %v", err)
	}
	return nil
}

// takeDisks takes the holder slot of each disk a snapshot recorded and checks
// that its file shows what the record does, or refuses naming the disk and
// whether it is absent, held or changed. A refusal holds no slot.
func (s *service) takeDisks(ctx context.Context, id MachineID, recorded []SnapshotDisk) ([]DiskID, error) {
	disks := make([]DiskID, 0, len(recorded))
	for _, d := range recorded {
		disks = append(disks, d.Disk)
	}
	if busy, holder, ok := s.claim(id, disks...); !ok {
		return nil, fail(ErrPreconditionFailed, "disk %q is %s", busy, holderIs(holder))
	}
	for _, d := range recorded {
		file, err := s.disks.Stat(ctx, d.Disk)
		var refusal error
		switch {
		case errors.Is(err, ErrDiskAbsent):
			refusal = fail(ErrPreconditionFailed, "disk %q is absent: the node does not hold it", d.Disk)
		case err != nil:
			refusal = fail(ErrFailed, "read disk %q: %v", d.Disk, err)
		case file.SizeBytes != d.SizeBytes || !file.ModTime.Equal(d.ModTime):
			refusal = fail(ErrPreconditionFailed, "disk %q is changed: it was written after the snapshot", d.Disk)
		}
		if refusal != nil {
			s.release(disks...)
			return nil, refusal
		}
	}
	return disks, nil
}

// restoredLayers opens each layer a snapshot recorded in the node's layer
// directory, as the devices its restored VMM is given (ADR 0184). A layer the
// directory does not hold, or a node with none, is precondition failed: the
// node's files, not the request, are at fault.
func (s *service) restoredLayers(ctx context.Context, snapshot SnapshotID, recorded []Layer) ([]BlockDevice, error) {
	if len(recorded) == 0 {
		return nil, nil
	}
	if s.layers == nil {
		return nil, fail(ErrPreconditionFailed, "snapshot %q recorded plugin layers and the node has no layer directory; its configuration names no layers.directory", snapshot)
	}
	devices := make([]BlockDevice, 0, len(recorded))
	for _, l := range recorded {
		f, err := s.layers.Open(ctx, l.Digest)
		switch {
		case errors.Is(err, ErrLayerAbsent):
			return nil, fail(ErrPreconditionFailed, "snapshot %q recorded the layer %s, which the node's layer directory does not hold", snapshot, l.Digest)
		case errors.Is(err, ErrLayerInvalid):
			return nil, fail(ErrPreconditionFailed, "snapshot %q recorded the layer %s: %v", snapshot, l.Digest, err)
		case err != nil:
			return nil, fail(ErrFailed, "open layer %s: %v", l.Digest, err)
		}
		devices = append(devices, layerDevice(f))
	}
	return devices, nil
}

// attachments lists the recorded disks as attached.
func attachments(recorded []SnapshotDisk) []DiskAttachment {
	var out []DiskAttachment
	for _, d := range recorded {
		out = append(out, DiskAttachment{Disk: d.Disk, ReadOnly: d.ReadOnly, MountPath: d.MountPath})
	}
	return out
}

func diskIDs(attached []DiskAttachment) []DiskID {
	var out []DiskID
	for _, a := range attached {
		out = append(out, a.Disk)
	}
	return out
}

// restorePlan is what a restore chooses of the boot pipeline: the snapshot's
// description, its load into the VMM, and the guest's catch-up. The guest still
// holds the snapshot's memory, clock and addresses, and the Machine is not
// Running, nor reported so, until it has caught up (ADR 0016).
func (s *service) restorePlan(m Machine, request RequestID, files SnapshotFiles) bootPlan {
	id := m.ID
	return bootPlan{
		machine:       m,
		restoredDisks: m.Disks,
		newIdentity:   m.Hostname != "",
		describe: func(ctx context.Context, boot BootSpec) (ProcessDescription, error) {
			boot.VMMVersion = m.VMMVersion
			return s.driver.DescribeRestore(ctx, id, boot, files.State)
		},
		vmm: func(ctx context.Context, boot BootSpec) error {
			boot.VMMVersion = m.VMMVersion
			if err := s.driver.Restore(ctx, id, boot); err != nil {
				return fmt.Errorf("load the snapshot: %w", err)
			}
			return nil
		},
		resume: func(ctx context.Context) error {
			if err := s.driver.Resume(ctx, id); err != nil {
				return fmt.Errorf("resume the restored VM: %w", err)
			}
			return nil
		},
		guest: func(ctx context.Context, _ LocatedImage) error {
			// Entropy is drawn afresh here: two restores sent the same bytes
			// would share random state again.
			entropy := make([]byte, catchUpEntropy)
			if _, err := rand.Read(entropy); err != nil {
				return fmt.Errorf("draw entropy for the guest: %w", err)
			}
			catchUp := CatchUp{RestoreID: request, Entropy: entropy, HostTime: s.clock.Now(), Network: m.Network.guestNetwork()}
			if m.Hostname != "" {
				identity, err := newGuestIdentity(m.Hostname)
				if err != nil {
					return err
				}
				catchUp.Identity = identity
			}
			if err := s.guest.CatchUp(ctx, id, catchUp); err != nil {
				return fmt.Errorf("catch the guest up: %w", err)
			}
			return nil
		},
		guestWhile: "catching up",
	}
}

// restoreFailed ends a failed restore, whose VMM the pipeline has already
// ended: the Machine does not exist, or is Faulted if its VMM could not be
// ended.
func (s *service) restoreFailed(ctx context.Context, m Machine, t *taken, asked Request, res bootResult) error {
	reason := res.reason()
	if res.endErr != nil {
		return s.faultedRestore(ctx, m, asked, reason+"; nothing it holds was released")
	}
	reason = s.giveUp(ctx, t, reason)
	if res.failure.Kind == ErrPreconditionFailed && !t.rootLeft {
		// Nothing was begun that a repeat could not begin again, so the
		// refusal is not remembered, as Start's is not.
		if err := s.forgetRestore(ctx, m.ID); err != nil {
			reason += fmt.Sprintf("; the attempt could not be forgotten: %v", err)
		}
		return fail(ErrPreconditionFailed, "%s", reason)
	}
	return s.failRestore(ctx, t, asked, fail(res.failure.Kind, "%s", reason))
}

// forgetRestore removes the record of a restore that had begun.
func (s *service) forgetRestore(ctx context.Context, id MachineID) error {
	ctx, cancel := s.compensating(ctx)
	defer cancel()
	return s.store.Remove(ctx, id)
}

// faultedRestore is the outcome of a failed restore whose VMM could not be
// ended: the Machine exists, Faulted, holding what the restore allocated, until
// Watch has ended the VMM or a Delete does, and releases it. The failure is
// remembered under the request ID, so a repeat returns it.
func (s *service) faultedRestore(ctx context.Context, m Machine, asked Request, reason string) error {
	ctx, cancel := s.compensating(ctx)
	defer cancel()
	m.State = StateFaulted
	m.EndPending = true
	m.FailureReason = reason
	asked.Failure = fail(ErrFailed, "%s", reason)
	if err := s.store.Save(ctx, Record{ID: m.ID, Machine: &m, Request: asked}); err != nil {
		reason += fmt.Sprintf("; the Machine could not be recorded: %v", err)
		asked.Failure = fail(ErrFailed, "%s", reason)
		m.FailureReason = reason
	}
	rec := &Record{ID: m.ID, Request: asked}
	s.mu.Lock()
	s.records[m.ID] = rec
	s.mu.Unlock()
	s.setMachine(rec, &m)
	return asked.Failure
}

// failRestore records a failed restore under its request ID, so that a repeat
// returns the same outcome, and returns it. No Machine exists after it.
func (s *service) failRestore(ctx context.Context, t *taken, asked Request, failure *Error) error {
	ctx, cancel := s.compensating(ctx)
	defer cancel()
	asked.Failure = failure
	asked.FailedAt = s.clock.Now()
	asked.Interrupted = t.rootLeft
	rec := &Record{ID: t.id, Request: asked}
	s.mu.Lock()
	s.records[t.id] = rec
	s.mu.Unlock()
	if err := s.store.Save(ctx, *rec); err != nil {
		return fail(ErrFailed, "%s; the failure could not be recorded: %v", failure.Reason, err)
	}
	return failure
}

func (s *service) ListSnapshots(ctx context.Context) ([]SnapshotInfo, error) {
	all, err := s.snapshots.List(ctx)
	if err != nil {
		return nil, fail(ErrFailed, "list the snapshots: %v", err)
	}
	// A listing reports what a snapshot holds of the run configuration by
	// name and size, never a value or a content.
	for i := range all {
		all[i].Spec.Env = envNames(all[i].Spec.Env)
		all[i].Spec.Files = withoutContent(all[i].Spec.Files)
	}
	return all, nil
}

// resolve returns the identifier a reference names: its own, or that of the
// snapshot whose manifest has its digest. A digest no snapshot has is not
// found. Whether an identifier and a digest given together agree is checked
// where the snapshot is read, under its lock.
func (s *service) resolve(ctx context.Context, ref SnapshotRef) (SnapshotID, error) {
	if ref.Digest != "" {
		if err := CheckSnapshotDigest(ref.Digest); err != nil {
			return "", fail(ErrInvalid, "the snapshot digest: %v", err)
		}
	}
	if ref.ID != "" || ref.Digest == "" {
		return ref.ID, nil
	}
	id, err := s.snapshots.Resolve(ctx, ref.Digest)
	switch {
	case errors.Is(err, ErrSnapshotAbsent):
		return "", fail(ErrNotFound, "no snapshot of digest %s is held by the node", ref.Digest)
	case err != nil:
		return "", fail(ErrFailed, "look up the snapshot of digest %s: %v", ref.Digest, err)
	}
	return id, nil
}

func (s *service) SnapshotDigest(ctx context.Context, snapshot SnapshotID) (string, error) {
	held, err := s.snapshots.Record(ctx, snapshot)
	switch {
	case errors.Is(err, ErrSnapshotAbsent):
		return "", fail(ErrNotFound, "snapshot %q is not held by the node", snapshot)
	case err != nil:
		return "", fail(ErrFailed, "look up snapshot %q: %v", snapshot, err)
	}
	return held.Digest, nil
}

func (s *service) DeleteSnapshot(ctx context.Context, snapshot SnapshotID) error {
	return s.DeleteSnapshotRef(ctx, SnapshotRef{ID: snapshot})
}

func (s *service) DeleteSnapshotRef(ctx context.Context, ref SnapshotRef) error {
	if ref.ID == "" && ref.Digest == "" {
		return fail(ErrInvalid, "the snapshot identifier is empty")
	}
	snapshot, err := s.resolve(ctx, ref)
	if errors.Is(err, ErrNotFound) {
		// A digest no snapshot has names an absent snapshot, whose delete
		// succeeds.
		return nil
	}
	if err != nil {
		return err
	}
	// A Snapshot call holds the lock exclusively and a restore holds it shared,
	// so a delete that cannot take it now is beside a call using the snapshot.
	// It is refused and not made to wait: the snapshot may be gone by then.
	unlock, ok := s.snapLocks.TryLockExclusive(snapshot)
	if !ok {
		return fail(ErrPreconditionFailed, "snapshot %q is in use by a snapshot or restore call", snapshot)
	}
	defer unlock()
	ctx, cancel := s.accepted(ctx, 0)
	defer cancel()
	if ref.Digest != "" {
		switch held, err := s.snapshots.Record(ctx, snapshot); {
		case errors.Is(err, ErrSnapshotAbsent):
			return nil
		case err != nil:
			return fail(ErrFailed, "look up snapshot %q: %v", snapshot, err)
		case held.Digest != ref.Digest:
			return fail(ErrPreconditionFailed, "snapshot %q is not of digest %s", snapshot, ref.Digest)
		}
	}
	if err := s.snapshots.Remove(ctx, snapshot); err != nil {
		return fail(ErrFailed, "remove snapshot %q: %v", snapshot, err)
	}
	return nil
}

// compatible reports whether a snapshot made on c can be restored by the
// Driver in service, which restores one of its own version or of one it holds
// the VMM of (ADR 0234). The kernel digest is recorded and not compared: the
// kernel is in the snapshot's memory (ADR 0209).
func (c SnapshotCompat) compatible(on DriverInfo) bool {
	return c.Driver == on.Name && (c.Version == on.Version || slices.Contains(on.Restores, c.Version)) && c.CPUModel == on.CPUModel
}

// runningVMM is the version of the VMM a recorded Machine runs in, empty for
// one neither Running nor Paused. A record without a version is of the
// Driver's UnrecordedVersion.
func (m Machine) runningVMM(info DriverInfo) string {
	if m.State != StateRunning && m.State != StatePaused {
		return ""
	}
	return cmp.Or(m.VMMVersion, info.UnrecordedVersion)
}

// CheckHostname reports why a hostname a restore names is not a DNS label of 1
// to 63 lower-case letters, digits and hyphens that neither starts nor ends
// with a hyphen.
func CheckHostname(hostname string) error {
	if hostname == "" || len(hostname) > 63 {
		return fmt.Errorf("%d bytes, not 1 to 63", len(hostname))
	}
	if hostname[0] == '-' || hostname[len(hostname)-1] == '-' {
		return errors.New("starts or ends with a hyphen")
	}
	for _, c := range hostname {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return fmt.Errorf("holds %q, not a lower-case letter, a digit or a hyphen", c)
		}
	}
	return nil
}

// newGuestIdentity gives a restored guest the hostname and a machine ID drawn
// afresh, so that two Machines restored from one snapshot never share one.
func newGuestIdentity(hostname string) (*GuestIdentity, error) {
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return nil, fmt.Errorf("draw a machine ID for the guest: %w", err)
	}
	return &GuestIdentity{Hostname: hostname, MachineID: hex.EncodeToString(id)}, nil
}
