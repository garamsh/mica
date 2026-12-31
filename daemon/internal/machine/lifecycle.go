package machine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
)

func (s *service) Create(ctx context.Context, id MachineID, request RequestID, spec Spec) (err error) {
	// After the Machine's lock is let go, since it takes the lock of each
	// identifier it forgets; only a call that failed can have recorded one
	// more failed attempt.
	defer func() {
		if err != nil {
			s.forgetFailedAttempts(ctx)
		}
	}()
	defer s.lock(id)()
	ctx, cancel := s.accepted(ctx, 0)
	defer cancel()
	spec = spec.clone()

	if rec, ok := s.lookup(id); ok {
		if rec.Request.ID == request && rec.Request.Spec.equal(spec) {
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
	if err := validateCreate(id, request, spec, s.driver.Info().Limits); err != nil {
		return err
	}
	if err := s.refuseOrphan(ctx, id); err != nil {
		return err
	}
	if err := s.settleInterrupted(ctx, ctx, id); err != nil {
		return err
	}
	held := spec
	if spec.OS != nil {
		// Shared from resolving the name until the record is set, so
		// RemoveBootSet cannot pass between the two (ADR 0063).
		defer s.catalog.HoldBootSet(spec.OS.BootSet)()
		if _, failure := s.bootSet(ctx, *spec.OS); failure != nil {
			return failure
		}
	} else {
		name, _, ok := s.kernels.resolve(spec.Kernel)
		if !ok {
			if spec.Kernel == "" {
				return fail(ErrPreconditionFailed, "the node offers no default kernel")
			}
			return fail(ErrInvalid, "kernel %q is not offered by the node", spec.Kernel)
		}
		held.Kernel = name
	}
	held.Ceiling = spec.Ceiling.OrElse(spec.Resources)
	if err := s.checkCeiling(held.Resources, held.Ceiling, spec.Ceiling != Resources{}); err != nil {
		return err
	}

	// A fence is made after the UID, the network and the disks are taken, so the
	// node that keeps none refuses before any of them is.
	if spec.Fenced && s.fences == nil {
		return fail(ErrUnsupported, "the node keeps no fences of Machines")
	}

	if spec.HostDirectory != nil {
		if !s.driver.Info().has(CapabilityHostDirectory) {
			return fail(ErrPreconditionFailed, "the Driver cannot give a Machine a host directory")
		}
		resolved, err := s.resolveHostDirectory(ctx, *spec.HostDirectory)
		if err != nil {
			return err
		}
		// Held until the record is set, so two Creates cannot both take
		// directories that overlap.
		s.hostDirMu.Lock()
		defer s.hostDirMu.Unlock()
		if err := s.refuseSharedDirectory(id, resolved); err != nil {
			return err
		}
		held.HostDirectory = &resolved
	}

	// An OS-form Machine's disks are drives of its boot, so it needs no hot-plug.
	if spec.OS == nil && len(spec.Disks) > 0 && !s.driver.Info().has(CapabilityDiskHotplug) {
		return fail(ErrUnsupported, "the Driver cannot hot-plug, so it cannot start a Machine with a disk")
	}

	if s.claims == nil && len(spec.Pod.claimVolumes()) > 0 {
		return fail(ErrUnsupported, "the node carries no claim volumes")
	}

	// Shared from Locate until the record is set, so RemoveImage cannot pass
	// between the two.
	var images []Layer
	if spec.Pod != nil {
		for _, v := range spec.Pod.Volumes {
			if v.Medium != VolumeImage {
				continue
			}
			if _, ok := (Machine{Images: images}).image(v.Image); ok {
				continue
			}
			defer s.catalog.HoldImage(v.Image)()
			located, err := s.locateImage(ctx, v.Image)
			if err != nil {
				if failure := (*Error)(nil); errors.As(err, &failure) && errors.Is(failure, ErrFailed) {
					return s.failCreate(ctx, id, request, spec, failure)
				}
				return err
			}
			images = append(images, Layer{Digest: string(v.Image), UUID: located.UUID})
		}
	} else if spec.OS == nil {
		defer s.catalog.HoldImage(spec.Image)()
		located, err := s.images.Locate(ctx, spec.Image)
		if err != nil {
			if errors.Is(err, ErrImageAbsent) {
				return fail(ErrNotFound, "image %s is not on the node", spec.Image)
			}
			return s.failCreate(ctx, id, request, spec, fail(ErrFailed, "locate image: %v", err))
		}
		if _, _, err := spec.runOn(spec.Image, located.Run); err != nil {
			return err
		}
	}
	var disks []DiskID
	for _, a := range spec.Disks {
		if _, err := s.disks.Locate(ctx, a.Disk); err != nil {
			if errors.Is(err, ErrDiskAbsent) {
				return fail(ErrNotFound, "disk %q is not held by the node", a.Disk)
			}
			return s.failCreate(ctx, id, request, spec, fail(ErrFailed, "locate disk %q: %v", a.Disk, err))
		}
		if err := s.checkMountable(ctx, a); err != nil {
			// An adapter failure is recorded under the request as locate is, so a
			// repeat answers the same; invalid and not found are not.
			if failure := (*Error)(nil); errors.As(err, &failure) && errors.Is(failure, ErrFailed) {
				return s.failCreate(ctx, id, request, spec, failure)
			}
			return err
		}
		disks = append(disks, a.Disk)
	}
	// The root disk's name is held with the attached disks, before its file is
	// published, so Delete disk cannot remove it between the two.
	if spec.OS == nil {
		disks = append(disks, RootDiskID(id))
	}
	if busy, holder, ok := s.claim(id, disks...); !ok {
		return fail(ErrPreconditionFailed, "disk %q is %s", busy, holderIs(holder))
	}
	t := &taken{id: id, slots: disks}

	uid, err := s.uids.AllocateMachine(id)
	if err != nil {
		s.giveUp(ctx, t, "")
		return err
	}
	t.uid = true

	identity, err := s.network.Allocate(ctx, id, Want{Addresses: spec.RequestedAddresses}, spec.RoutedPrefixes...)
	if errors.Is(err, ErrNoFreeAddress) {
		return fail(ErrPreconditionFailed, "%s", s.giveUp(ctx, t, fmt.Sprintf("allocate network: %v", err)))
	}
	// A routed prefix or a requested address the node refuses is the request's
	// fault, not a failure of the node, so it is answered as it is and not
	// recorded under the request (ADR 0061, ADR 0069).
	if refusal := (*Error)(nil); errors.As(err, &refusal) && (refusal.Kind == ErrInvalid || refusal.Kind == ErrConflict) {
		if reason := s.giveUp(ctx, t, refusal.Reason); reason != refusal.Reason {
			return fail(ErrFailed, "%s", reason)
		}
		return refusal
	}
	if err != nil {
		return s.failCreate(ctx, id, request, spec, fail(ErrFailed, "%s", s.giveUp(ctx, t, fmt.Sprintf("allocate network: %v", err))))
	}
	t.network = true
	owner := DiskOwner{ID: id, UID: uid, GID: uid, ProjectQuota: spec.Pod != nil}
	var root DiskID
	var uuid string
	attached := disks
	if spec.OS == nil {
		root, uuid, err = s.disks.CreateRoot(ctx, owner, spec.RootDiskBytes)
		if err != nil {
			return s.failCreate(ctx, id, request, spec, fail(ErrFailed, "%s", s.giveUp(ctx, t, fmt.Sprintf("create root disk: %v", err))))
		}
		t.root = root
		// The root disk was made the Machine's own, so only the others are given.
		attached = disks[:len(disks)-1]
	}
	// The attached disks are the Machine's before any Driver opens them
	// (ADR 0038). A give that fails has given its own back.
	if err := s.give(ctx, owner, attached...); err != nil {
		return s.failCreate(ctx, id, request, spec, fail(ErrFailed, "%s", s.giveUp(ctx, t, err.Error())))
	}
	t.given = attached
	if spec.Fenced {
		if err := s.fences.Enrol(ctx, id); err != nil {
			return s.failCreate(ctx, id, request, spec, fail(ErrFailed, "%s", s.giveUp(ctx, t, fmt.Sprintf("make the Machine's fence: %v", err))))
		}
		t.fence = true
	}
	m := Machine{ID: id, State: StateCreated, Spec: held, RootDisk: root, RootDiskUUID: uuid, User: User{UID: uid, GID: uid}, Network: identity, Images: images}
	rec := &Record{ID: id, Request: Request{ID: request, Spec: spec}}
	if err := s.store.Save(ctx, Record{ID: id, Machine: &m, Request: rec.Request}); err != nil {
		return s.failCreate(ctx, id, request, spec, fail(ErrFailed, "%s", s.giveUp(ctx, t, fmt.Sprintf("record the Machine: %v", err))))
	}
	s.mu.Lock()
	s.records[id] = rec
	s.mu.Unlock()
	s.setMachine(rec, &m)
	return nil
}

func validateCreate(id MachineID, request RequestID, spec Spec, limits DriverLimits) error {
	idErr := CheckMachineID(id)
	switch {
	case id == "":
		return fail(ErrInvalid, "the Machine identifier is empty")
	case idErr != nil:
		return fail(ErrInvalid, "the Machine identifier: %v", idErr)
	case request == "":
		return fail(ErrInvalid, "the request ID is empty")
	case spec.OS == nil && spec.Pod == nil && spec.Image == "":
		return fail(ErrInvalid, "the image digest is empty")
	case spec.Resources.VCPUs == 0 || spec.Resources.MemoryBytes == 0:
		return fail(ErrInvalid, "the Machine needs at least one vCPU and some memory")
	case spec.OS == nil && spec.Pod == nil && spec.RootDiskBytes == 0:
		return fail(ErrInvalid, "the root disk size is zero")
	}
	if spec.OS != nil && spec.Pod != nil {
		return fail(ErrInvalid, "os_boot: a Pod-form Machine has none")
	}
	if spec.OS != nil {
		if err := spec.validateOS(limits); err != nil {
			return err
		}
	}
	if err := ValidateRoutedPrefixes(spec.RoutedPrefixes); err != nil {
		return err
	}
	if err := ValidateRequestedAddresses(spec.RequestedAddresses); err != nil {
		return err
	}
	if err := validateAnnotations(spec.Annotations); err != nil {
		return err
	}
	if err := spec.checkHostDirectory(); err != nil {
		return err
	}
	if spec.Cgroup != "" {
		if _, err := CgroupPath(spec.Cgroup); err != nil {
			return fail(ErrInvalid, "cgroup: %v", err)
		}
	}
	seen := make(map[DiskID]bool)
	mounts := make(map[string]bool)
	for _, a := range spec.Disks {
		if !ValidDiskID(a.Disk) {
			return invalidDisk(a.Disk)
		}
		if seen[a.Disk] {
			return fail(ErrInvalid, "disk %q is listed twice", a.Disk)
		}
		seen[a.Disk] = true
		if err := checkMountPath(a.MountPath); err != nil {
			return err
		}
		if a.MountPath != "" {
			if mounts[a.MountPath] {
				return fail(ErrInvalid, "mount path %q is given twice", a.MountPath)
			}
			mounts[a.MountPath] = true
		}
	}
	if err := spec.Policy.validate(); err != nil {
		return fail(ErrInvalid, "network policy: %v", err)
	}
	if spec.OS != nil {
		return nil
	}
	if spec.Pod != nil {
		return spec.validatePod()
	}
	return spec.validateRun()
}

// failCreate records a failed Create under its request ID, so that a repeat
// returns the same outcome, and returns it. No Machine exists after it.
func (s *service) failCreate(ctx context.Context, id MachineID, request RequestID, spec Spec, failure *Error) error {
	ctx, cancel := s.compensating(ctx)
	defer cancel()
	rec := &Record{ID: id, Request: Request{ID: request, Spec: spec, Failure: failure, FailedAt: s.clock.Now()}}
	s.mu.Lock()
	s.records[id] = rec
	s.mu.Unlock()
	if err := s.store.Save(ctx, *rec); err != nil {
		return fail(ErrFailed, "%s; the failure could not be recorded: %v", failure.Reason, err)
	}
	return failure
}

func (s *service) Start(ctx context.Context, id MachineID) error {
	return s.start(ctx, id, nil, nil, false)
}

func (s *service) StartWith(ctx context.Context, id MachineID, update RunUpdate) error {
	return s.start(ctx, id, &update, nil, false)
}

func (s *service) StartWithHardware(ctx context.Context, id MachineID, update *RunUpdate, hardware Hardware) error {
	return s.start(ctx, id, update, &hardware, false)
}

// start boots the Machine. A non-nil update replaces the Machine's env and
// files in its record after the checks that refuse a start and before the
// boot, so a boot that fails leaves the new values for the next start (ADR
// 0052).
//
// A restarting start is the restart of a Machine with RestartOnBoot that Restore
// marked (ADR 0062): it does nothing unless the mark still stands, and a
// failure that is not a refusal of the permit is recorded as the restart's.
func (s *service) start(ctx context.Context, id MachineID, update *RunUpdate, hardware *Hardware, restarting bool) (err error) {
	defer s.lock(id)()
	// The wait for the guest's boot is part of the call, so the bound adds it.
	ctx, cancel := s.accepted(ctx, s.bootTimeout)
	defer cancel()
	// permitRefused is set when the Start Permitter refuses: the restart then
	// stays pending for the next arming.
	permitRefused := false
	rec, err := s.machine(id)
	if err != nil {
		return err
	}
	if restarting {
		if m := rec.Machine; !m.RestartPending || !m.RestartOnBoot || (m.State != StateCreated && m.State != StateStopped) {
			return nil
		}
		defer func() {
			if err != nil && !permitRefused {
				err = s.restartFailed(ctx, rec, err)
			}
		}()
	}
	if update != nil {
		if err := update.validate(); err != nil {
			return err
		}
	}
	m := *rec.Machine
	switch m.State {
	case StateRunning:
		// A repeat of the Start that booted the Machine carries the values it holds.
		if update != nil && !update.equal(m.Spec) {
			return fail(ErrPreconditionFailed, "Machine %q is Running; env and files change at a start from Created or Stopped", id)
		}
		if hardware != nil && *hardware != m.Hardware {
			return fail(ErrPreconditionFailed, "Machine %q is Running; its hardware changes at a start from Created or Stopped", id)
		}
		return nil
	case StateCreated, StateStopped:
	default:
		return fail(ErrPreconditionFailed, "Machine %q is %s; start needs Created or Stopped", id, m.State)
	}

	var kernel KernelFile
	var set BootSet
	if m.OS != nil {
		if update != nil {
			return fail(ErrInvalid, "a run update sets env and files, and an OS-form Machine has none")
		}
		var err error
		switch set, err = s.catalog.ResolveBootSet(ctx, m.OS.BootSet); {
		case errors.Is(err, ErrBootSetAbsent):
			return fail(ErrPreconditionFailed, "boot set %q is not offered by the node", m.OS.BootSet)
		case err != nil:
			return fail(ErrFailed, "read boot set %q: %v", m.OS.BootSet, err)
		}
		if err := s.checkBootSet(m.OS.BootSet, set); err != nil {
			return err
		}
		kernel = set.Kernel
	} else {
		var ok bool
		if _, kernel, ok = s.kernels.resolve(m.Kernel); !ok {
			return fail(ErrPreconditionFailed, "kernel %q is not offered by the node", cmp.Or(m.Kernel, s.kernels.Default))
		}
	}
	if err := s.recheckHostDirectory(ctx, m); err != nil {
		return err
	}
	if hardware != nil && hardware.NestedVirtualization && !s.driver.Info().has(CapabilityNestedVirtualization) {
		return fail(ErrUnsupported, "the Driver %s cannot give nested virtualization", s.driver.Info().Name)
	}
	if err := s.permitter.PermitStart(ctx, id); err != nil {
		permitRefused = true
		return fail(ErrPreconditionFailed, "starting is not permitted: %v", err)
	}
	claims, err := s.takeClaims(ctx, m)
	if err != nil {
		return err
	}
	defer claims.close()
	// What is recorded before the boot: the new env and files, the end of a
	// pending restart, and for a Machine with RestartOnBoot the boot this start
	// begins in, so that a host that goes down during it is seen to (ADR 0062).
	next := m.clone()
	if update != nil {
		next.Env, next.Files = cloneNonEmpty(update.Env), cloneFiles(update.Files)
	}
	if hardware != nil {
		next.Hardware = *hardware
	}
	next.RestartPending = false
	if boot := s.bootID(); next.RestartOnBoot && boot != "" {
		next.StartedInBoot = boot
	}
	if update != nil || next.Hardware != m.Hardware || next.RestartPending != m.RestartPending || next.StartedInBoot != m.StartedInBoot {
		if err := s.record(ctx, rec, next); err != nil {
			return fail(ErrFailed, "record the start: %v", err)
		}
		m = next
	}
	// The guest reports the user it resolved and what its agent serves, which
	// the Machine records.
	var booted GuestBooted
	images := m.Images
	plan := bootPlan{
		machine: m,
		kernel:  kernel,
		claims:  claims,
		describe: func(ctx context.Context, boot BootSpec) (ProcessDescription, error) {
			return s.driver.Describe(ctx, id, boot)
		},
		vmm: func(ctx context.Context, boot BootSpec) error { return s.driver.Boot(ctx, id, boot) },
		// The guest waits for this description before it does anything else, and
		// Boot returns when the entrypoint runs, so nothing is Running before then.
		// The Machine's lock is held meanwhile, so a repeated Start waits for the
		// outcome of this one.
		guest: func(ctx context.Context, image LocatedImage) error {
			if len(m.Disks) > 0 || len(m.Layers) > 0 || len(m.Images) > 0 || m.SharedMemoryBytes > 0 {
				// A find reaches the agent only once it listens, which Boot
				// waits for itself.
				if err := s.awaitAgent(ctx, id); err != nil {
					return err
				}
			}
			for _, a := range m.Disks {
				if err := s.plugAtStart(ctx, id, a); err != nil {
					return err
				}
			}
			if err := s.plugLayersAtStart(ctx, m); err != nil {
				return err
			}
			if m.SharedMemoryBytes > 0 {
				if err := s.driver.AttachSharedMemory(ctx, id); err != nil {
					return fmt.Errorf("attach the shared memory: %w", err)
				}
				if err := s.guest.FindSharedMemory(ctx, id); err != nil {
					return fmt.Errorf("the guest could not find the shared memory: %w", err)
				}
			}
			description := GuestBoot{RootDiskUUID: m.RootDiskUUID, Network: m.Network.guestNetwork(), HostDirectory: m.HostDirectory, Clock: s.clock}
			if m.Pod != nil {
				// A Pod-form guest boots from its root disk alone, and runs nothing
				// until a container is created in it.
				refreshed, err := s.plugImagesAtStart(ctx, m)
				if err != nil {
					return err
				}
				images = refreshed.Images
				if description.Pod, err = refreshed.guestPod(claims); err != nil {
					return err
				}
			} else {
				run, user, err := m.Spec.runOn(m.Image, image.Run)
				if err != nil {
					return err
				}
				description.ImageUUID, description.Run, description.User, description.Files, description.Probes = image.UUID, run, user, m.Files, m.Probes
			}
			answer, err := s.guest.Boot(ctx, id, description)
			if err != nil {
				return fmt.Errorf("send the boot description to the guest: %w", err)
			}
			booted = answer
			// A container deleted while the Machine was not running left its writable
			// layer on the root disk; the guest removes it before a container of the
			// same name can be made.
			for _, name := range m.DeletedLayers {
				if err := s.guest.DeleteContainer(ctx, id, name); err != nil && !errors.Is(err, ErrContainerAbsent) {
					return fmt.Errorf("remove the writable layer of deleted container %q: %w", name, err)
				}
			}
			// The agent has mounted the disks. A disk grown while the Machine was
			// not running has a device larger than its filesystem, and the guest
			// grows the filesystem to the device (ADR 0055); one already that size
			// is left as it is.
			for _, a := range m.Disks {
				if a.MountPath == "" || a.ReadOnly {
					continue
				}
				if _, err := s.guest.GrowDisk(ctx, id, a.Disk); err != nil {
					return fmt.Errorf("grow the filesystem of disk %q to its device: %w", a.Disk, err)
				}
			}
			return nil
		},
		guestWhile: "booting",
	}
	if m.OS != nil {
		// No agent answers, so the boot ends when the VMM's VM runs.
		plan.initrd, plan.guest = set.Initrd, nil
	}
	res := s.bringUp(ctx, plan)
	if res.failure != nil {
		if !res.begun.vmm {
			// No VMM process began, so the Machine keeps its state, and with it
			// no start in a boot.
			if m.StartedInBoot != "" {
				if err := s.commit(ctx, rec, m); err != nil {
					return fail(ErrFailed, "%s; the start could not be unrecorded: %v", res.reason(), err)
				}
			}
			return fail(res.failure.Kind, "%s", res.reason())
		}
		return s.bootFailed(ctx, rec, res)
	}

	next = m.clone()
	next.DeletedLayers = nil
	next.State = StateRunning
	next.BootMemoryBytes = m.Resources.MemoryBytes
	next.KernelDigest = res.kernelDigest
	next.VMMVersion = s.driver.Info().Version
	next.beginRun()
	next.Entrypoint = booted.Entrypoint
	if m.OS == nil {
		// An OS-form Machine has no agent to answer.
		next.Agent = booted.Agent.clone()
	}
	next.Images = images
	next.FailureReason = ""
	next.FenceLapsedAt = time.Time{}
	next.EntrypointEnd = nil
	if err := s.commit(ctx, rec, next); err != nil {
		return s.unrecorded(rec, err)
	}
	return nil
}

// bootDevices lists a Machine's block devices in boot order: its image
// read-only, then its root disk. It returns the image as the node holds it,
// whose UUID and run configuration the guest is told. Every other disk reaches
// a started VMM by hot-plug (ADR 0041).
func (s *service) bootDevices(ctx context.Context, m Machine) ([]BlockDevice, LocatedImage, error) {
	if m.OS != nil {
		// An OS-form Machine has no image and no root disk: its disks are its
		// drives, in attachment order (ADR 0058).
		devices, err := s.diskDevices(ctx, m.Disks...)
		return devices, LocatedImage{}, err
	}
	if m.Pod != nil {
		// A Pod-form guest boots from its root disk alone (ADR 0193): its images
		// are drives of the VMM after it, hot-plugged as layers are.
		devices, err := s.diskDevices(ctx, DiskAttachment{Disk: m.RootDisk})
		return devices, LocatedImage{}, err
	}
	located, err := s.images.Locate(ctx, m.Image)
	if err != nil {
		return nil, LocatedImage{}, locateFailure(err, ErrImageAbsent, "image %s", m.Image)
	}
	root, err := s.diskDevices(ctx, DiskAttachment{Disk: m.RootDisk})
	if err != nil {
		return nil, LocatedImage{}, err
	}
	return append([]BlockDevice{{Path: located.Path, ReadOnly: true}}, root...), located, nil
}

// diskDevices locates the files of disks as the block devices a VMM is given.
func (s *service) diskDevices(ctx context.Context, attached ...DiskAttachment) ([]BlockDevice, error) {
	var devices []BlockDevice
	for _, a := range attached {
		path, err := s.disks.Locate(ctx, a.Disk)
		if err != nil {
			return nil, locateFailure(err, ErrDiskAbsent, "disk %q", a.Disk)
		}
		devices = append(devices, BlockDevice{Disk: a.Disk, Path: path, ReadOnly: a.ReadOnly})
	}
	return devices, nil
}

// agentPoll is how long awaitAgent waits between two asks of a guest that has
// not answered.
const agentPoll = 100 * time.Millisecond

// awaitAgent asks the guest until the agent answers, or until the context ends,
// which is the boot timeout's.
func (s *service) awaitAgent(ctx context.Context, id MachineID) error {
	for {
		err := s.guest.Health(ctx, id)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for the Guest Agent: %w", err)
		case <-time.After(agentPoll):
		}
	}
}

// plugAtStart puts a disk the Machine names on the VMM Start has booted and has
// the guest find it, so the guest records it under its ID (ADR 0041). A failure
// names the disk; the caller ends the VMM.
func (s *service) plugAtStart(ctx context.Context, id MachineID, a DiskAttachment) error {
	devices, err := s.diskDevices(ctx, a)
	if err != nil {
		return err
	}
	if err := s.driver.AttachDisk(ctx, id, devices[0]); err != nil {
		return fmt.Errorf("attach disk %q: %w", a.Disk, err)
	}
	if err := s.guest.FindDisk(ctx, id, a); err != nil {
		return fmt.Errorf("the guest could not find disk %q: %w", a.Disk, err)
	}
	return nil
}

func locateFailure(err, absent error, what string, args ...any) error {
	what = fmt.Sprintf(what, args...)
	if errors.Is(err, absent) {
		return fail(ErrPreconditionFailed, "%s is not on the node", what)
	}
	return fail(ErrFailed, "locate %s: %v", what, err)
}

// bootFailed ends a boot that began and failed, after the pipeline ended the
// VMM: the Machine is Stopped with the reason, or Faulted if the VMM or its
// network could not be removed.
func (s *service) bootFailed(ctx context.Context, rec *Record, boot bootResult) error {
	ctx, cancel := s.compensating(ctx)
	defer cancel()
	next := rec.Machine.clone()
	next.State = StateStopped
	next.FailureReason = "boot failed: " + boot.reason()
	next.EntrypointEnd = nil
	if boot.endErr != nil || boot.withdrawErr != nil {
		next.State = StateFaulted
		next.EndPending = boot.endErr != nil
	}
	if err := s.commit(ctx, rec, next); err != nil {
		return s.unrecorded(rec, err)
	}
	return fail(ErrFailed, "%s", next.FailureReason)
}

// restartFailed records that the restart of a Machine failed: it stays as it is
// with the reason, and the restart is not retried (ADR 0062). It returns err.
func (s *service) restartFailed(ctx context.Context, rec *Record, err error) error {
	ctx, cancel := s.compensating(ctx)
	defer cancel()
	next := rec.Machine.clone()
	next.RestartPending = false
	if next.State == StateCreated {
		next.State = StateStopped
	}
	next.FailureReason = "the restart after the host's boot changed failed: " + err.Error()
	if cerr := s.commit(ctx, rec, next); cerr != nil {
		return fail(ErrFailed, "%v; the failure of the restart could not be recorded: %v", err, cerr)
	}
	return err
}

func (s *service) Stop(ctx context.Context, id MachineID, grace time.Duration) error {
	return s.stop(ctx, id, grace, true)
}

func (s *service) ForceStop(ctx context.Context, id MachineID) error {
	return s.stop(ctx, id, 0, false)
}

// reasonExpiryPassed begins the reason of a Machine whose VMM the fencing expiry
// ended, where the expiry did not settle the Machine itself.
const reasonExpiryPassed = "the fencing expiry passed"

// Expire implements Service. A VMM that Watch goes on to end already is left to
// it, and one whose record cannot be read has no mark to set, so that the
// deadline alone goes on to end it. A Machine that may start again, since the
// deadline has been renewed meanwhile, is left to the look for ended VMMs.
func (s *service) Expire(ctx context.Context, id MachineID, endBy time.Time) bool {
	unlock, ok := s.tryLock(id)
	if !ok {
		return false
	}
	defer unlock()
	if s.permitter.PermitStart(ctx, id) == nil {
		return true
	}
	ctx, cancel := s.accepted(ctx, 0)
	defer cancel()
	rec, err := s.machine(id)
	if err != nil {
		return true // Deleted since.
	}
	m := *rec.Machine
	if m.EndPending || m.State == StateCreated || m.State == StateStopped {
		return true
	}
	ending, cancelEnding := context.WithDeadline(ctx, endBy)
	defer cancelEnding()
	err = s.supervisor.Terminate(ending, id)
	switch {
	case err == nil:
		err = s.stopped(ctx, id, rec)
	case rec.Unreadable == "":
		next := m.clone()
		next.State, next.EndPending = StateFaulted, true
		next.FailureReason = reasonExpiryPassed + vmmNotGone + err.Error()
		if cerr := s.commit(ctx, rec, next); cerr != nil {
			// Held in memory, so that Watch goes on with it.
			s.setMachine(rec, &next)
			err = errors.Join(err, cerr)
		}
	}
	if err != nil {
		slog.Warn("a Machine is not stopped at the fencing expiry", "machine", id, "error", err)
	}
	return true
}

// stop ends a Machine's VMM, asking the guest first only when graceful.
func (s *service) stop(ctx context.Context, id MachineID, grace time.Duration, graceful bool) error {
	// A Stop with a grace holds the Machine for as long as it waits for the
	// guest, so one with none ends that wait before it takes its turn (ADR 0245).
	var cut <-chan struct{}
	if grace <= 0 {
		s.endStopWaits(id)
	} else {
		cut = s.stopWait(id)
	}
	defer s.lockToStop(id)()
	ctx, cancel := s.accepted(ctx, grace)
	defer cancel()
	rec, err := s.machine(id)
	if err != nil {
		return err
	}
	m := *rec.Machine
	if m.State == StateCreated || m.State == StateStopped {
		if m.RestartPending {
			// A Stop is asked after the Machine last ran: it is not restarted (ADR 0062).
			next := m.clone()
			next.RestartPending = false
			if err := s.commit(ctx, rec, next); err != nil {
				return fail(ErrFailed, "record the stop: %v", err)
			}
		}
		return nil
	}

	// A guest cannot be trusted to stop, so its answer to the request does not
	// decide the outcome: the VMM is ended either way.
	if graceful {
		asking, done := context.WithCancel(ctx)
		defer done()
		go func() {
			select {
			case <-cut:
				done()
			case <-asking.Done():
			}
		}()
		s.askGuest(asking, id, grace, m.State == StatePaused || m.OS != nil)
	}
	if err := s.supervisor.Terminate(ctx, id); err != nil {
		if errors.Is(err, ErrNotAttempted) {
			return fail(ErrFailed, "the stop never began: %v", err)
		}
		next := m.clone()
		next.State, next.EndPending = StateFaulted, true
		next.FailureReason = "a stop began" + vmmNotGone + err.Error()
		if err := s.commit(ctx, rec, next); err != nil {
			return s.unrecorded(rec, err)
		}
		return fail(ErrFailed, "%s", next.FailureReason)
	}

	return s.stopped(ctx, id, rec)
}

// stopWait answers the channel that is closed when the graceful stops of id
// are to wait no longer.
func (s *service) stopWait(id MachineID) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopWaits == nil {
		s.stopWaits = map[MachineID]chan struct{}{}
	}
	if s.stopWaits[id] == nil {
		s.stopWaits[id] = make(chan struct{})
	}
	return s.stopWaits[id]
}

