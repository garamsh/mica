package node

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// claimRelease is the release of the runtime API that added claim volumes
// (runtime-api.md, RA-198 to RA-200).
const claimRelease = 16

// DefaultKubeletRoot is where the kubelet keeps its Pods' directories unless
// its --root-dir says otherwise.
const DefaultKubeletRoot = "/var/lib/kubelet"

// ErrClaimNotFound is a PersistentVolumeClaim the API server does not hold.
var ErrClaimNotFound = errors.New("persistent volume claim not found")

// Claim is what the node agent reads of a PersistentVolumeClaim.
type Claim struct {
	// VolumeName is the PersistentVolume it is bound to, empty while it is not.
	VolumeName  string
	AccessModes []corev1.PersistentVolumeAccessMode
	// VolumeMode is empty for Filesystem, the default.
	VolumeMode corev1.PersistentVolumeMode
	// Capacity is what the volume has, in bytes.
	Capacity uint64
}

// ClaimReader reads a PersistentVolumeClaim from the cluster's API server as
// the node agent's own ServiceAccount; one it does not hold is
// ErrClaimNotFound.
type ClaimReader interface {
	PersistentVolumeClaim(ctx context.Context, namespace, name string) (Claim, error)
}

// SetClaims gives the node agent its reader of claims and where the kubelet
// mounts them: kubeletRoot on the node, which is seen below hostRoot. It is
// called before the shim API is served; without it a Pod that mounts a claim is
// refused.
func (s *Shim) SetClaims(claims ClaimReader, kubeletRoot, hostRoot string) error {
	if !filepath.IsAbs(kubeletRoot) || filepath.Clean(kubeletRoot) != kubeletRoot {
		return fmt.Errorf("the kubelet's root directory %q is not an absolute, clean path", kubeletRoot)
	}
	s.claims, s.kubeletRoot, s.hostRoot = claims, kubeletRoot, hostRoot
	return nil
}

// heldClaim is a claim volume of a Pod's VM: its name in the Pod, where the
// kubelet mounted the claim, and the claim's capacity.
type heldClaim struct {
	Volume   string `json:"volume"`
	HostPath string `json:"hostPath"`
	Capacity uint64 `json:"capacity"`
}

// claimVolume answers the Machine's volume of a Pod's claim, whose place on the
// node placeClaims fills in, or why the VM does not carry it.
func claimVolume(spec corev1.PodSpec, v corev1.Volume) (*v1alpha2.Volume, error) {
	if v.PersistentVolumeClaim.ReadOnly {
		return nil, fmt.Errorf("the volume %q mounts its claim with persistentVolumeClaim.readOnly, which a MICA VM does not carry: set readOnly on its volumeMounts", v.Name)
	}
	for _, c := range slices.Concat(spec.InitContainers, spec.Containers) {
		if slices.ContainsFunc(c.VolumeDevices, func(d corev1.VolumeDevice) bool { return d.Name == v.Name }) {
			return nil, fmt.Errorf("the container %q uses the claim volume %q as a block device, which a MICA VM does not carry: use a claim of volumeMode Filesystem and volumeMounts", c.Name, v.Name)
		}
	}
	vol := &v1alpha2.Volume{Name: v.Name, Medium: v1alpha2.VolumeMedium_VOLUME_MEDIUM_CLAIM}
	if sc := spec.SecurityContext; sc != nil && sc.FSGroup != nil {
		if *sc.FSGroup < 0 || *sc.FSGroup > math.MaxInt32 {
			return nil, fmt.Errorf("the Pod's fsGroup %d is not a group id", *sc.FSGroup)
		}
		vol.FsGroup = uint32(*sc.FSGroup)
	}
	return vol, nil
}

// placeClaims fills in where on the node each claim volume of the Pod is and
// its capacity, and refuses a claim the VM does not carry. A claim that cannot
// be read is errSizeNotRead.
func (s *Shim) placeClaims(ctx context.Context, p pod, uid string, spec corev1.PodSpec, volumes []*v1alpha2.Volume) ([]heldClaim, error) {
	var held []heldClaim
	for _, vol := range volumes {
		if vol.GetMedium() != v1alpha2.VolumeMedium_VOLUME_MEDIUM_CLAIM {
			continue
		}
		if s.claims == nil {
			return nil, fmt.Errorf("the volume %q is a claim, which the node agent cannot read", vol.GetName())
		}
		i := slices.IndexFunc(spec.Volumes, func(v corev1.Volume) bool { return v.Name == vol.GetName() })
		name := spec.Volumes[i].PersistentVolumeClaim.ClaimName
		claim, err := s.claims.PersistentVolumeClaim(ctx, p.Namespace, name)
		if err != nil {
			return nil, fmt.Errorf("%w: the claim %s of volume %q: %v", errSizeNotRead, name, vol.GetName(), err)
		}
		if why := claimRefusal(claim); why != "" {
			return nil, fmt.Errorf("the volume %q is the claim %s, %s", vol.GetName(), name, why)
		}
		at, err := s.claimMount(uid, claim.VolumeName)
		if err != nil {
			return nil, fmt.Errorf("the volume %q is the claim %s: %w", vol.GetName(), name, err)
		}
		if j := slices.IndexFunc(held, func(h heldClaim) bool { return h.HostPath == at }); j >= 0 {
			return nil, fmt.Errorf("the volumes %q and %q are one claim, %s: name it in one volume and mount that twice", held[j].Volume, vol.GetName(), name)
		}
		vol.HostPath, vol.SizeBytes = at, claim.Capacity
		held = append(held, heldClaim{Volume: vol.GetName(), HostPath: at, Capacity: claim.Capacity})
	}
	return held, nil
}

