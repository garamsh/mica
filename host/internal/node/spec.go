package node

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The CRI plugin's annotations the node agent reads from a spec.
const (
	annotationImageName        = "io.kubernetes.cri.image-name"
	annotationSandboxNamespace = "io.kubernetes.cri.sandbox-namespace"
	annotationSandboxName      = "io.kubernetes.cri.sandbox-name"
	annotationSandboxUID       = "io.kubernetes.cri.sandbox-uid"
	annotationContainerName    = "io.kubernetes.cri.container-name"
	// The sandbox's figures, which the kubelet states of the Pod.
	annotationSandboxCPUQuota  = "io.kubernetes.cri.sandbox-cpu-quota"
	annotationSandboxCPUPeriod = "io.kubernetes.cri.sandbox-cpu-period"
	annotationSandboxMemory    = "io.kubernetes.cri.sandbox-memory"
)

// ociSpec is the part of an OCI runtime specification the node agent reads.
type ociSpec struct {
	Process     *ociProcess       `json:"process"`
	Root        *ociRoot          `json:"root"`
	Linux       *ociLinux         `json:"linux"`
	Annotations map[string]string `json:"annotations"`
}

// ociRoot is the part of an OCI root object the node agent reads.
type ociRoot struct {
	Readonly bool `json:"readonly"`
}

// ociCapabilities is an OCI process's capability sets.
type ociCapabilities struct {
	Bounding  []string `json:"bounding"`
	Effective []string `json:"effective"`
	Permitted []string `json:"permitted"`
}

// ociLinux is the part of an OCI linux object the node agent reads: the
// resources the CRI plugin writes from the container's limits and requests.
type ociLinux struct {
	Resources  *ociResources  `json:"resources"`
	Namespaces []ociNamespace `json:"namespaces"`
}

// ociNamespace is a namespace an OCI spec names, by its type and, when it
// joins one, its path.
type ociNamespace struct {
	Type string `json:"type"`
	Path string `json:"path"`
}

// sharesPID answers whether the spec joins the PID namespace of another
// process, as a container of a Pod that shares one does.
func (s *ociSpec) sharesPID() bool {
	if s.Linux == nil {
		return false
	}
	return slices.ContainsFunc(s.Linux.Namespaces, func(n ociNamespace) bool { return n.Type == "pid" && n.Path != "" })
}

type ociResources struct {
	CPU    *ociCPU    `json:"cpu"`
	Memory *ociMemory `json:"memory"`
}

type ociCPU struct {
	Quota  *int64  `json:"quota"`
	Period *uint64 `json:"period"`
}

type ociMemory struct {
	Limit *int64 `json:"limit"`
}

// ociProcess is the part of an OCI process object the node agent reads.
type ociProcess struct {
	Terminal    bool     `json:"terminal"`
	ConsoleSize *ociSize `json:"consoleSize"`
	User        ociUser  `json:"user"`
	Args        []string `json:"args"`
	Env         []string `json:"env"`
	Cwd         string   `json:"cwd"`
	// Capabilities and NoNewPrivileges are what containerd wrote from the
	// container's security context.
	Capabilities    *ociCapabilities `json:"capabilities"`
	NoNewPrivileges bool             `json:"noNewPrivileges"`
}

// capabilities answers the capabilities the process holds: the union of its
// bounding, effective and permitted sets, each once, in the order the sets
// list them. A spec with no sets answers none.
func (p *ociProcess) capabilities() []string {
	if p.Capabilities == nil {
		return nil
	}
	var caps []string
	for _, set := range [][]string{p.Capabilities.Bounding, p.Capabilities.Effective, p.Capabilities.Permitted} {
		for _, c := range set {
			if !slices.Contains(caps, c) {
				caps = append(caps, c)
			}
		}
	}
	return caps
}

type ociSize struct {
	Height uint32 `json:"height"`
	Width  uint32 `json:"width"`
}

type ociUser struct {
	UID uint32 `json:"uid"`
	GID uint32 `json:"gid"`
	// AdditionalGids are the groups containerd made of the image's /etc/group
	// and the Pod's security context.
	AdditionalGids []uint32 `json:"additionalGids"`
}

func parseSpec(raw []byte) (*ociSpec, error) {
	var s ociSpec
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("the spec is not an OCI runtime specification: %w", err)
	}
	return &s, nil
}

func parseProcess(raw []byte) (*ociProcess, error) {
	var p ociProcess
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("the process is not an OCI process object: %w", err)
	}
	if len(p.Args) == 0 || p.Args[0] == "" {
		return nil, fmt.Errorf("the process has no args")
	}
	return &p, nil
}