// endStopWaits closes what stopWait answered for id.
func (s *service) endStopWaits(id MachineID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if wait := s.stopWaits[id]; wait != nil {
		close(wait)
		delete(s.stopWaits, id)
	}
}

// stopped records the Machine, whose VMM has ended, as Stopped once its tap has
// gone (ADR 0011).
func (s *service) stopped(ctx context.Context, id MachineID, rec *Record) error {
	next := rec.Machine.clone()
	next.State = StateStopped
	// The VMM is gone by now; what it ended for stays.
	next.FailureReason, _, _ = strings.Cut(next.FailureReason, vmmNotGone)
	s.dropSharedMemory(id)
	if err := s.network.Withdraw(ctx, id); err != nil {
		next.State = StateFaulted
		next.FailureReason = fmt.Sprintf("the VMM ended and the network could not be removed: %v", err)
	}
	if err := s.commit(ctx, rec, next); err != nil {
		return s.unrecorded(rec, err)
	}
	if next.State == StateFaulted {
		return fail(ErrFailed, "%s", next.FailureReason)
	}
	return nil
}

// vmmNotGone is what the reason of a Machine says, before Terminate's error,
// while its VMM is still to end.
const vmmNotGone = "; the VMM is not gone yet: "

// vacate makes next, a Machine whose supervisor is gone, Stopped once its VMM is
// gone too and its tap has been removed. ended is what Terminate said of the VMM,
// which can outlive its supervisor (ADR 0226 item 4): while it does, the Machine
// keeps all it holds and is Faulted until a later pass of Watch ends the VMM.
// next carries the reason the VMM ended for.
func (s *service) vacate(ctx context.Context, next *Machine, ended error) {
	next.State = StateStopped
	if ended != nil {
		next.State, next.EndPending = StateFaulted, true
		next.FailureReason += vmmNotGone + ended.Error()
		return
	}
	s.dropSharedMemory(next.ID)
	if err := s.network.Withdraw(ctx, next.ID); err != nil {
		next.State = StateFaulted
		next.FailureReason += fmt.Sprintf("; the network could not be removed: %v", err)
	}
}