// claimRefusal answers why a VM does not carry the claim, or an empty string.
func claimRefusal(c Claim) string {
	if c.VolumeMode != "" && c.VolumeMode != corev1.PersistentVolumeFilesystem {
		return "of volumeMode " + string(c.VolumeMode) + ", and a MICA VM carries one of Filesystem"
	}
	for _, mode := range c.AccessModes {
		if mode != corev1.ReadWriteOnce && mode != corev1.ReadWriteOncePod {
			return "with the access mode " + string(mode) + ", and a MICA VM carries one of ReadWriteOnce or ReadWriteOncePod alone"
		}
	}
	switch {
	case c.VolumeName == "":
		return "which is bound to no volume"
	case c.Capacity == 0:
		return "whose status states no storage capacity"
	}
	return ""
}

// csiPlugin is the directory of the kubelet's CSI volumes, each of which is
// mounted one level down, in mount.
const csiPlugin = "kubernetes.io~csi"

// claimMount answers the directory on the node where the kubelet mounted the
// PersistentVolume for the Pod.
func (s *Shim) claimMount(uid, volume string) (string, error) {
	// Both are the API server's words, and are joined to a path.
	for _, part := range []string{uid, volume} {
		if part == "" || part == "." || part == ".." || strings.ContainsRune(part, '/') {
			return "", fmt.Errorf("%q is not the name of a directory", part)
		}
	}
	volumes := path.Join(s.kubeletRoot, "pods", uid, "volumes")
	plugins, err := os.ReadDir(filepath.Join(s.hostRoot, volumes))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("read the kubelet's volumes of the Pod: %w", err)
	}
	for _, plugin := range plugins {
		at := path.Join(volumes, plugin.Name(), volume)
		if plugin.Name() == csiPlugin {
			at = path.Join(at, "mount")
		}
		if info, err := os.Stat(filepath.Join(s.hostRoot, at)); err == nil && info.IsDir() {
			return at, nil
		}
	}
	return "", fmt.Errorf("the kubelet mounted nothing for the volume %s below %s, as for a hostPath PersistentVolume, which a MICA VM does not carry: use a CSI or a local volume; where the kubelet has another root directory, the chart's node.kubelet.rootDir names it", volume, volumes)
}

// claimPaths are where the claims of a restored VM are now.
func claimPaths(claims []heldClaim) []*v1alpha2.ClaimPath {
	var out []*v1alpha2.ClaimPath
	for _, c := range claims {
		out = append(out, &v1alpha2.ClaimPath{Volume: c.Volume, HostPath: c.HostPath})
	}
	return out
}

// claimsMismatch answers why a snapshot of a VM with the claims held is not
// restored into a Pod with the claims now, or an empty string. Whether a disk
// is the snapshot's is micad's to say.
func claimsMismatch(held, now []heldClaim) string {
	names := func(claims []heldClaim) string {
		var out []string
		for _, c := range claims {
			out = append(out, c.Volume)
		}
		slices.Sort(out)
		return strings.Join(out, ", ")
	}
	if was, is := names(held), names(now); was != is {
		return fmt.Sprintf("it was taken with the claim volumes [%s], and the Pod has [%s]", was, is)
	}
	for _, c := range now {
		for _, h := range held {
			if h.Volume == c.Volume && c.Capacity > h.Capacity {
				return fmt.Sprintf("the claim of volume %q has grown from %d to %d bytes since, and its disk grows only at a boot", c.Volume, h.Capacity, c.Capacity)
			}
		}
	}
	return ""
}

// claimsOf answers the claims of the VM of the Pod a Sandbox runs as.
func (s *Shim) claimsOf(sandbox nodeapi.Sandbox) []heldClaim {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.recs.byPod(sandbox.Namespace, sandbox.Name)
	if c == nil {
		return nil
	}
	return slices.Clone(c.Claims)
}

// pauseForSnapshot pauses the VM of target when it has claims, whose snapshot
// micad takes of a paused VM alone, and answers the call that has it run on.
// The caller holds target's turning lock.
func (s *Shim) pauseForSnapshot(ctx context.Context, target *vm) (undo func(), err error) {
	s.mu.Lock()
	c := s.recs.Containers[target.key]
	claims := c != nil && len(c.Claims) > 0
	s.mu.Unlock()
	if !claims {
		return func() {}, nil
	}
	resp, err := target.runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: target.machineID})
	if err != nil {
		return nil, err
	}
	if resp.GetMachine().GetState() != v1alpha2.MachineState_MACHINE_STATE_RUNNING {
		return func() {}, nil
	}
	if _, err := target.runtime.PauseMachine(ctx, &v1alpha2.PauseMachineRequest{MachineId: target.machineID}); err != nil {
		return nil, err
	}
	return func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), suspendCleanupTimeout)
		defer cancel()
		if _, err := target.runtime.ResumeMachine(ctx, &v1alpha2.ResumeMachineRequest{MachineId: target.machineID}); err != nil {
			s.log.Warn("resume a VM whose snapshot was not taken", "machine", target.machineID, "error", err)
		}
	}, nil
}

