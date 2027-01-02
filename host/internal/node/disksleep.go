package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// errNotAsleep is a VM that cannot be moved to the node's disk because it is
// not paused in memory.
var errNotAsleep = errors.New("the VM is not paused in memory")

// errVMMReplaced is a VM the node agent does not move to the node's disk,
// since the node would refuse to restore it (ADR 0211).
var errVMMReplaced = errors.New("the VM stays in memory")

// ErrResizeRefused is a resize the API server refused as invalid, such as one
// that would change the Pod's QoS class; asking again is refused again.
var ErrResizeRefused = errors.New("the API server refused the resize")

// PodResizer changes the memory request of a Pod's container in place, by
// the Pod's resize subresource, and makes a Sandbox Suspended, as the node
// agent's own ServiceAccount (ADR 0167 items 3 to 5).
type PodResizer interface {
	ResizeMemory(ctx context.Context, namespace, name, container string, request resource.Quantity) error
	SuspendSandbox(ctx context.Context, ref nodeapi.Sandbox) error
}

// snapshotID answers the identifier of the snapshot a container's VM goes
// to the node's disk as, and restoredID the Machine its next restore makes;
// both count the container's restores, so each is new.
func snapshotID(c *container) string { return c.ID + "-s" + strconv.Itoa(c.Restores) }
func restoredID(c *container) string { return c.ID + "-r" + strconv.Itoa(c.Restores) }

// attemptID answers a request id for one attempt at a call: micad answers a
// repeated request id with its first outcome, a failure included, so each
// attempt takes its own.
func attemptID(prefix string) string {
	return prefix + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
}

// onDisk answers what put target's VM to sleep on the node's disk, and
// whether it sleeps there; a VM awake gets the Machine its records name.
// The caller holds target's turning lock.
func (s *Shim) onDisk(target *vm) (sleepCause, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.recs.Containers[target.key]
	if !ok {
		return sleepCause{}, false
	}
	if c.Disk == nil {
		target.machineID = c.MachineID
		return sleepCause{}, false
	}
	return sleepCause{since: c.Disk.Since, cause: c.Disk.Cause, reason: ReasonNodeSnapshot}, true
}

// sleepToDisk moves a container's VM that is paused in memory to the
// node's disk: a snapshot of its Machine, recorded before the Machine is
// stopped and deleted, so the VMM's memory is freed and the container is not
// taken as ended. It answers the memory the VM held. Each move is measured
// on SleepDuration; a VM not paused in memory, or that something else turns,
// is no move and is not. A VM whose snapshot the node would refuse to restore is errVMMReplaced and stays.
func (s *Shim) sleepToDisk(ctx context.Context, key, cause string) (_ uint64, err error) {
	unlock, ok := s.sleep.tryTurning(key)
	if !ok {
		return 0, fmt.Errorf("%w: it is being turned", errNotAsleep)
	}
	defer unlock()
	start := time.Now()
	defer func() {
		if !errors.Is(err, errNotAsleep) && !errors.Is(err, errVMMReplaced) {
			s.recordSleep(ctx, ReasonNodeSnapshot, start, err)
		}
	}()
	s.mu.Lock()
	c, ok := s.recs.Containers[key]
	if !ok || c.Kind != kindSandbox || c.Proc.Status != statusRunning || c.Disk != nil {
		s.mu.Unlock()
		return 0, errNotAsleep
	}
	runtime, machineID, snapID := s.runtimes[c.Handler], c.MachineID, snapshotID(c)
	s.mu.Unlock()

	resp, err := runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: machineID})
	if err != nil {
		return 0, &runtimeCallError{"inspect", err}
	}
	m := resp.GetMachine()
	if m.GetState() != v1alpha2.MachineState_MACHINE_STATE_PAUSED {
		return 0, fmt.Errorf("%w: it is %s", errNotAsleep, stateWord(m.GetState()))
	}
	if why := vmmReplaced(m); why != "" {
		return 0, fmt.Errorf("%w: %s", errVMMReplaced, why)
	}
	var policy []byte
	if m.GetNetworkPolicy() != nil {
		if policy, err = protojson.Marshal(m.GetNetworkPolicy()); err != nil {
			return 0, fmt.Errorf("encode the network policy: %w", err)
		}
	}
	snap, err := runtime.SnapshotMachine(ctx, &v1alpha2.SnapshotMachineRequest{SnapshotId: snapID, RequestId: attemptID("snapshot-" + snapID), MachineId: machineID})
	if err != nil {
		if v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT {
			// An attempt the records lost made it: it goes, and the next
			// pass snapshots again.
			if _, derr := runtime.DeleteSnapshot(ctx, &v1alpha2.DeleteSnapshotRequest{SnapshotId: snapID}); derr != nil {
				err = errors.Join(err, derr)
			}
		}
		return 0, &runtimeCallError{"snapshot", err}
	}
	ref := snapshotRef{ID: snapID, Digest: snap.GetDigest()}
	s.mu.Lock()
	cur, ok := s.recs.Containers[key]
	if !ok || cur.Proc.Status != statusRunning || cur.MachineID != machineID {
		s.mu.Unlock()
		_, derr := runtime.DeleteSnapshot(ctx, &v1alpha2.DeleteSnapshotRequest{SnapshotId: ref.ID, SnapshotDigest: ref.Digest})
		return 0, errors.Join(errNotAsleep, derr)
	}
	cur.Disk = &diskSleep{
		Snapshot: ref, Since: s.sleep.now(), Cause: cause,
		MemoryBytes: m.GetResources().GetMemoryBytes(), NetworkPolicy: policy,
	}
	switch {
	case cur.Memory != nil && cur.Memory.Grown:
		// The grow was taken: the Pod's spec requests the memory before
		// the shrink again, so its request is shrunk as for a VM new on
		// the disk.
		cur.Memory = nil
	case cur.Memory != nil:
		// A VM on the reserve whose grow was not asked or was refused
		// keeps its shrunk request, and holds the reserve no more.
		cur.Memory.Reserve, cur.Memory.Covered = 0, false
	}
	err = s.save()
	s.mu.Unlock()
	if err != nil {
		return 0, err
	}
	return m.GetResources().GetMemoryBytes(), s.endSnapshotted(ctx, key)
}

