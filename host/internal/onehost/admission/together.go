package admission

import (
	"fmt"
	"path"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/agent-sandbox/api/v1beta1"
)

// refusals is a list to add to.
type refusals []Refusal

func (r *refusals) add(field, reason string) { *r = append(*r, Refusal{field, reason}) }

// index answers how a path names the item i of a list.
func index(i int) string { return fmt.Sprintf("[%d]", i) }

// together answers what of the Sandbox is refused because of what else it
// holds or leaves out.
func together(sandbox *v1beta1.Sandbox, runtimes []string) []Refusal {
	var r refusals
	if len(validation.IsDNS1123Label(sandbox.Name)) > 0 {
		r.add("metadata.name", "the name is not a DNS label")
	}
	if len(validation.IsDNS1123Label(sandbox.Namespace)) > 0 {
		r.add("metadata.namespace", "the namespace is not a DNS label")
	}
	pod := sandbox.Spec.PodTemplate.Spec
	if pod.RuntimeClassName == nil || !slices.Contains(runtimes, *pod.RuntimeClassName) {
		r.add(podSpec+".runtimeClassName", "the field names no micad of this host: it has "+strings.Join(slices.Sorted(slices.Values(runtimes)), ", "))
	}
	if !slices.Contains([]corev1.RestartPolicy{"", corev1.RestartPolicyAlways, corev1.RestartPolicyOnFailure, corev1.RestartPolicyNever}, pod.RestartPolicy) {
		r.add(podSpec+".restartPolicy", "the value is not Always, OnFailure or Never")
	}
	if s := pod.TerminationGracePeriodSeconds; s != nil && *s < 0 {
		r.add(podSpec+".terminationGracePeriodSeconds", "the value is less than zero")
	}
	if pod.Resources != nil {
		limits(&r, podSpec+".resources", *pod.Resources)
		_, cpu := pod.Resources.Limits[corev1.ResourceCPU]
		_, memory := pod.Resources.Limits[corev1.ResourceMemory]
		if cpu != memory {
			r.add(podSpec+".resources.limits", "the computer's own limits need both cpu and memory")
		}
	}
	volumes(&r, pod)
	if len(pod.Containers) == 0 {
		r.add(podSpec+".containers", "a computer needs a container")
	}
	names := map[string]bool{}
	for _, list := range []struct {
		name string
		held []corev1.Container
	}{{"initContainers", pod.InitContainers}, {"containers", pod.Containers}} {
		for i, c := range list.held {
			at := podSpec + "." + list.name + index(i)
			name(&r, at+".name", c.Name, names)
			container(&r, at, c, pod)
		}
	}
	return r
}

// name refuses a name that is not a DNS label or that seen has, and adds it.
func name(r *refusals, at, name string, seen map[string]bool) {
	if len(validation.IsDNS1123Label(name)) > 0 {
		r.add(at, "the name is not a DNS label")
	} else if seen[name] {
		r.add(at, "another has the name")
	}
	seen[name] = true
}

func volumes(r *refusals, pod corev1.PodSpec) {
	names := map[string]bool{}
	for i, v := range pod.Volumes {
		at := podSpec + ".volumes" + index(i)
		name(r, at+".name", v.Name, names)
		if v.Image != nil && v.Image.Reference == "" {
			r.add(at+".image.reference", "the volume names no image")
		}
		switch v.VolumeSource {
		case corev1.VolumeSource{}:
			r.add(at, "the volume names no source")
		case corev1.VolumeSource{EmptyDir: v.EmptyDir}, corev1.VolumeSource{Image: v.Image}:
		default:
			if v.EmptyDir != nil || v.Image != nil {
				r.add(at, "the volume names more than one source")
			}
		}
	}
}

func container(r *refusals, at string, c corev1.Container, pod corev1.PodSpec) {
	if c.Image == "" {
		r.add(at+".image", "the container names no image")
	}
	if c.WorkingDir != "" && !absolute(c.WorkingDir) {
		r.add(at+".workingDir", "the path is not absolute and clean")
	}
	env := map[string]bool{}
	for i, e := range c.Env {
		switch {
		case e.Name == "" || strings.Contains(e.Name, "="):
			r.add(at+".env"+index(i)+".name", "the name is empty or holds =")
		case env[e.Name]:
			r.add(at+".env"+index(i)+".name", "another has the name")
		case e.Value != "" && e.ValueFrom != nil:
			r.add(at+".env"+index(i)+".valueFrom", "the variable has a value too")
		case e.ValueFrom != nil && *e.ValueFrom == (corev1.EnvVarSource{}):
			r.add(at+".env"+index(i)+".valueFrom", "the field names no source")
		}
		env[e.Name] = true
	}
	limits(r, at+".resources", c.Resources)
	mounts(r, at, c, pod)
	user(r, at, c, pod)
}

