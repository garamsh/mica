// Package podcheck decides which Pods of an mvmd RuntimeClass mvm-controller refuses at admission:
// one with a liveness, readiness or startup probe, which a paused VM would fail (ADR 0118 item 2),
// one with a hostPath volume (ADR 0118 item 11), one with more than one regular container or with
// an init container, which the class does not announce multi-container for (ADR 0194 item 10), and one that holds a secret reference, as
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

// Check returns one Refusal for a second container, for init containers, and for every probe, hostPath volume and secret reference in spec when
// spec names one of the Checker's RuntimeClasses, and none otherwise. The container refusals come first, then the probes, in
// containers and then init containers, then the hostPath volumes, then the secret references in
// lib/podpolicy's order. A Refusal holds a field path and a reason, never a value of the spec.
func (c Checker) Check(spec corev1.PodSpec) []podpolicy.Refusal {
	if !c.Applies(spec) {
		return nil
	}
	var refusals []podpolicy.Refusal
	if len(spec.Containers) > 1 {
		refusals = append(refusals, podpolicy.Refusal{FieldPath: "spec.containers", Reason: multiContainerReason})
	}
	if len(spec.InitContainers) > 0 {
		refusals = append(refusals, podpolicy.Refusal{FieldPath: "spec.initContainers", Reason: multiContainerReason})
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

// multiContainerReason is why a second container or an init container is refused: the RuntimeClass
// runs one container in a sandbox and does not announce multi-container in
// sandbox.garam.sh/capabilities.
const multiContainerReason = "this RuntimeClass does not announce multi-container: a Pod of an mvmd RuntimeClass has one container and no init container"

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