// endSnapshotted stops and deletes the Machine a container's VM was
// snapshotted from, then records it ended. The caller holds key's turning
// lock.
func (s *Shim) endSnapshotted(ctx context.Context, key string) error {
	s.mu.Lock()
	c, ok := s.recs.Containers[key]
	if !ok || c.Disk == nil || c.Disk.Ended {
		s.mu.Unlock()
		return nil
	}
	runtime, machineID := s.runtimes[c.Handler], c.MachineID
	s.mu.Unlock()
	if err := endMachine(ctx, runtime, machineID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.recs.Containers[key]; ok && cur.Disk != nil && cur.MachineID == machineID {
		cur.Disk.Ended = true
		return s.save()
	}
	return nil
}

// endMachine stops a Machine at once, its guest not asked, and deletes it;
// one already gone is ended.
func endMachine(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, machineID string) error {
	_, err := runtime.StopMachine(ctx, &v1alpha2.StopMachineRequest{MachineId: machineID, GracePeriod: durationpb.New(0)})
	if err != nil && v1alpha2.KindOf(err) != v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND {
		return &runtimeCallError{"stop", err}
	}
	_, err = runtime.DeleteMachine(ctx, &v1alpha2.DeleteMachineRequest{MachineId: machineID})
	if err != nil && v1alpha2.KindOf(err) != v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND {
		return &runtimeCallError{"delete", err}
	}
	return nil
}

// wakeFromDisk wakes target's VM when it sleeps on the node's disk and
// answers the Machine it runs as; nil, with target's Machine set to the one
// its records name, when it does not sleep there. The wake does not wait for
// the Pod's memory to grow back: the VM runs on the node's wake reserve
// meanwhile, and the DiskSleeper asks for the grow. The caller holds
// target's turning lock.
func (s *Shim) wakeFromDisk(ctx context.Context, target *vm) (*v1alpha2.Machine, error) {
	s.mu.Lock()
	c, ok := s.recs.Containers[target.key]
	if !ok || c.Disk == nil {
		if ok {
			target.machineID = c.MachineID
		}
		ended := ok && c.Suspended
		s.mu.Unlock()
		if ended {
			return nil, fmt.Errorf("%w: it was ended at its suspend", errNotAwake)
		}
		return nil, nil
	}
	if c.Proc.Status != statusRunning {
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: it is %s", errNotAwake, c.Proc.Status)
	}
	if c.Disk.Restoring == "" {
		c.Restores++
		c.Disk.Restoring = restoredID(c)
		if err := s.save(); err != nil {
			s.mu.Unlock()
			return nil, err
		}
	}
	runtime, snapshotted, disk := s.runtimes[c.Handler], c.MachineID, *c.Disk
	handler, cgroup, claims := c.Handler, c.CgroupPath, slices.Clone(c.Claims)
	s.mu.Unlock()

	if !disk.Ended {
		m, err := s.resumeSnapshotted(ctx, runtime, snapshotted)
		if err != nil || m != nil {
			if m != nil {
				err = s.woken(ctx, target, runtime, m, disk)
			}
			return m, err
		}
	}
	m, err := s.restoreFrom(ctx, runtime, disk, handler, cgroup, claims)
	if err != nil {
		return nil, err
	}
	return m, s.woken(ctx, target, runtime, m, disk)
}

// resumeSnapshotted answers the Machine a VM was snapshotted from, resumed,
// while it still runs or is paused; nil once it is ended, which it then is.
func (s *Shim) resumeSnapshotted(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, machineID string) (*v1alpha2.Machine, error) {
	resp, err := runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: machineID})
	switch {
	case v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND:
		return nil, nil
	case err != nil:
		return nil, &runtimeCallError{"inspect", err}
	}
	m := resp.GetMachine()
	switch m.GetState() {
	case v1alpha2.MachineState_MACHINE_STATE_PAUSED:
		if _, err := runtime.ResumeMachine(ctx, &v1alpha2.ResumeMachineRequest{MachineId: machineID}); err != nil {
			return nil, &runtimeCallError{"resume", err}
		}
		m.State = v1alpha2.MachineState_MACHINE_STATE_RUNNING
		return m, nil
	case v1alpha2.MachineState_MACHINE_STATE_RUNNING:
		return m, nil
	}
	return nil, endMachine(ctx, runtime, machineID)
}