func mounts(r *refusals, at string, c corev1.Container, pod corev1.PodSpec) {
	paths := map[string]bool{}
	for i, m := range c.VolumeMounts {
		at := at + ".volumeMounts" + index(i)
		if !slices.ContainsFunc(pod.Volumes, func(v corev1.Volume) bool { return v.Name == m.Name }) {
			r.add(at+".name", "the computer has no volume of the name")
		}
		switch {
		case !absolute(m.MountPath) || m.MountPath == "/":
			r.add(at+".mountPath", "the path is not absolute and clean, or is the root")
		case paths[m.MountPath]:
			r.add(at+".mountPath", "another mount has the path")
		}
		paths[m.MountPath] = true
		if s := m.SubPath; s != "" && (path.IsAbs(s) || path.Clean(s) != s || s == ".." || strings.HasPrefix(s, "../")) {
			r.add(at+".subPath", "the path is not a clean one below the volume")
		}
	}
}

// user refuses a user that cannot be given as it is asked for. The image's
// own user is known to the guest alone.
func user(r *refusals, at string, c corev1.Container, pod corev1.PodSpec) {
	u, own := UserOf(pod, c), c.SecurityContext
	if own == nil {
		own = &corev1.SecurityContext{}
	}
	where := func(field string, ofContainer bool) string {
		if ofContainer {
			return at + ".securityContext." + field
		}
		return podSpec + ".securityContext." + field
	}
	nonRoot := where("runAsNonRoot", own.RunAsNonRoot != nil)
	switch {
	case u.NonRoot && u.User == nil:
		r.add(nonRoot, "name the user in runAsUser: the image's is not known before it runs")
	case u.NonRoot && *u.User == 0:
		r.add(nonRoot, "runAsUser is root")
	}
	if u.Group != nil && u.User == nil {
		r.add(where("runAsGroup", own.RunAsGroup != nil), "a group needs runAsUser")
	}
}

// User is who a container's process runs as by its Pod: the container's own
// setting, else the Pod's. A nil User is the image's.
type User struct {
	User, Group *int64
	NonRoot     bool
}

// UserOf answers the User of the container c of pod.
func UserOf(pod corev1.PodSpec, c corev1.Container) User {
	var u User
	if sc := pod.SecurityContext; sc != nil {
		u = User{User: sc.RunAsUser, Group: sc.RunAsGroup, NonRoot: sc.RunAsNonRoot != nil && *sc.RunAsNonRoot}
	}
	if sc := c.SecurityContext; sc != nil {
		if sc.RunAsUser != nil {
			u.User = sc.RunAsUser
		}
		if sc.RunAsGroup != nil {
			u.Group = sc.RunAsGroup
		}
		if sc.RunAsNonRoot != nil {
			u.NonRoot = *sc.RunAsNonRoot
		}
	}
	return u
}

// limits refuses a request that no limit covers. A computer has what its
// limits say and one host reserves nothing beside it, so a request alone would
// be a promise nobody keeps. The storage of a container is its request where it
// states no limit.
func limits(r *refusals, at string, held corev1.ResourceRequirements) {
	for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourceEphemeralStorage} {
		request, ok := held.Requests[name]
		if !ok {
			continue
		}
		limit, limited := held.Limits[name]
		switch {
		case !limited && name != corev1.ResourceEphemeralStorage:
			r.add(at+".requests."+string(name), "a computer is made by its limits: state the limit too")
		case limited && request.Cmp(limit) > 0:
			r.add(at+".requests."+string(name), "the request is more than the limit")
		}
	}
}

// absolute answers whether p is an absolute path with no "." or ".." in it
// and no slash at its end.
func absolute(p string) bool { return path.IsAbs(p) && path.Clean(p) == p }

// Image is one image a Sandbox names, and the path of the field that does.
type Image struct{ Field, Reference string }

// Images answers every image the Sandbox names: its containers' and those it
// has volumes of.
func Images(sandbox *v1beta1.Sandbox) []Image {
	pod := sandbox.Spec.PodTemplate.Spec
	var images []Image
	for i, c := range pod.InitContainers {
		images = append(images, Image{podSpec + ".initContainers" + index(i) + ".image", c.Image})
	}
	for i, c := range pod.Containers {
		images = append(images, Image{podSpec + ".containers" + index(i) + ".image", c.Image})
	}
	for i, v := range pod.Volumes {
		if v.Image != nil {
			images = append(images, Image{podSpec + ".volumes" + index(i) + ".image.reference", v.Image.Reference})
		}
	}
	return images
}
