package node

import (
	"context"
	"fmt"
	"maps"
	"math"
	"path"
	"reflect"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// annotationDefaultContainer is the Pod annotation kubectl reads for the
// container a command with no -c acts on; the node agent's main container is
// the one it names (ADR 0193 item 6.1).
const annotationDefaultContainer = "kubectl.kubernetes.io/default-container"

// The name prefix and mount path of the service account token volume
// Kubernetes' admission adds to a Pod.
const (
	tokenVolumePrefix = "kube-api-access-"
	tokenMountPath    = "/var/run/secrets/kubernetes.io/serviceaccount"
)

// role is how a Pod's container runs: an init container to its end, a sidecar
// beside the others, or a regular container.
type role string

const (
	roleInit    role = "init"
	roleSidecar role = "sidecar"
	roleRegular role = "regular"
)

// layoutContainer is a container of a Pod as its spec states it.
type layoutContainer struct {
	Name string `json:"name"`
	Role role   `json:"role"`
	// Image is the image reference the spec names, and Digest its digest.
	Image  string `json:"image"`
	Digest string `json:"digest,omitempty"`
	// Mounts are the container's mounts of the Machine's volumes, and
	// Ephemeral its ephemeral storage in bytes, zero where the spec states
	// none.
	Mounts    []layoutMount `json:"mounts,omitempty"`
	Ephemeral uint64        `json:"ephemeral,omitempty"`
	// RunAsNonRoot is the container's runAsNonRoot, else its Pod's: its
	// process may not run as uid 0.
	RunAsNonRoot bool `json:"runAsNonRoot,omitempty"`
}

// layoutMount is a container's mount of one of the Machine's volumes.
type layoutMount struct {
	Volume   string `json:"volume"`
	Path     string `json:"path"`
	SubPath  string `json:"subPath,omitempty"`
	ReadOnly bool   `json:"readOnly,omitempty"`
}

// podLayout is what a Pod's spec says of its containers, read at the
// sandbox's create: the containers in the order they start, and the main one.
type podLayout struct {
	Containers []layoutContainer `json:"containers"`
	// Main is the container a node API call without a container acts on.
	Main string `json:"main,omitempty"`
}

// has answers whether name is a regular container or a sidecar of the Pod,
// the containers a node API call may name.
func (l *podLayout) has(name string) bool {
	return slices.ContainsFunc(l.Containers, func(c layoutContainer) bool { return c.Name == name && c.Role != roleInit })
}

// find answers the Pod's container named name.
func (l *podLayout) find(name string) (layoutContainer, bool) {
	for _, c := range l.Containers {
		if c.Name == name {
			return c, true
		}
	}
	return layoutContainer{}, false
}

// regulars answers how many regular containers the Pod has, which have all
// started before a restored VM's untaken containers go.
func (l *podLayout) regulars() int {
	n := 0
	for _, c := range l.Containers {
		if c.Role == roleRegular {
			n++
		}
	}
	return n
}

// newLayout answers the layout of spec: its init containers, a sidecar being
// one with restartPolicy Always, then its regular containers. The main
// container is the annotation's, when it names one that is not an init
// container, else the first regular container.
func newLayout(spec corev1.PodSpec, annotations map[string]string, volumes []*v1alpha2.Volume) *podLayout {
	l := &podLayout{}
	add := func(c corev1.Container, r role) {
		_, digest := splitDigest(c.Image)
		l.Containers = append(l.Containers, layoutContainer{Name: c.Name, Role: r, Image: c.Image, Digest: digest, Mounts: mountsOf(c, volumes), Ephemeral: ephemeralOf(c, 0), RunAsNonRoot: runAsNonRoot(spec.SecurityContext, c.SecurityContext)})
	}
	for _, c := range spec.InitContainers {
		if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			add(c, roleSidecar)
		} else {
			add(c, roleInit)
		}
	}
	for _, c := range spec.Containers {
		add(c, roleRegular)
	}
	if name := annotations[annotationDefaultContainer]; name != "" && l.has(name) {
		l.Main = name
		return l
	}
	for _, c := range l.Containers {
		if c.Role == roleRegular {
			l.Main = c.Name
			break
		}
	}
	return l
}

