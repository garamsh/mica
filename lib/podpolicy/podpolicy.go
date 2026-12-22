// Package podpolicy refuses secret references in a guest's pod spec: the run configuration holds
// no secret, a secret is referred to by name only, and the gateway substitutes it (ADR 0118
// item 9, ADR 0119 item 4, no exception).
package podpolicy

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
)

// Refusal is one secret reference CheckSecrets refuses: the field path in the pod spec where the
// reference sits and the reason it is refused. A Refusal holds no secret's value, nor the name
// or key of the secret the reference points to.
type Refusal struct {
	FieldPath string
	Reason    string
}

// CheckSecrets returns one Refusal for every secret reference in spec, over every container and
// init container: env[].valueFrom.secretKeyRef, envFrom[].secretRef, volumes[].secret and
// volumes[].projected.sources[].secret. imagePullSecrets, ConfigMap references and plain env
// values are allowed. The refusals come in the order the spec holds them: containers, then init
// containers, then volumes. An ephemeral container's env and a CSI volume's nodePublishSecretRef
// are not looked at, since neither reaches the guest (workspace.md §The gateway and secrets).
func CheckSecrets(spec corev1.PodSpec) []Refusal {
	var refusals []Refusal
	for i, container := range spec.Containers {
		refusals = append(refusals, containerSecrets(container, fmt.Sprintf("spec.containers[%d]", i))...)
	}
	for i, container := range spec.InitContainers {
		refusals = append(refusals, containerSecrets(container, fmt.Sprintf("spec.initContainers[%d]", i))...)
	}
	for i, volume := range spec.Volumes {
		refusals = append(refusals, volumeSecrets(volume, fmt.Sprintf("spec.volumes[%d]", i))...)
	}
	return refusals
}

// containerSecrets refuses the secret references a container's env and envFrom hold.
func containerSecrets(container corev1.Container, path string) []Refusal {
	var refusals []Refusal
	for i, env := range container.Env {
		if env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil {
			refusals = append(refusals, Refusal{
				FieldPath: fmt.Sprintf("%s.env[%d]", path, i),
				Reason:    "an environment variable takes its value from a secret",
			})
		}
	}
	for i, envFrom := range container.EnvFrom {
		if envFrom.SecretRef != nil {
			refusals = append(refusals, Refusal{
				FieldPath: fmt.Sprintf("%s.envFrom[%d].secretRef", path, i),
				Reason:    "the container imports every key of a secret",
			})
		}
	}
	return refusals
}

// volumeSecrets refuses the secret references a volume's source and its projected sources hold.
func volumeSecrets(volume corev1.Volume, path string) []Refusal {
	if volume.Secret != nil {
		return []Refusal{{
			FieldPath: path + ".secret",
			Reason:    "the volume is a secret",
		}}
	}
	if volume.Projected == nil {
		return nil
	}
	var refusals []Refusal
	for i, source := range volume.Projected.Sources {
		if source.Secret != nil {
			refusals = append(refusals, Refusal{
				FieldPath: fmt.Sprintf("%s.projected.sources[%d].secret", path, i),
				Reason:    "the projected volume takes a file from a secret",
			})
		}
	}
	return refusals
}
