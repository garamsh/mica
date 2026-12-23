package node

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// declaration is what a Pod declared that its VM and programs were made from,
// which the Pod a snapshot of the VM is restored into must declare too. It
// holds nothing that differs between two Pods of one unchanged template, and
// keeps what it compares by digest, so no value of the environment.
type declaration struct {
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
}

// declarationOf answers what spec declares. It leaves out the service account
// token volume and its mounts, whose name is each Pod's own.
func declarationOf(spec corev1.PodSpec) (*declaration, error) {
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
	d := &declaration{Containers: map[string]string{}, Limits: workspaceapi.PodLimits{Containers: map[string]workspaceapi.Limits{}}}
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

// declarationMismatch answers why a snapshot of a VM of a Pod that declared
// held is not restored into a Pod that declares now, or an empty string. A nil
// declaration matches: a record written before holds none.
func declarationMismatch(held, now *declaration) string {
	if held == nil || now == nil {
		return ""
	}
	why := limitsMismatch(held.Limits, now.Limits)
	for _, name := range slices.Sorted(maps.Keys(held.Containers)) {
		if digest, ok := now.Containers[name]; ok && digest != held.Containers[name] {
			why = append(why, "container "+name+": its command, arguments, working directory, environment, security context, volume mounts or restart policy changed")
		}
	}
	if held.Pod != now.Pod {
		why = append(why, "the Pod: its security context, process namespace sharing or volumes changed")
	}
	return strings.Join(why, "; ")
}

// limitsMismatch names each limit of held that now does not have, with both
// sizes, and the containers where they are not the same ones.
func limitsMismatch(held, now workspaceapi.PodLimits) []string {
	was, is := slices.Sorted(maps.Keys(held.Containers)), slices.Sorted(maps.Keys(now.Containers))
	if !slices.Equal(was, is) {
		return []string{fmt.Sprintf("it was taken with the containers [%s], and the Pod has [%s]", strings.Join(was, ", "), strings.Join(is, ", "))}
	}
	var why []string
	compare := func(of string, held, now workspaceapi.Limits) {
		for _, f := range []struct{ name, was, is string }{{"cpu", held.CPU, now.CPU}, {"memory", held.Memory, now.Memory}} {
			if !sameQuantity(f.was, f.is) {
				why = append(why, fmt.Sprintf("%s: %s %s, now %s", of, f.name, cmp.Or(f.was, "unlimited"), cmp.Or(f.is, "unlimited")))
			}
		}
	}
	compare("the Pod", held.Pod, now.Pod)
	for _, name := range is {
		compare("container "+name, held.Containers[name], now.Containers[name])
	}
	return why
}

// sameQuantity answers whether two quantities are one size, however written.
func sameQuantity(a, b string) bool {
	if a == b {
		return true
	}
	x, errX := resource.ParseQuantity(a)
	y, errY := resource.ParseQuantity(b)
	return errX == nil && errY == nil && x.Cmp(y) == 0
}

// declarationFor answers what the Pod a Sandbox runs as declared when its VM
// was made, or nil.
func (s *Shim) declarationFor(sandbox nodeapi.Sandbox) *declaration {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.recs.byPod(sandbox.Namespace, sandbox.Name)
	if c == nil {
		return nil
	}
	return c.Declared
}
