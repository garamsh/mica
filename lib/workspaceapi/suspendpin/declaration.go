// Package suspendpin is what the node agent, which pins a Suspended Sandbox to
// the node that holds its memory, and the controller, which takes the pin off
// once that memory is not to be restored, share: what a Pod declares that its
// VM is made from, and the pin itself (ADR 0187, ADR 0223, ADR 0225).
package suspendpin

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mica/lib/workspaceapi"
)

// tokenVolumePrefix begins the name of the service account token volume the
// API server adds to each Pod, which is each Pod's own.
const tokenVolumePrefix = "kube-api-access-"

// templateDigestVersion begins every digest TemplateDigest answers. It changes
// with what the digest is taken of, so that digests of two releases that
// differ in it are not compared.
const templateDigestVersion = "v1:"

// Declaration is what a Pod declared that its VM and programs were made from,
// which the Pod a snapshot of the VM is restored into must declare too. It
// holds nothing that differs between two Pods of one unchanged template, and
// keeps what it compares by digest, so no value of the environment.
type Declaration struct {
	Limits workspaceapi.PodLimits `json:"limits"`
	// LimitsUnknown is that the VM was restored from a snapshot that states
	// no limits, so Limits are the Pod's and maybe not the VM's.
	LimitsUnknown bool `json:"limitsUnknown,omitempty"`
	// Pod is the digest of the Pod's security context, process namespace
	// sharing and volumes, and Containers each container's of its command,
	// arguments, working directory, environment, security context, volume
	// mounts and restart policy.
	Pod        string            `json:"pod"`
	Containers map[string]string `json:"containers"`
	// Template is the TemplateDigest of the Sandbox's podTemplate as the VM
	// was made, or empty where it was not read.
	Template string `json:"template,omitempty"`
}

// Of answers what spec declares. It leaves out the service account token
// volume and its mounts.
func Of(spec corev1.PodSpec) (*Declaration, error) {
	perPod := map[string]bool{}
	var volumes []corev1.Volume
	for _, v := range spec.Volumes {
		if v.Projected != nil && strings.HasPrefix(v.Name, tokenVolumePrefix) {
			perPod[v.Name] = true
			continue
		}
		volumes = append(volumes, v)
	}
	slices.SortFunc(volumes, func(a, b corev1.Volume) int { return strings.Compare(a.Name, b.Name) })
	d := &Declaration{Containers: map[string]string{}, Limits: workspaceapi.PodLimits{Containers: map[string]workspaceapi.Limits{}}}
	if r := spec.Resources; r != nil {
		d.Limits.Pod = limitsOf(r.Limits)
	}
	var err error
	if d.Pod, err = digestOf(struct {
		SecurityContext       *corev1.PodSecurityContext
		ShareProcessNamespace bool
		Volumes               []corev1.Volume
	}{spec.SecurityContext, spec.ShareProcessNamespace != nil && *spec.ShareProcessNamespace, volumes}); err != nil {
		return nil, err
	}
	for _, c := range slices.Concat(spec.InitContainers, spec.Containers) {
		mounts := slices.DeleteFunc(slices.Clone(c.VolumeMounts), func(m corev1.VolumeMount) bool { return perPod[m.Name] })
		if len(mounts) == 0 {
			mounts = nil // as a container that never had one
		}
		d.Limits.Containers[c.Name] = limitsOf(c.Resources.Limits)
		if d.Containers[c.Name], err = digestOf(struct {
			Command, Args   []string
			WorkingDir      string
			Env             []corev1.EnvVar
			EnvFrom         []corev1.EnvFromSource
			SecurityContext *corev1.SecurityContext
			VolumeMounts    []corev1.VolumeMount
			RestartPolicy   *corev1.ContainerRestartPolicy
		}{c.Command, c.Args, c.WorkingDir, c.Env, c.EnvFrom, c.SecurityContext, mounts, c.RestartPolicy}); err != nil {
			return nil, err
		}
	}
	return d, nil
}

// TemplateDigest answers a digest of what a podTemplate declares that a
// suspend snapshot of its VM is restored into, taking an empty list or map as
// an absent one, as a typed client writes a Sandbox back without it: what Of answers, each limit by
// its size however it is written, each container's image and the runtime
// class. Two specs of one digest declare the same. It is for comparing a
// Sandbox's podTemplate with itself at another time, not with a Pod, whose
// spec the API server has filled in.
func TemplateDigest(spec corev1.PodSpec) (string, error) {
	spec, err := normalised(spec)
	if err != nil {
		return "", err
	}
	d, err := Of(spec)
	if err != nil {
		return "", err
	}
	size := func(list corev1.ResourceList, name corev1.ResourceName) string {
		if q, ok := list[name]; ok {
			return strconv.FormatInt(q.MilliValue(), 10)
		}
		return ""
	}
	sizes := func(list corev1.ResourceList) workspaceapi.Limits {
		return workspaceapi.Limits{CPU: size(list, corev1.ResourceCPU), Memory: size(list, corev1.ResourceMemory)}
	}
	if r := spec.Resources; r != nil {
		d.Limits.Pod = sizes(r.Limits)
	}
	images := map[string]string{}
	for _, c := range slices.Concat(spec.InitContainers, spec.Containers) {
		d.Limits.Containers[c.Name] = sizes(c.Resources.Limits)
		images[c.Name] = c.Image
	}
	var runtimeClass string
	if spec.RuntimeClassName != nil {
		runtimeClass = *spec.RuntimeClassName
	}
	digest, err := digestOf(struct {
		Declared     *Declaration
		Images       map[string]string
		RuntimeClass string
	}{d, images, runtimeClass})
	if err != nil {
		return "", err
	}
	return templateDigestVersion + digest, nil
}

// normalised answers spec as it reads once written by a typed client, which
// leaves out each empty list and map.
func normalised(spec corev1.PodSpec) (corev1.PodSpec, error) {
	var out corev1.PodSpec
	raw, err := json.Marshal(spec)
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	if err != nil {
		return out, fmt.Errorf("normalise the Pod's spec: %w", err)
	}
	return out, nil
}

// Comparable answers whether digest is one TemplateDigest of this release
// answers, which alone says whether a podTemplate changed.
func Comparable(digest string) bool { return strings.HasPrefix(digest, templateDigestVersion) }

func limitsOf(list corev1.ResourceList) workspaceapi.Limits {
	of := func(name corev1.ResourceName) string {
		if q, ok := list[name]; ok {
			return q.String()
		}
		return ""
	}
	return workspaceapi.Limits{CPU: of(corev1.ResourceCPU), Memory: of(corev1.ResourceMemory)}
}

func digestOf(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("encode what the Pod declares: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