// runAsNonRoot answers a container's runAsNonRoot: its own where it sets one,
// else its Pod's, as the kubelet reads it.
func runAsNonRoot(pod *corev1.PodSecurityContext, c *corev1.SecurityContext) bool {
	if c != nil && c.RunAsNonRoot != nil {
		return *c.RunAsNonRoot
	}
	return pod != nil && pod.RunAsNonRoot != nil && *pod.RunAsNonRoot
}

// splitDigest answers the repository and the digest of an image reference
// pinned by digest, and the reference with an empty digest otherwise.
func splitDigest(image string) (repository, digest string) {
	m := digestRef.FindStringSubmatch(image)
	if m == nil {
		return image, ""
	}
	return m[1], m[2]
}

// podVolumes answers the Machine's volumes for the Pod's emptyDir and image
// volumes and for each claim a container mounts, whose place on the node is
// placeClaims'. An image volume is named by its digest and a reference by tag is
// refused. A volume of another kind is refused when a container mounts it,
// except the service account token, which is left out of the VM.
func podVolumes(spec corev1.PodSpec) (volumes []*v1alpha2.Volume, pulls []*v1alpha2.ImageRef, err error) {
	for _, v := range spec.Volumes {
		switch {
		case v.EmptyDir != nil && v.EmptyDir.Medium == corev1.StorageMediumMemory:
			size := uint64(0)
			if l := v.EmptyDir.SizeLimit; l != nil && l.Value() > 0 {
				size = uint64(l.Value())
			}
			volumes = append(volumes, &v1alpha2.Volume{Name: v.Name, Medium: v1alpha2.VolumeMedium_VOLUME_MEDIUM_MEMORY, SizeBytes: size})
		case v.EmptyDir != nil:
			volumes = append(volumes, &v1alpha2.Volume{Name: v.Name, Medium: v1alpha2.VolumeMedium_VOLUME_MEDIUM_DISK})
		case v.Image != nil:
			repository, digest := splitDigest(v.Image.Reference)
			if digest == "" {
				return nil, nil, fmt.Errorf("the image volume %q names %q, which is not pinned by a sha256 digest", v.Name, v.Image.Reference)
			}
			volumes = append(volumes, &v1alpha2.Volume{Name: v.Name, Medium: v1alpha2.VolumeMedium_VOLUME_MEDIUM_IMAGE, ImageDigest: digest})
			pulls = append(pulls, &v1alpha2.ImageRef{Repository: trimTag(repository), Digest: digest})
		case v.PersistentVolumeClaim != nil:
			if len(mountPaths(spec, v.Name)) == 0 {
				continue
			}
			vol, err := claimVolume(spec, v)
			if err != nil {
				return nil, nil, err
			}
			volumes = append(volumes, vol)
		default:
			// A kind the VM carries gets a case above; every other one ends here.
			if paths := mountPaths(spec, v.Name); len(paths) > 0 && !isServiceAccountToken(v, paths) {
				return nil, nil, fmt.Errorf("the volume %q is of kind %s, which a MICA VM does not carry: use an emptyDir, a persistentVolumeClaim or an image volume, or remove its mount", v.Name, volumeKind(v))
			}
		}
	}
	return volumes, pulls, nil
}

// mountPaths answers where the Pod's containers and init containers mount the
// volume named name, a block device's path included.
func mountPaths(spec corev1.PodSpec, name string) []string {
	var paths []string
	for _, c := range slices.Concat(spec.InitContainers, spec.Containers) {
		for _, m := range c.VolumeMounts {
			if m.Name == name {
				paths = append(paths, path.Clean(m.MountPath))
			}
		}
		for _, d := range c.VolumeDevices {
			if d.Name == name {
				paths = append(paths, d.DevicePath)
			}
		}
	}
	return paths
}