// restoreFrom restores the VM of disk into the Machine disk.Restoring names,
// adopting that Machine when a restore the records lost made it. The restored
// Machine runs in the container's cgroup, as the one it was created as did
// (ADR 0168 item 3), when the handler's micad takes a restore's cgroup. claims
// are where the VM's claims are now.
func (s *Shim) restoreFrom(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, disk diskSleep, handler, cgroupPath string, claims []heldClaim) (*v1alpha2.Machine, error) {
	id := disk.Restoring
	resp, err := runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: id})
	switch {
	case err == nil:
		switch m := resp.GetMachine(); m.GetState() {
		case v1alpha2.MachineState_MACHINE_STATE_RUNNING:
			return m, nil
		case v1alpha2.MachineState_MACHINE_STATE_PAUSED:
			if _, err := runtime.ResumeMachine(ctx, &v1alpha2.ResumeMachineRequest{MachineId: id}); err != nil {
				return nil, &runtimeCallError{"resume", err}
			}
			m.State = v1alpha2.MachineState_MACHINE_STATE_RUNNING
			return m, nil
		}
		// A restore that failed half way left a Machine that is not the VM.
		if err := endMachine(ctx, runtime, id); err != nil {
			return nil, err
		}
	case v1alpha2.KindOf(err) != v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND:
		return nil, &runtimeCallError{"inspect", err}
	}
	req := &v1alpha2.RestoreMachineRequest{
		MachineId: id, RequestId: attemptID("restore-" + id),
		SnapshotId: disk.Snapshot.ID, SnapshotDigest: disk.Snapshot.Digest,
		Hostname: disk.Hostname, Claims: claimPaths(claims),
	}
	cgroup, err := s.podCgroup(ctx, runtime, handler, cgroupPath, restoreCgroupRelease, "the restored VM does not run in the Pod's cgroup: the handler's micad serves a release of the runtime API before a restore's cgroup")
	if err != nil {
		return nil, &runtimeCallError{"read runtime info", err}
	}
	req.Cgroup = cgroup
	if len(disk.NetworkPolicy) > 0 {
		req.NetworkPolicy = &v1alpha2.NetworkPolicy{}
		if err := protojson.Unmarshal(disk.NetworkPolicy, req.NetworkPolicy); err != nil {
			return nil, fmt.Errorf("decode the recorded network policy: %w", err)
		}
	}
	r, err := runtime.RestoreMachine(ctx, req)
	if err != nil {
		return nil, &runtimeCallError{"restore", err}
	}
	return r.GetMachine(), nil
}

// woken records the container's VM awake as m: its snapshot left to delete,
// and, when the Pod's request was shrunk, the VM on the wake reserve until
// its grow is in effect, whether it was restored or its snapshotted Machine
// resumed: either runs above the shrunk request. A container that ended
// meanwhile has its Machine ended again.
func (s *Shim) woken(ctx context.Context, target *vm, runtime v1alpha2.RuntimeServiceClient, m *v1alpha2.Machine, disk diskSleep) error {
	s.mu.Lock()
	cur, ok := s.recs.Containers[target.key]
	if !ok || cur.Proc.Status != statusRunning || cur.Disk == nil {
		s.mu.Unlock()
		return errors.Join(fmt.Errorf("%w: the container ended while it woke", errNotAwake), endMachine(ctx, runtime, m.GetId()))
	}
	cur.MachineID = m.GetId()
	cur.Disk = nil
	if !disk.Template {
		cur.StaleSnapshots = append(cur.StaleSnapshots, disk.Snapshot)
	}
	if disk.Template && cur.FromTemplate != nil {
		s.logTemplateRestore(cur.Pod, *cur.FromTemplate)
	}
	claimed := cur.FromTemplate != nil && cur.FromTemplate.Pooled
	if cur.FromTemplate != nil {
		cur.FromTemplate.Pooled = false
	}
	if cur.Memory != nil {
		if cur.Memory.Shrunk {
			// A grow refused before is asked again after this wake: the
			// Pod or its node may take it now.
			cur.Memory.Reserve, cur.Memory.Covered, cur.Memory.Refused = disk.MemoryBytes, false, ""
		} else {
			cur.Memory = nil
		}
	}
	err := s.save()
	s.mu.Unlock()
	target.machineID = m.GetId()
	s.sleep.woke(target.key)
	select {
	case s.deepen <- struct{}{}:
	default:
	}
	if claimed {
		err = errors.Join(err, s.adoptRecorded(ctx, runtime, target.key, m))
	}
	return err
}

