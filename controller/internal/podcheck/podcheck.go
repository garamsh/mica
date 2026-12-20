// Package podcheck decides which Pods of an mvmd RuntimeClass mvm-controller refuses at admission:
// one with a liveness, readiness or startup probe, which a paused VM would fail (ADR 0118 item 2),
// one with a hostPath volume (ADR 0118 item 11), and one that holds a secret reference, as
// lib/podpolicy judges it (ADR 0118 item 9, ADR 0119 item 4). A Pod of any other RuntimeClass, or
// of none, is not looked at.
package podcheck

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mvmd/lib/podpolicy"
)

// Checker holds the names of the RuntimeClasses whose Pods it judges.
type Checker struct {
	classes map[string]struct{}
}

// NewChecker returns a Checker for the Pods of the RuntimeClasses named in runtimeClasses.
func NewChecker(runtimeClasses []string) Checker {
	classes := make(map[string]struct{}, len(runtimeClasses))
	for _, name := range runtimeClasses {
		classes[name] = struct{}{}
	}
	return Checker{classes: classes}
}

// Applies reports whether spec names one of the Checker's RuntimeClasses.
func (c Checker) Applies(spec corev1.PodSpec) bool {
	if spec.RuntimeClassName == nil {
		return false
	}
	_, ok := c.classes[*spec.RuntimeClassName]
	return ok
}

// Check returns one Refusal for every hostNetwork, hostPID and hostIPC, every privileged container, probe, hostPath volume and secret reference in spec when
// spec names one of the Checker's RuntimeClasses, and none otherwise. A second container, an init
// container and a sidecar are admitted: the RuntimeClasses announce multi-container/v1 (ADR 0193).
// The probes come first, in containers and then init containers, then the hostPath volumes, then the secret references in
// lib/podpolicy's order. A Refusal holds a field path and a reason, never a value of the spec.
func (c Checker) Check(spec corev1.PodSpec) []podpolicy.Refusal {
	if !c.Applies(spec) {
		return nil
	}
	var refusals []podpolicy.Refusal
	for _, host := range []struct {
		field string
		set   bool
	}{
		{"hostNetwork", spec.HostNetwork},
		{"hostPID", spec.HostPID},
		{"hostIPC", spec.HostIPC},
	} {
		if host.set {
			refusals = append(refusals, podpolicy.Refusal{FieldPath: "spec." + host.field, Reason: hostNamespaceReason})
		}
	}
	for _, group := range []struct {
		path       string
		containers []corev1.Container
	}{
		{"spec.containers", spec.Containers},
		{"spec.initContainers", spec.InitContainers},
	} {
		for i, container := range group.containers {
			refusals = append(refusals, privileged(container.SecurityContext, fmt.Sprintf("%s[%d]", group.path, i))...)
		}
	}
	for i, container := range spec.EphemeralContainers {
		refusals = append(refusals, privileged(container.SecurityContext, fmt.Sprintf("spec.ephemeralContainers[%d]", i))...)
	}
	for i, container := range spec.Containers {
		refusals = append(refusals, probes(container, fmt.Sprintf("spec.containers[%d]", i))...)
	}
	for i, container := range spec.InitContainers {
		refusals = append(refusals, probes(container, fmt.Sprintf("spec.initContainers[%d]", i))...)
	}
	for i, volume := range spec.Volumes {
		if volume.HostPath != nil {
			refusals = append(refusals, podpolicy.Refusal{
				FieldPath: fmt.Sprintf("spec.volumes[%d].hostPath", i),
				Reason:    "a Pod of an mvmd RuntimeClass mounts nothing of the node's file system",
			})
		}
	}
	return append(refusals, podpolicy.CheckSecrets(spec)...)
}

// hostNamespaceReason is why hostNetwork, hostPID and hostIPC are refused: a Pod is a VM, which has
// no namespace of the node to share, and giving it the VM's own would mislead.
const hostNamespaceReason = "a Pod of an mvmd RuntimeClass runs in a VM and shares no network, PID or IPC namespace of the node"

// privilegedReason is why a privileged container is refused: the VM cannot honour the node's privilege.
const privilegedReason = "a container of a Pod of an mvmd RuntimeClass is not privileged"

// privileged refuses a container whose securityContext sets privileged.
func privileged(sc *corev1.SecurityContext, path string) []podpolicy.Refusal {
	if sc == nil || sc.Privileged == nil || !*sc.Privileged {
		return nil
	}
	return []podpolicy.Refusal{{FieldPath: path + ".securityContext.privileged", Reason: privilegedReason}}
}

// probeReason is why a probe is refused: the VM under a sleeping Pod is paused, and kubelet would
// restart or unready a workspace that is only asleep.
const probeReason = "a Pod of an mvmd RuntimeClass carries no probe, which its VM fails while it sleeps"

// probes refuses each of a container's liveness, readiness and startup probes.
func probes(container corev1.Container, path string) []podpolicy.Refusal {
	var refusals []podpolicy.Refusal
	for _, probe := range []struct {
		field string
		probe *corev1.Probe
	}{
		{"livenessProbe", container.LivenessProbe},
		{"readinessProbe", container.ReadinessProbe},
		{"startupProbe", container.StartupProbe},
	} {
		if probe.probe != nil {
			refusals = append(refusals, podpolicy.Refusal{FieldPath: path + "." + probe.field, Reason: probeReason})
		}
	}
	return refusals
}