// isServiceAccountToken answers whether v, mounted at paths, is the token
// volume Kubernetes adds to a Pod by itself.
func isServiceAccountToken(v corev1.Volume, paths []string) bool {
	return v.Projected != nil && strings.HasPrefix(v.Name, tokenVolumePrefix) &&
		!slices.ContainsFunc(paths, func(p string) bool { return p != tokenMountPath })
}

// volumeKind answers the name a Pod's spec gives v's source, such as
// configMap.
func volumeKind(v corev1.Volume) string {
	source := reflect.ValueOf(v.VolumeSource)
	for i := range source.NumField() {
		if !source.Field(i).IsNil() {
			name, _, _ := strings.Cut(source.Type().Field(i).Tag.Get("json"), ",")
			return name
		}
	}
	return "unknown"
}

// trimTag answers a repository without the tag its reference has before the
// digest.
func trimTag(repository string) string {
	if i := strings.LastIndexByte(repository, ':'); i > strings.LastIndexByte(repository, '/') {
		return repository[:i]
	}
	return repository
}

// mountsOf answers the container's mounts of the Machine's volumes, from the
// Pod's volumeMounts.
func mountsOf(c corev1.Container, volumes []*v1alpha2.Volume) []layoutMount {
	var mounts []layoutMount
	for _, m := range c.VolumeMounts {
		if !slices.ContainsFunc(volumes, func(v *v1alpha2.Volume) bool { return v.GetName() == m.Name }) {
			continue
		}
		mounts = append(mounts, layoutMount{Volume: m.Name, Path: path.Clean(m.MountPath), SubPath: m.SubPath, ReadOnly: m.ReadOnly})
	}
	return mounts
}

// figure is a container's CPU in milli-CPUs and memory in bytes.
type figure struct{ cpu, memory uint64 }

func (f figure) plus(o figure) figure { return figure{f.cpu + o.cpu, f.memory + o.memory} }

func (f figure) most(o figure) figure { return figure{max(f.cpu, o.cpu), max(f.memory, o.memory)} }

// podLimit answers the Pod's CPU in milli-CPUs and memory in bytes by the
// Pod limit rule (ADR 0193 item 4.1): the Pod's own limits when it sets them;
// otherwise the larger of the sum over the regular containers and every
// sidecar and, for each init container, its figure plus the sidecars started
// before it. A container that states no figure counts the defaults.
func podLimit(spec corev1.PodSpec, defaults MachineDefaults) figure {
	if l := spec.Resources; l != nil {
		cpu, memory := l.Limits.Cpu(), l.Limits.Memory()
		if cpu.MilliValue() > 0 && memory.Value() > 0 {
			return figure{uint64(cpu.MilliValue()), uint64(memory.Value())}
		}
	}
	of := func(c corev1.Container) figure {
		f := figure{cpu: uint64(c.Resources.Limits.Cpu().MilliValue()), memory: uint64(c.Resources.Limits.Memory().Value())}
		if f.cpu == 0 {
			f.cpu = uint64(defaults.VCPUs) * 1000
		}
		if f.memory == 0 {
			f.memory = defaults.MemoryBytes
		}
		return f
	}
	var sidecars, peak figure
	for _, c := range spec.InitContainers {
		if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			sidecars = sidecars.plus(of(c))
			peak = peak.most(sidecars)
			continue
		}
		peak = peak.most(sidecars.plus(of(c)))
	}
	total := sidecars
	for _, c := range spec.Containers {
		total = total.plus(of(c))
	}
	return total.most(peak)
}

// ephemeralOf answers a container's ephemeral-storage limit, else request, and
// the default for a container that states neither.
func ephemeralOf(c corev1.Container, def uint64) uint64 {
	q, ok := c.Resources.Limits[corev1.ResourceEphemeralStorage]
	if !ok {
		q = c.Resources.Requests[corev1.ResourceEphemeralStorage]
	}
	if q.Value() > 0 {
		return uint64(q.Value())
	}
	return def
}