// adoptRecorded gives the containers a warm pool's Pod made while its VM
// waited on the disk their place in the restored Machine m: one the Machine
// holds, by Kubernetes name and image digest, is adopted, and one it does not
// is created from its run configuration and, when it started, started.
func (s *Shim) adoptRecorded(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, sandboxID string, m *v1alpha2.Machine) error {
	s.mu.Lock()
	recorded := s.recs.containersOf(sandboxID)
	var errs []error
	var create []*container
	for _, c := range recorded {
		if held := s.untaken(c, m); held != "" {
			c.Name = held
		} else if len(c.Run) > 0 {
			create = append(create, c)
		}
	}
	err := s.save()
	machineID := m.GetId()
	s.mu.Unlock()
	errs = append(errs, err)
	for _, c := range create {
		var req v1alpha2.CreateContainerRequest
		if err := protojson.Unmarshal(c.Run, &req); err != nil {
			errs = append(errs, fmt.Errorf("read the run configuration of container %s: %w", c.ID, err))
			continue
		}
		req.MachineId = machineID
		if err := s.createInRuntime(ctx, runtime, c.Handler, &req); err != nil {
			errs = append(errs, runtimeError("create container "+req.GetName()+" in machine "+machineID, err))
			continue
		}
		s.mu.Lock()
		started := c.Proc.Status == statusRunning
		s.mu.Unlock()
		if started {
			if _, err := runtime.StartContainer(ctx, &v1alpha2.StartContainerRequest{MachineId: machineID, Name: req.GetName()}); err != nil {
				errs = append(errs, runtimeError("start container "+req.GetName()+" in machine "+machineID, err))
			}
		}
	}
	return errors.Join(errs...)
}

// dropDiskSleep ends what a container's disk depth, disk, holds on micad: a
// restored Machine not yet recorded and the snapshotted Machine not yet
// ended, after which its snapshot, unless a template's, is stale too; then it
// deletes the stale snapshots. It answers whether disk's Machines are ended
// and the snapshots still to delete, for the caller to record: it reads no
// records and takes no lock. A nil disk has nothing to end.
func dropDiskSleep(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, machineID string, disk *diskSleep, stale []snapshotRef) (bool, []snapshotRef, error) {
	left := slices.Clone(stale)
	if disk != nil {
		if disk.Restoring != "" {
			if err := endMachine(ctx, runtime, disk.Restoring); err != nil {
				return false, left, runtimeError("end machine "+disk.Restoring, err)
			}
		}
		if !disk.Ended {
			if err := endMachine(ctx, runtime, machineID); err != nil {
				return false, left, runtimeError("end machine "+machineID, err)
			}
		}
		if !disk.Template {
			left = append(left, disk.Snapshot)
		}
	}
	for len(left) > 0 {
		if err := deleteSnapshot(ctx, runtime, left[0]); err != nil {
			return true, left, err
		}
		left = left[1:]
	}
	return true, nil, nil
}

// DefaultDiskInterval is how often the DiskSleeper makes its pass.
const DefaultDiskInterval = 10 * time.Second

// DiskSleeperOptions configure a DiskSleeper.
type DiskSleeperOptions struct {
	// After moves a VM paused in memory this long to the node's disk; zero
	// moves one only when the wake reserve runs short.
	After time.Duration
	// Reserve is the node's wake reserve in bytes: the memory kubelet holds
	// back from the Pods (its reserved memory) for VMs woken from the disk
	// before their Pod's request grows back.
	Reserve uint64
	// SleepRequest is the memory request a Pod's container is shrunk to
	// while its VM sleeps on the node's disk.
	SleepRequest resource.Quantity
	// Pods reads a Pod and Resizer changes it; with either nil, no Pod's
	// request is changed.
	Pods    PodReader
	Resizer PodResizer
	// Interval is how often a pass is made; zero is DefaultDiskInterval.
	Interval time.Duration
}

// DiskSleeper keeps the node-disk depth (ADR 0118 item 2, ADR 0167): each
// pass it finishes a move to the disk that a restart cut short, deletes the
// snapshots no VM needs, moves to the disk each VM paused in memory for
// After, shrinks the Pod's memory request of each VM on the disk, asks for
// the grow of each VM on the wake reserve, and, while the VMs on the reserve
// hold more than it, moves the longest-sleeping VMs from memory to the disk.
type DiskSleeper struct {
	shim *Shim
	opts DiskSleeperOptions
	log  *slog.Logger
	// kept holds the Machine of each VM last logged as errVMMReplaced, so
	// each is logged once.
	kept map[nodeapi.Sandbox]string
	// repairs are what is left to finish of a move or a wake, each VM's on
	// its own.
	repairs apart[nodeapi.Sandbox]
}

// NewDiskSleeper answers a DiskSleeper over shim's VMs.
func NewDiskSleeper(shim *Shim, opts DiskSleeperOptions, log *slog.Logger) *DiskSleeper {
	if opts.Interval == 0 {
		opts.Interval = DefaultDiskInterval
	}
	return &DiskSleeper{shim: shim, opts: opts, log: log, kept: map[nodeapi.Sandbox]string{}}
}

// Run makes a pass every interval, and after each wake from the disk, until
// ctx ends, then waits for the repairs it started.
func (d *DiskSleeper) Run(ctx context.Context) {
	defer d.repairs.wait()
	tick := time.NewTicker(d.opts.Interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-d.shim.deepen:
		}
		d.repair(ctx)
		d.look(ctx)
	}
}