// runOn wakes the VM of a Sandbox with claims, which a suspend that did not
// finish left paused.
func (s *Shim) runOn(ctx context.Context, sandbox nodeapi.Sandbox) error {
	if len(s.claimsOf(sandbox)) == 0 {
		return nil
	}
	target, _ := s.vmOf(sandbox)
	if target == nil {
		return nil
	}
	if _, err := wakeVM(ctx, target); err != nil && !errors.Is(err, errNotAwake) {
		return err
	}
	return nil
}

// errRanOn is a VM with claims that ran again after its suspend snapshot, which
// what it wrote since outdates.
var errRanOn = errors.New("the VM was woken after its snapshot")

// endSuspended ends the VM of the sandbox id, when it has claims, once its
// suspend snapshot is kept: the VM is paused and is not let run again, since
// what it wrote would outdate the snapshot (ADR 0221 item 12). Its containers
// end at their own Kill.
func (s *Shim) endSuspended(ctx context.Context, id string) error {
	defer s.sleep.turning(id)()
	s.mu.Lock()
	c, ok := s.recs.Containers[id]
	if !ok || len(c.Claims) == 0 {
		s.mu.Unlock()
		return nil
	}
	runtime, machineID := s.runtimes[c.Handler], c.MachineID
	s.mu.Unlock()
	resp, err := runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: machineID})
	switch {
	case v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND:
	case err != nil:
		return runtimeError("inspect machine "+machineID, err)
	case resp.GetMachine().GetState() == v1alpha2.MachineState_MACHINE_STATE_RUNNING:
		return errRanOn
	}
	s.mu.Lock()
	c.Suspended = true
	err = s.save()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	_, err = runtime.StopMachine(ctx, &v1alpha2.StopMachineRequest{MachineId: machineID, GracePeriod: durationpb.New(0)})
	if err != nil && v1alpha2.KindOf(err) != v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND {
		return runtimeError("stop machine "+machineID, err)
	}
	return nil
}

// stopGraceOf answers how long the VM of a sandbox that signal ends is given to
// stop. A VM that runs with claims has the time to write them out though
// containerd stops every sandbox with SIGKILL (ADR 0221 item 11); one that is
// paused has written them out.
func (s *Shim) stopGraceOf(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, machineID string, signal uint32, claims bool) *durationpb.Duration {
	if signal != sigKill {
		return durationpb.New(StopGrace)
	}
	if claims {
		resp, err := runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: machineID})
		if err != nil || resp.GetMachine().GetState() == v1alpha2.MachineState_MACHINE_STATE_RUNNING {
			return durationpb.New(StopGrace)
		}
	}
	return durationpb.New(0)
}

// bootInstead boots the VM of a sandbox whose suspend snapshot micad refused
// because of the claim volume stale: the snapshot is discarded with an event on
// the Pod, and the VM is made of the Pod's spec, as at a create with no
// snapshot (ADR 0221 item 14).
func (s *Shim) bootInstead(ctx context.Context, c *container, stale string, refused error) error {
	s.mu.Lock()
	suspends, p, from := s.suspends, c.Pod, c.FromSnapshot
	s.mu.Unlock()
	runtime, ref := s.runtimes[c.Handler], nodeapi.Sandbox{Namespace: p.Namespace, Name: p.Name}
	message := fmt.Sprintf("the Sandbox's suspend snapshot %s is not restored: the claim of volume %q does not match it: %s", from.ID, stale, status.Convert(refused).Message())
	if err := suspends.discardMismatch(ctx, ref, p.UID, from.ID, message); err != nil {
		return err
	}
	plan, err := s.planOf(ctx, p, nil)
	if err != nil {
		return planError(err)
	}
	s.mu.Lock()
	c.FromSnapshot, c.FromSuspend = nil, false
	c.Layout, c.Claims = plan.layout, plan.claims
	err = s.save()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if err := s.createMachine(ctx, runtime, machineMake{id: c.MachineID, sandboxID: c.ID, pod: p, handler: c.Handler, cgroup: c.CgroupPath, size: plan.size, volumes: plan.volumes, pulls: plan.pulls, share: plan.share}); err != nil {
		return err
	}
	if _, err := runtime.StartMachine(ctx, &v1alpha2.StartMachineRequest{MachineId: c.MachineID}); err != nil {
		return runtimeError("start machine "+c.MachineID, err)
	}
	return nil
}

// planError answers the shim API's error of a Pod that has no plan: one that
// was not read is asked again.
func planError(err error) error {
	if errors.Is(err, errSizeNotRead) {
		return status.Error(codes.Unavailable, err.Error())
	}
	return invalid(err)
}