// vmmPoll is how often a stop looks for the end of the VMM.
const vmmPoll = 50 * time.Millisecond

// askGuest asks the guest to stop through its agent, which applies the
// Termination rule whatever the VMM and the guest kernel (ADR 0018), and waits
// up to grace for the VMM to end. The call to the agent is bounded by the
// grace, so nothing here outlasts it. Any outcome of that call but success,
// and the cases where the agent is not asked (no grace, noAgent for a Paused
// guest that cannot run it or an OS form that has none), fall back to the
// Driver's own request with what is left of the grace; a Driver that did not
// confirm the end is followed by a wait for the VMM until the deadline.
// Nothing here decides the outcome: the caller ends the VMM either way.
func (s *service) askGuest(ctx context.Context, id MachineID, grace time.Duration, noAgent bool) {
	deadline := time.Now().Add(grace)
	waitCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if grace > 0 && !noAgent {
		if err := s.guest.Terminate(waitCtx, id); err == nil {
			s.awaitVMMEnd(waitCtx, id)
			return
		}
	}
	if err := s.driver.Shutdown(ctx, id, max(time.Until(deadline), 0)); err != nil {
		s.awaitVMMEnd(waitCtx, id)
	}
}

// awaitVMMEnd returns when the Machine has no supervisor, which ends with its
// VMM, or when ctx ends.
func (s *service) awaitVMMEnd(ctx context.Context, id MachineID) {
	tick := time.NewTicker(vmmPoll)
	defer tick.Stop()
	for {
		if live, err := s.supervisor.Live(ctx); err == nil && !slices.Contains(live, id) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (s *service) Pause(ctx context.Context, id MachineID) error {
	caller := ctx
	return s.move(ctx, id, "pause", StateRunning, StatePaused, func(ctx context.Context, m Machine) error {
		if err := s.requireFound(id); err != nil {
			return err
		}
		return s.pauseVM(ctx, caller, m)
	})
}

func (s *service) Resume(ctx context.Context, id MachineID) error {
	return s.move(ctx, id, "resume", StatePaused, StateRunning, s.resumeVM)
}

// move takes a Machine from one state to the other through the Driver.
// Already being in the target state succeeds; a failure leaves the state it
// was in.
func (s *service) move(ctx context.Context, id MachineID, call string, from, to State, effect func(context.Context, Machine) error) error {
	defer s.lock(id)()
	ctx, cancel := s.accepted(ctx, 0)
	defer cancel()
	rec, err := s.machine(id)
	if err != nil {
		return err
	}
	switch rec.Machine.State {
	case to:
		return nil
	case from:
	default:
		return fail(ErrPreconditionFailed, "Machine %q is %s; %s needs %s", id, rec.Machine.State, call, from)
	}
	if err := effect(ctx, *rec.Machine); err != nil {
		return fail(ErrFailed, "%s: %v", call, err)
	}
	next := rec.Machine.clone()
	next.State = to
	if err := s.commit(ctx, rec, next); err != nil {
		return s.unrecorded(rec, err)
	}
	return nil
}

func (s *service) Delete(ctx context.Context, id MachineID) error {
	defer s.lock(id)()
	ctx, cancel := s.accepted(ctx, 0)
	defer cancel()
	rec, err := s.machine(id)
	if err != nil {
		return nil
	}
	switch rec.Machine.State {
	case StateRunning, StatePaused:
		return fail(ErrPreconditionFailed, "Machine %q is %s; delete needs Created, Stopped or Faulted", id, rec.Machine.State)
	}
	if rec.Machine.RestartPending && rec.Unreadable == "" {
		// Before anything that can fail: a Machine a client asked to delete is
		// not restarted (ADR 0062).
		next := rec.Machine.clone()
		next.RestartPending = false
		if err := s.commit(ctx, rec, next); err != nil {
			return fail(ErrFailed, "record the delete: %v", err)
		}
	}
	// Whatever the state says, nothing is released before the VMM has ended.
	if err := s.supervisor.Terminate(ctx, id); err != nil {
		if !rec.Machine.EndPending && rec.Unreadable == "" && !errors.Is(err, ErrNotAttempted) {
			next := rec.Machine.clone()
			next.EndPending = true
			if next.State != StateFaulted {
				next.State, next.FailureReason = StateFaulted, "a delete began"+vmmNotGone+err.Error()
			}
			if cerr := s.commit(ctx, rec, next); cerr != nil {
				return s.unrecorded(rec, cerr)
			}
		}
		return fail(ErrFailed, "the VMM of Machine %q could not be ended: %v", id, err)
	}
	return s.remove(ctx, id, rec, nil)
}

// remove releases everything the Machine, whose VMM has ended, holds, and
// removes its record. A failed attempt to keep replaces it, so that a repeat of
// the call that made the Machine still answers its failure.
func (s *service) remove(ctx context.Context, id MachineID, rec *Record, keep *Request) error {
	if err := s.network.Release(ctx, id); err != nil {
		return fail(ErrFailed, "release the network: %v", err)
	}
	// The attached disks outlive the Machine and are micad's again.
	for _, a := range rec.Machine.Disks {
		if err := s.reclaim(ctx, a.Disk); err != nil {
			return fail(ErrFailed, "%v", err)
		}
	}
	// A Machine restored from an unreadable record has no root disk name:
	// the disk file is left for the operator, since naming one to remove
	// would be a guess.
	if rec.Machine.RootDisk != "" {
		if err := s.disks.Remove(ctx, rec.Machine.RootDisk); err != nil {
			return fail(ErrFailed, "remove the root disk: %v", err)
		}
	}
	// Last of the host's state, so that a failure keeps the record and the
	// Machine's identifier, and a repeat removes the directory again.
	if err := s.supervisor.RemoveState(ctx, id); err != nil {
		return fail(ErrFailed, "%v", err)
	}
	if err := s.releaseSharedMemory(id); err != nil {
		return fail(ErrFailed, "%v", err)
	}
	var attempt *Record
	if keep != nil {
		attempt = &Record{ID: id, Request: *keep}
		if err := s.store.Save(ctx, *attempt); err != nil {
			return fail(ErrFailed, "replace the record: %v", err)
		}
	} else if err := s.store.Remove(ctx, id); err != nil {
		return fail(ErrFailed, "remove the record: %v", err)
	}
	s.mu.Lock()
	if attempt != nil {
		s.records[id] = attempt
	} else {
		delete(s.records, id)
	}
	delete(s.held, rec.Machine.RootDisk)
	for _, a := range rec.Machine.Disks {
		delete(s.held, a.Disk)
	}
	s.uids.ReleaseMachine(id)
	s.mu.Unlock()
	s.execs.drop(id)
	// The Machine's lock is still held, so this follows every event of its
	// states, and a watcher that sees it finds the Machine gone from List.
	s.events.Deleted(id)
	if rec.Machine.Fenced && s.fences != nil {
		// After the record: a failure here leaves a fence no Machine has,
		// which a Machine created under the name replaces (Enrol).
		if err := s.fences.Release(ctx, id); err != nil {
			return fail(ErrFailed, "the Machine is deleted; its fence could not be removed: %v", err)
		}
	}
	return nil
}