// repair starts, for each VM that needs it, what is left of its move or its
// wake: the steps a node agent that ended between two left, and the snapshots
// of its earlier sleeps.
func (d *DiskSleeper) repair(ctx context.Context) {
	for sandbox, h := range d.shim.heldVMs() {
		moving := h.disk != nil && (h.disk.Restoring != "" || !h.disk.Ended)
		if h.stopped || !moving && len(h.stale) == 0 {
			continue
		}
		d.repairs.start(sandbox, func() {
			if h.disk != nil && h.disk.Restoring != "" {
				if err := d.adopt(ctx, h); err != nil {
					d.log.Warn("adopt a VM restored from the node's disk that the records lost", "namespace", sandbox.Namespace, "name", sandbox.Name, "error", err)
				}
			}
			if h.disk != nil && !h.disk.Ended {
				if err := d.finish(ctx, h.key); err != nil {
					d.log.Warn("end the Machine of a VM snapshotted to the node's disk", "namespace", sandbox.Namespace, "name", sandbox.Name, "error", err)
				}
			}
			d.dropStale(ctx, sandbox, h)
		})
	}
}

// look makes one pass over the node's VMs. It waits for no guest: which VMs
// are paused is what micad has recorded, and one that something else turns is
// left for the next pass.
func (d *DiskSleeper) look(ctx context.Context) {
	held := d.shim.heldVMs()
	maps.DeleteFunc(d.kept, func(sandbox nodeapi.Sandbox, _ string) bool { _, still := held[sandbox]; return !still })
	if d.opts.After > 0 {
		d.deepenIdle(ctx, held)
	}
	if d.opts.Pods != nil && d.opts.Resizer != nil {
		// Read before the records: what a repair changed is in them once it
		// is not busy.
		repairing := map[nodeapi.Sandbox]bool{}
		for sandbox := range held {
			repairing[sandbox] = d.repairs.busy(sandbox)
		}
		held = d.shim.heldVMs()
		for _, sandbox := range slices.SortedFunc(maps.Keys(held), compareSandbox) {
			if h := held[sandbox]; h.disk == nil || !repairing[sandbox] {
				d.resize(ctx, sandbox, h)
			}
		}
	}
	d.cover(ctx, d.shim.heldVMs())
}

// adopt takes as the VM the Machine a restore made that the records do not
// know of, as a node agent ended between the restore and its record leaves
// it: the VM runs while the records hold it asleep on the disk, so its Pod's
// request would be shrunk under it, until a wake found it.
func (d *DiskSleeper) adopt(ctx context.Context, h heldVM) error {
	defer d.shim.sleep.turning(h.key)()
	d.shim.mu.Lock()
	c, ok := d.shim.recs.Containers[h.key]
	if !ok || c.Disk == nil || c.Disk.Restoring == "" || c.Proc.Status != statusRunning {
		d.shim.mu.Unlock()
		return nil
	}
	disk := *c.Disk
	d.shim.mu.Unlock()
	resp, err := h.runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: disk.Restoring})
	switch {
	case v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND:
		return nil
	case err != nil:
		return &runtimeCallError{"inspect", err}
	}
	m := resp.GetMachine()
	paused := m.GetState() == v1alpha2.MachineState_MACHINE_STATE_PAUSED
	if !paused && m.GetState() != v1alpha2.MachineState_MACHINE_STATE_RUNNING {
		// A restore that failed half way: the next wake ends it.
		return nil
	}
	if err := d.shim.woken(ctx, h.vm(d.shim), h.runtime, m, disk); err != nil {
		return err
	}
	if paused {
		d.shim.sleep.paused(h.key, causeUnknown)
		return nil
	}
	h.vm(d.shim).sessions().wake(h.key)
	return nil
}

// finish ends the Machine of a VM whose move to the disk stopped after its
// snapshot.
func (d *DiskSleeper) finish(ctx context.Context, key string) error {
	defer d.shim.sleep.turning(key)()
	return d.shim.endSnapshotted(ctx, key)
}

// dropStale deletes the snapshots a VM no longer needs.
func (d *DiskSleeper) dropStale(ctx context.Context, sandbox nodeapi.Sandbox, h heldVM) {
	for _, ref := range h.stale {
		if _, err := h.runtime.DeleteSnapshot(ctx, &v1alpha2.DeleteSnapshotRequest{SnapshotId: ref.ID, SnapshotDigest: ref.Digest}); err != nil {
			d.log.Warn("delete a snapshot of a woken VM", "namespace", sandbox.Namespace, "name", sandbox.Name, "snapshot", ref.ID, "error", err)
			return
		}
		d.shim.update(h.key, func(c *container) {
			c.StaleSnapshots = slices.DeleteFunc(c.StaleSnapshots, func(r snapshotRef) bool { return r == ref })
		})
	}
}

// deepenIdle moves to the disk each VM paused in memory for After with no
// use open on it.
func (d *DiskSleeper) deepenIdle(ctx context.Context, held map[nodeapi.Sandbox]heldVM) {
	cause := "asleep in memory for " + d.opts.After.String()
	since := d.pausedSince(ctx, held)
	for _, sandbox := range slices.SortedFunc(maps.Keys(since), compareSandbox) {
		if d.shim.sleep.now().Sub(since[sandbox]) >= d.opts.After {
			d.toDisk(ctx, sandbox, held[sandbox], cause)
		}
	}
}