// podSize answers the size of the Pod's VM: its vCPUs and memory by podLimit,
// its root disk the sum of every container's ephemeral storage and each disk
// emptyDir's sizeLimit, a claim's disk being its own, the CPU rounded up to whole vCPUs and the memory and
// the disk rounded down once.
func podSize(spec corev1.PodSpec, defaults MachineDefaults) (machineSize, error) {
	limit := podLimit(spec, defaults)
	vcpus := (limit.cpu + 999) / 1000
	if vcpus > math.MaxUint32 {
		return machineSize{}, fmt.Errorf("the Pod's CPU limit of %d milli-CPUs is more than a VM has", limit.cpu)
	}
	memory := limit.memory / memoryStep * memoryStep
	if memory == 0 {
		return machineSize{}, fmt.Errorf("the Pod's memory limit of %d bytes is less than the %d a VM takes", limit.memory, memoryStep)
	}
	var disk uint64
	for _, c := range slices.Concat(spec.InitContainers, spec.Containers) {
		disk += ephemeralOf(c, defaults.RootDiskBytes)
	}
	for _, v := range spec.Volumes {
		if e := v.EmptyDir; e != nil && e.Medium != corev1.StorageMediumMemory && e.SizeLimit != nil && e.SizeLimit.Value() > 0 {
			disk += uint64(e.SizeLimit.Value())
		}
	}
	return machineSize{resources: &v1alpha2.Resources{CpuCount: uint32(vcpus), MemoryBytes: memory}, rootDiskBytes: disk / diskStep * diskStep}, nil
}

// hasFieldRef answers whether any container's env reads a Pod field other
// than metadata.namespace, which a template shared by Pods of other names
// would bake in (ADR 0193 item 5.3).
func hasFieldRef(spec corev1.PodSpec) bool {
	for _, c := range slices.Concat(spec.InitContainers, spec.Containers) {
		for _, e := range c.Env {
			if f := e.ValueFrom; f != nil && (f.FieldRef != nil && f.FieldRef.FieldPath != "metadata.namespace" || f.ResourceFieldRef != nil || f.ConfigMapKeyRef != nil || f.SecretKeyRef != nil) {
				return true
			}
		}
		if len(c.EnvFrom) > 0 {
			return true
		}
	}
	return false
}

// podPlan is what a Pod's spec says the sandbox's VM is: its size, volumes
// and containers, the images its image volumes name, the Pod's annotations and
// its spec, nil without a Pod read.
type podPlan struct {
	layout  *podLayout
	spec    *corev1.PodSpec
	size    machineSize
	volumes []*v1alpha2.Volume
	pulls   []*v1alpha2.ImageRef
	// claims are the claim volumes among the volumes.
	claims []heldClaim
	// declared is what the Pod declares, nil without a Pod read.
	declared *declaration
	// share says the Pod's containers share one PID namespace.
	share bool
	// annotations are the Pod's, else the sandbox spec's.
	annotations map[string]string
}

// images answers the digests of the Pod's containers by their Kubernetes
// names, which a snapshot a VM is restored from must have the same of.
func (p *podPlan) images() map[string]string {
	if p.layout == nil {
		return nil
	}
	images := make(map[string]string, len(p.layout.Containers))
	for _, c := range p.layout.Containers {
		images[c.Name] = c.Digest
	}
	return images
}

// planPod answers the plan of the Pod a sandbox's spec names, read from the
// API server; without a reader or a Pod name it is the sandbox spec's own
// figures and none of the rest. A Pod that cannot be read is errSizeNotRead.
func (s *Shim) planPod(ctx context.Context, spec *ociSpec) (*podPlan, error) {
	p := spec.pod()
	if s.pods == nil || p.Namespace == "" || p.Name == "" {
		cpu, memory := sandboxFigures(spec.Annotations)
		vcpus := max((cpu+999)/1000, 1)
		if cpu == 0 {
			vcpus = uint64(s.defaults.VCPUs)
		}
		if memory = memory / memoryStep * memoryStep; memory == 0 {
			memory = s.defaults.MemoryBytes
		}
		if vcpus > math.MaxUint32 {
			return nil, fmt.Errorf("the Pod's CPU limit of %d milli-CPUs is more than a VM has", cpu)
		}
		return &podPlan{
			annotations: spec.Annotations, share: spec.sharesPID(),
			size: machineSize{resources: &v1alpha2.Resources{CpuCount: uint32(vcpus), MemoryBytes: memory}, rootDiskBytes: s.defaults.RootDiskBytes},
		}, nil
	}
	return s.planOf(ctx, p, spec.Annotations)
}