// user answers the process's user in the OCI image-config form micad takes.
func (p *ociProcess) user() string {
	return strconv.FormatUint(uint64(p.User.UID), 10) + ":" + strconv.FormatUint(uint64(p.User.GID), 10)
}

// envMap answers the process's "NAME=value" list by name; an entry with no
// "=" or an empty name is refused.
func (p *ociProcess) envMap() (map[string]string, error) {
	env := make(map[string]string, len(p.Env))
	for _, kv := range p.Env {
		name, value, ok := strings.Cut(kv, "=")
		if !ok || name == "" {
			return nil, fmt.Errorf("env entry %q is not NAME=value", kv)
		}
		env[name] = value
	}
	return env, nil
}

// digestRef is an image reference pinned by digest, with or without a tag.
var digestRef = regexp.MustCompile(`^([^@]+)@(sha256:[0-9a-f]{64})$`)

// imageRef answers the repository and digest of the image a container's spec
// names. micad pulls by digest alone, so a reference by tag is refused.
func (s *ociSpec) imageRef() (repository, digest string, err error) {
	name := s.Annotations[annotationImageName]
	if name == "" {
		return "", "", fmt.Errorf("the spec has no %s annotation", annotationImageName)
	}
	return SplitImage(name)
}

// SplitImage answers the repository and digest of an image reference pinned by
// digest, and refuses another.
func SplitImage(name string) (repository, digest string, err error) {
	m := digestRef.FindStringSubmatch(name)
	if m == nil {
		return "", "", fmt.Errorf("image %q is not pinned by a sha256 digest", name)
	}
	repository = m[1]
	// A tag before the digest is dropped: the digest names the image.
	if slash := strings.LastIndexByte(repository, '/'); strings.LastIndexByte(repository, ':') > slash {
		repository = repository[:strings.LastIndexByte(repository, ':')]
	}
	return repository, m[2], nil
}

// limits answers the vCPUs and memory the container's limits give its VM, from
// the spec's linux.resources: the CPU quota over its period rounded up, and
// the memory limit rounded down to a multiple of 2 MiB. A limit the spec does
// not state is zero.
func (s *ociSpec) limits() (vcpus uint32, memoryBytes uint64, err error) {
	if s.Linux == nil || s.Linux.Resources == nil {
		return 0, 0, nil
	}
	res := s.Linux.Resources
	if cpu := res.CPU; cpu != nil && cpu.Quota != nil && *cpu.Quota > 0 && cpu.Period != nil && *cpu.Period > 0 {
		quota, period := uint64(*cpu.Quota), *cpu.Period
		n := quota/period + min(quota%period, 1)
		if n > math.MaxUint32 {
			return 0, 0, fmt.Errorf("the container's CPU limit of %d CPUs is more than a VM has", n)
		}
		vcpus = uint32(n)
	}
	if mem := res.Memory; mem != nil && mem.Limit != nil && *mem.Limit > 0 {
		memoryBytes = uint64(*mem.Limit) / memoryStep * memoryStep
		if memoryBytes == 0 {
			return 0, 0, fmt.Errorf("the container's memory limit of %d bytes is less than the %d a VM takes", *mem.Limit, memoryStep)
		}
	}
	return vcpus, memoryBytes, nil
}

func (s *ociSpec) pod() pod {
	return pod{
		Namespace: s.Annotations[annotationSandboxNamespace],
		Name:      s.Annotations[annotationSandboxName],
		UID:       s.Annotations[annotationSandboxUID],
	}
}

// networkNamespace answers the path of the network namespace the spec
// joins, which for a Pod's sandbox is the one the CRI plugin made and the
// CNI set up; empty when it joins none.
func (s *ociSpec) networkNamespace() string {
	if s.Linux == nil {
		return ""
	}
	for _, n := range s.Linux.Namespaces {
		if n.Type == "network" {
			return n.Path
		}
	}
	return ""
}

// containerLimits answers the container's CPU limit in milli-CPUs and its
// memory limit in bytes, from the spec's linux.resources; a limit the spec does
// not state is zero.
func (s *ociSpec) containerLimits() (cpuMillis, memoryBytes uint64, err error) {
	if s.Linux == nil || s.Linux.Resources == nil {
		return 0, 0, nil
	}
	res := s.Linux.Resources
	if cpu := res.CPU; cpu != nil && cpu.Quota != nil && *cpu.Quota > 0 && cpu.Period != nil && *cpu.Period > 0 {
		cpuMillis = uint64(*cpu.Quota) * 1000 / *cpu.Period
	}
	if mem := res.Memory; mem != nil && mem.Limit != nil && *mem.Limit > 0 {
		memoryBytes = uint64(*mem.Limit)
	}
	return cpuMillis, memoryBytes, nil
}
