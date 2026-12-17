package node

import (
	"encoding/json"
	"fmt"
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
)

// ociSpec is the part of an OCI runtime specification the node agent reads.
type ociSpec struct {
	Process     *ociProcess       `json:"process"`
	Annotations map[string]string `json:"annotations"`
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

func (s *ociSpec) pod() pod {
	return pod{
		Namespace: s.Annotations[annotationSandboxNamespace],
		Name:      s.Annotations[annotationSandboxName],
		UID:       s.Annotations[annotationSandboxUID],
	}
}