// planOf answers the plan of the Pod p by the API server, with the Pod's
// annotations over the sandbox spec's.
func (s *Shim) planOf(ctx context.Context, p pod, annotations map[string]string) (*podPlan, error) {
	pod, err := s.pods.Pod(ctx, p.Namespace, p.Name)
	if err != nil {
		return nil, fmt.Errorf("%w: %s/%s: %v", errSizeNotRead, p.Namespace, p.Name, err)
	}
	if p.UID != "" && pod.UID != p.UID {
		return nil, fmt.Errorf("%w: %s/%s is another Pod than uid %s", errSizeNotRead, p.Namespace, p.Name, p.UID)
	}
	plan := &podPlan{spec: &pod.Spec, annotations: map[string]string{}}
	plan.share = pod.Spec.ShareProcessNamespace != nil && *pod.Spec.ShareProcessNamespace
	maps.Copy(plan.annotations, annotations)
	maps.Copy(plan.annotations, pod.Annotations)
	if plan.size, err = podSize(pod.Spec, s.defaults); err != nil {
		return nil, err
	}
	if plan.volumes, plan.pulls, err = podVolumes(pod.Spec); err != nil {
		return nil, err
	}
	if plan.claims, err = s.placeClaims(ctx, p, pod.UID, pod.Spec, plan.volumes); err != nil {
		return nil, err
	}
	plan.layout = newLayout(pod.Spec, plan.annotations, plan.volumes)
	if plan.declared, err = declarationOf(pod.Spec); err != nil {
		return nil, err
	}
	return plan, nil
}

// sandboxFigures answers the Pod figures the CRI plugin writes in a sandbox's
// annotations, for a Pod the API server is not read for: the CPU quota over
// its period in milli-CPUs and the memory, either zero where unstated.
func sandboxFigures(annotations map[string]string) (cpuMillis, memory uint64) {
	var quota, period int64
	_, _ = fmt.Sscan(annotations[annotationSandboxCPUQuota], &quota)
	_, _ = fmt.Sscan(annotations[annotationSandboxCPUPeriod], &period)
	if quota > 0 && period > 0 {
		cpuMillis = uint64(quota) * 1000 / uint64(period)
	}
	var mem int64
	_, _ = fmt.Sscan(strings.TrimSpace(annotations[annotationSandboxMemory]), &mem)
	if mem > 0 {
		memory = uint64(mem)
	}
	return cpuMillis, memory
}

// podImages answers the image digests of the containers of the Pod a Sandbox
// runs as, by their Kubernetes names.
func (s *Shim) podImages(sandbox nodeapi.Sandbox) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.recs.byPod(sandbox.Namespace, sandbox.Name)
	if c == nil {
		return nil
	}
	images := map[string]string{}
	for _, held := range s.recs.containersOf(c.ID) {
		images[held.KubernetesName] = held.ImageDigest
	}
	return images
}

// imagesMismatch answers why the images a snapshot was taken of are not the
// Pod's, or an empty string. They match by name: each container the snapshot
// and the Pod both name runs one image. A snapshot of one image, from before
// they were kept by name, needs one of the Pod's containers to run it. A Pod
// whose containers are not known matches.
func imagesMismatch(held map[string]string, single string, pod map[string]string) string {
	if pod == nil {
		return ""
	}
	for _, name := range slices.Sorted(maps.Keys(held)) {
		if want, ok := pod[name]; ok && want != held[name] {
			return fmt.Sprintf("container %q is of image %s, the Pod's of %s", name, held[name], want)
		}
	}
	if len(held) == 0 && single != "" && !slices.Contains(slices.Collect(maps.Values(pod)), single) {
		return fmt.Sprintf("it is of image %s, which no container of the Pod runs", single)
	}
	return ""
}