// toDisk moves a VM asleep in memory to the node's disk and answers the memory
// it freed, 0 for a VM that stays.
func (d *DiskSleeper) toDisk(ctx context.Context, sandbox nodeapi.Sandbox, h heldVM, cause string) uint64 {
	bytes, err := d.shim.sleepToDisk(ctx, h.key, cause)
	switch {
	case err == nil:
		return bytes
	case errors.Is(err, errNotAsleep):
	case errors.Is(err, errVMMReplaced):
		if d.kept[sandbox] != h.machineID {
			d.kept[sandbox] = h.machineID
			d.log.Warn("a VM is not moved to the node's disk, which would lose its memory", "namespace", sandbox.Namespace, "name", sandbox.Name, "error", err)
		}
	default:
		d.log.Warn("move a VM asleep in memory to the node's disk", "namespace", sandbox.Namespace, "name", sandbox.Name, "error", err)
	}
	return 0
}

// pausedSince answers since when each held VM that sleeps in memory with no use
// open on it has. A VM the book does not know as asleep, such as one paused
// before the node agent started, is looked for in what its micad lists, which
// asks no guest, and counts from now.
func (d *DiskSleeper) pausedSince(ctx context.Context, held map[nodeapi.Sandbox]heldVM) map[nodeapi.Sandbox]time.Time {
	since := map[nodeapi.Sandbox]time.Time{}
	listed := map[v1alpha2.RuntimeServiceClient]map[string]bool{}
	for sandbox, h := range held {
		if h.stopped || h.disk != nil {
			continue
		}
		asleep, ok, inUse := d.shim.sleep.asleep(h.key)
		if inUse {
			continue
		}
		if !ok {
			paused, read := listed[h.runtime]
			if !read {
				paused = d.pausedMachines(ctx, h.runtime)
				listed[h.runtime] = paused
			}
			if !paused[h.machineID] {
				continue
			}
			asleep = d.shim.sleep.paused(h.key, causeUnknown)
		}
		since[sandbox] = asleep.since
	}
	return since
}

// pausedMachines answers the Machines runtime lists as paused, none when it
// cannot be read.
func (d *DiskSleeper) pausedMachines(ctx context.Context, runtime v1alpha2.RuntimeServiceClient) map[string]bool {
	resp, err := runtime.ListMachines(ctx, &v1alpha2.ListMachinesRequest{})
	if err != nil {
		d.log.Warn("list the Machines to find the VMs asleep in memory", "error", err)
		return nil
	}
	paused := map[string]bool{}
	for _, m := range resp.GetMachines() {
		if m.GetState() == v1alpha2.MachineState_MACHINE_STATE_PAUSED {
			paused[m.GetId()] = true
		}
	}
	return paused
}

// resize shrinks the Pod's memory request of a VM on the disk, and asks for
// and follows the grow of a VM awake whose request was shrunk.
func (d *DiskSleeper) resize(ctx context.Context, sandbox nodeapi.Sandbox, h heldVM) {
	m := h.memory
	switch {
	case h.stopped:
	case h.disk != nil && h.disk.Ended && (m == nil || (!m.Shrunk && m.Refused == "")):
		d.shrink(ctx, sandbox, h)
	case h.disk == nil && m != nil && m.Shrunk && !m.Suspended && m.Refused == "":
		d.grow(ctx, sandbox, h)
	}
}

// pod reads a held VM's Pod; false, logged, when it cannot be read or is not
// the Pod the records hold.
func (d *DiskSleeper) pod(ctx context.Context, sandbox nodeapi.Sandbox, h heldVM) (Pod, bool) {
	pod, err := d.opts.Pods.Pod(ctx, sandbox.Namespace, sandbox.Name)
	if err != nil {
		d.log.Warn("read the Pod of a VM to resize", "namespace", sandbox.Namespace, "name", sandbox.Name, "error", err)
		return Pod{}, false
	}
	return pod, pod.UID == h.podUID
}

// sleepFloor is the memory request of a Pod's container other than its main
// one, once the Pod's VM sleeps on the node's disk.
var sleepFloor = resource.MustParse("1Mi")

// shrinkable answers the memory request each regular container of the Pod
// has shrunk, by name, or why none is: the main container's to sleepRequest
// and every other's to sleepFloor. A container that requests no memory, or
// not more than its target, is left as it is; one whose resize policy
// restarts it for a change of memory refuses the whole Pod's.
func shrinkable(pod Pod, sleepRequest resource.Quantity) (map[string]resource.Quantity, string) {
	main := newLayout(pod.Spec, pod.Annotations, nil).Main
	out := map[string]resource.Quantity{}
	reason := "the Pod has no container that requests memory"
	for _, c := range pod.Spec.Containers {
		for _, p := range c.ResizePolicy {
			if p.ResourceName == corev1.ResourceMemory && p.RestartPolicy == corev1.RestartContainer {
				return nil, "the resize policy of container " + c.Name + " restarts it for a change of memory"
			}
		}
		request, ok := c.Resources.Requests[corev1.ResourceMemory]
		if !ok {
			continue
		}
		if target := sleepTarget(c.Name, main, sleepRequest); request.Cmp(target) <= 0 {
			reason = fmt.Sprintf("container %s requests %s, not more than %s", c.Name, request.String(), target.String())
			continue
		}
		out[c.Name] = request
	}
	if len(out) == 0 {
		return nil, reason
	}
	return out, ""
}

