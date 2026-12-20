package node

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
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
)

// ociSpec is the part of an OCI runtime specification the node agent reads.
type ociSpec struct {
	Process     *ociProcess       `json:"process"`
	Linux       *ociLinux         `json:"linux"`
	Annotations map[string]string `json:"annotations"`
}

// ociLinux is the part of an OCI linux object the node agent reads: the
// resources the CRI plugin writes from the container's limits and requests.
type ociLinux struct {
	Resources *ociResources `json:"resources"`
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
}

type ociSize struct {
	Height uint32 `json:"height"`
	Width  uint32 `json:"width"`
}

type ociUser struct {
	UID uint32 `json:"uid"`
	GID uint32 `json:"gid"`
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

// user answers the process's user in the OCI image-config form mvmd takes.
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
// names. mvmd pulls by digest alone, so a reference by tag is refused.
func (s *ociSpec) imageRef() (repository, digest string, err error) {
	name := s.Annotations[annotationImageName]
	if name == "" {
		return "", "", fmt.Errorf("the spec has no %s annotation", annotationImageName)
	}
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