// sleepTarget is the memory request the named container is shrunk to.
func sleepTarget(name, main string, sleepRequest resource.Quantity) resource.Quantity {
	if name == main {
		return sleepRequest
	}
	return sleepFloor
}

// shrink asks for the Pod's memory request of a VM on the disk to be
// SleepRequest, recording the request before it.
func (d *DiskSleeper) shrink(ctx context.Context, sandbox nodeapi.Sandbox, h heldVM) {
	pod, ok := d.pod(ctx, sandbox, h)
	if !ok {
		return
	}
	requests, refused := shrinkable(pod, d.opts.SleepRequest)
	mem := &podMemory{Requests: map[string]string{}, Refused: refused}
	main := newLayout(pod.Spec, pod.Annotations, nil).Main
	if refused == "" {
		for _, name := range slices.Sorted(maps.Keys(requests)) {
			err := d.opts.Resizer.ResizeMemory(ctx, sandbox.Namespace, sandbox.Name, name, sleepTarget(name, main, d.opts.SleepRequest))
			switch {
			case errors.Is(err, ErrResizeRefused):
				// What was shrunk is grown back at the wake; a refusal
				// before any is the Pod's.
				if !mem.Shrunk {
					mem.Refused = err.Error()
				}
			case err != nil:
				d.log.Warn("shrink the memory request of a Pod whose VM sleeps on the node's disk", "namespace", sandbox.Namespace, "name", sandbox.Name, "container", name, "error", err)
				if !mem.Shrunk {
					return
				}
			default:
				mem.Shrunk = true
				request := requests[name]
				mem.Requests[name] = request.String()
				continue
			}
			break
		}
	}
	if mem.Refused != "" {
		d.log.Info("the memory request of a Pod whose VM sleeps on the node's disk is left as it is", "namespace", sandbox.Namespace, "name", sandbox.Name, "reason", mem.Refused)
	}
	d.shim.update(h.key, func(c *container) {
		if mem.Shrunk && c.Disk == nil {
			// The VM woke while the shrink was asked: it runs on the
			// reserve until the grow.
			mem.Reserve = h.disk.MemoryBytes
		}
		c.Memory = mem
	})
}

// grow asks for the Pod's memory request of a woken VM to be what it was
// before the shrink, and follows the kubelet's answer: once the request is
// in effect the VM leaves the reserve; a Deferred resize is retried by the
// kubelet as the node's allocations change, while the VM stays on the
// reserve; an Infeasible one makes the Sandbox Suspended.
func (d *DiskSleeper) grow(ctx context.Context, sandbox nodeapi.Sandbox, h heldVM) {
	pod, ok := d.pod(ctx, sandbox, h)
	if !ok {
		return
	}
	wants := map[string]resource.Quantity{}
	for name, request := range h.memory.Requests {
		want, err := resource.ParseQuantity(request)
		if err != nil {
			d.log.Warn("the recorded memory request is not a quantity", "namespace", sandbox.Namespace, "name", sandbox.Name, "container", name, "request", request, "error", err)
			return
		}
		if !slices.ContainsFunc(pod.Spec.Containers, func(c corev1.Container) bool { return c.Name == name }) {
			d.log.Warn("the Pod no longer has the container whose memory was shrunk", "namespace", sandbox.Namespace, "name", sandbox.Name, "container", name)
			d.shim.update(h.key, func(c *container) { c.Memory = nil })
			return
		}
		wants[name] = want
	}
	// grownSpec records the Pod's spec as grown; a VM back on the disk
	// meanwhile has its request shrunk again, as for one new there.
	grownSpec := func(c *container) {
		switch {
		case c.Memory == nil:
		case c.Disk != nil:
			c.Memory = nil
		default:
			c.Memory.Grown = true
		}
	}
	asked := false
	for _, name := range slices.Sorted(maps.Keys(wants)) {
		want := wants[name]
		i := slices.IndexFunc(pod.Spec.Containers, func(c corev1.Container) bool { return c.Name == name })
		if spec := pod.Spec.Containers[i].Resources.Requests[corev1.ResourceMemory]; spec.Cmp(want) == 0 {
			continue
		}
		asked = true
		err := d.opts.Resizer.ResizeMemory(ctx, sandbox.Namespace, sandbox.Name, name, want)
		switch {
		case errors.Is(err, ErrResizeRefused):
			// Asked again it is refused again: the VM stays on the reserve.
			d.log.Warn("the grow of the memory request of a Pod whose VM woke from the node's disk is refused; it is not asked again", "namespace", sandbox.Namespace, "name", sandbox.Name, "container", name, "error", err)
			d.shim.update(h.key, func(c *container) {
				if c.Memory != nil {
					c.Memory.Refused = err.Error()
				}
			})
			return
		case err != nil:
			d.log.Warn("grow the memory request of a Pod whose VM woke from the node's disk", "namespace", sandbox.Namespace, "name", sandbox.Name, "container", name, "error", err)
			return
		}
	}
	if asked {
		d.shim.update(h.key, grownSpec)
		return
	}
	if !h.memory.Grown {
		// A grow taken before the records said so, as a restart between
		// the two leaves it.
		d.shim.update(h.key, grownSpec)
	}
	switch reason, message, pending := resizePending(pod); {
	case pending && reason == corev1.PodReasonInfeasible:
		switch err := d.opts.Resizer.SuspendSandbox(ctx, sandbox); {
		case errors.Is(err, ErrSandboxNotFound):
			// No Sandbox is left to suspend: its Pod goes with it.
			d.log.Info("the Sandbox whose memory cannot grow back on this node is gone", "namespace", sandbox.Namespace, "name", sandbox.Name, "message", message)
		case err != nil:
			d.log.Warn("suspend a Sandbox whose memory cannot grow back on this node", "namespace", sandbox.Namespace, "name", sandbox.Name, "error", err)
			return
		default:
			d.log.Info("the Sandbox is made Suspended: its memory cannot grow back on this node", "namespace", sandbox.Namespace, "name", sandbox.Name, "message", message)
		}
		d.shim.update(h.key, func(c *container) {
			if c.Memory != nil {
				c.Memory.Suspended = true
			}
		})
	case pending:
		d.log.Debug("the grow of a Pod's memory waits", "namespace", sandbox.Namespace, "name", sandbox.Name, "reason", reason, "message", message)
	case grown(pod, wants):
		d.shim.update(h.key, func(c *container) {
			if c.Disk == nil {
				c.Memory = nil
			}
		})
	}
}

// resizePending answers the reason and message of the Pod's
// PodResizePending condition, and whether it has one.
func resizePending(pod Pod) (string, string, bool) {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodResizePending && c.Status == corev1.ConditionTrue {
			return c.Reason, c.Message, true
		}
	}
	return "", "", false
}

// grown answers whether the kubelet holds each container's wanted memory
// request: no resize is in progress, and each container's status, where the
// kubelet reports it, has the request.
func grown(pod Pod, wants map[string]resource.Quantity) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodResizeInProgress && c.Status == corev1.ConditionTrue {
			return false
		}
	}
	for _, st := range pod.Status.ContainerStatuses {
		want, ok := wants[st.Name]
		if !ok || st.Resources == nil {
			continue
		}
		have := st.Resources.Requests[corev1.ResourceMemory]
		if have.Cmp(want) != 0 {
			return false
		}
	}
	return true
}

// cover moves the longest-sleeping VMs from memory to the disk while the
// VMs on the wake reserve hold more than it, until the memory they free
// covers each VM over it.
func (d *DiskSleeper) cover(ctx context.Context, held map[nodeapi.Sandbox]heldVM) {
	var used uint64
	var over []nodeapi.Sandbox
	for _, sandbox := range slices.SortedFunc(maps.Keys(held), compareSandbox) {
		if m := held[sandbox].memory; m != nil && m.Reserve > 0 && !m.Covered && held[sandbox].disk == nil {
			used += m.Reserve
			over = append(over, sandbox)
		}
	}
	if used <= d.opts.Reserve {
		return
	}
	type candidate struct {
		sandbox nodeapi.Sandbox
		since   time.Time
	}
	var candidates []candidate
	for sandbox, since := range d.pausedSince(ctx, held) {
		if m := held[sandbox].memory; m == nil || m.Reserve == 0 {
			candidates = append(candidates, candidate{sandbox, since})
		}
	}
	slices.SortFunc(candidates, func(a, b candidate) int {
		if c := a.since.Compare(b.since); c != 0 {
			return c
		}
		return compareSandbox(a.sandbox, b.sandbox)
	})
	var freed uint64
	for _, sandbox := range over {
		if used <= d.opts.Reserve {
			return
		}
		need := held[sandbox].memory.Reserve
		cause := "the node's wake reserve ran short for " + sandbox.Namespace + "/" + sandbox.Name
		for freed < need && len(candidates) > 0 {
			next := candidates[0]
			candidates = candidates[1:]
			freed += d.toDisk(ctx, next.sandbox, held[next.sandbox], cause)
		}
		if freed < need {
			d.log.Warn("the node's wake reserve is short and no VM asleep in memory is left to move to the disk",
				"reserve", d.opts.Reserve, "used", used, "namespace", sandbox.Namespace, "name", sandbox.Name)
			return
		}
		freed -= need
		used -= need
		d.shim.update(held[sandbox].key, func(c *container) {
			if c.Memory != nil && c.Disk == nil {
				c.Memory.Covered = true
			}
		})
	}
}

// update changes a held container's record by change and saves it; a
// container no longer held is left alone.
func (s *Shim) update(key string, change func(c *container)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.recs.Containers[key]
	if !ok {
		return
	}
	change(c)
	if err := s.save(); err != nil {
		s.log.Warn("save records", "error", err)
	}
}
