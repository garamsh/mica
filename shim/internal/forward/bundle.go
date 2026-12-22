package forward

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/garamsh/mvmd/lib/shimapi/v1alpha1"
)

// The annotations containerd's CRI plugin sets on a container's OCI
// specification to say what it is in its Pod.
const (
	annotationContainerType = "io.kubernetes.cri.container-type"
	annotationSandboxID     = "io.kubernetes.cri.sandbox-id"
	containerTypeSandbox    = "sandbox"
	containerTypeContainer  = "container"
)

// bundleSpec is the part of a bundle's config.json the shim reads; the node
// agent receives the file whole.
type bundleSpec struct {
	Annotations map[string]string `json:"annotations"`
	Linux       *struct {
		CgroupsPath string `json:"cgroupsPath"`
	} `json:"linux"`
}

// bundle is what a create forwards from a bundle directory.
type bundle struct {
	spec       []byte
	kind       v1alpha1.ContainerKind
	sandboxID  string
	cgroupPath string
}

// readBundle reads the OCI specification in dir. A container the CRI plugin
// did not annotate is a sandbox of its own, as one `ctr run` makes.
func readBundle(containerID, dir string) (bundle, error) {
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		return bundle{}, fmt.Errorf("read bundle: %w", err)
	}
	var spec bundleSpec
	if err := json.Unmarshal(data, &spec); err != nil {
		return bundle{}, fmt.Errorf("bundle %s: %w: config.json: %v", dir, ErrInvalid, err)
	}
	b := bundle{spec: data}
	if spec.Linux != nil {
		b.cgroupPath = spec.Linux.CgroupsPath
	}
	switch kind := spec.Annotations[annotationContainerType]; kind {
	case "", containerTypeSandbox:
		b.kind, b.sandboxID = v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, containerID
	case containerTypeContainer:
		b.kind, b.sandboxID = v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER, spec.Annotations[annotationSandboxID]
		if b.sandboxID == "" {
			return bundle{}, fmt.Errorf("bundle %s: %w: a container without %s", dir, ErrInvalid, annotationSandboxID)
		}
	default:
		return bundle{}, fmt.Errorf("bundle %s: %w: %s %q", dir, ErrInvalid, annotationContainerType, kind)
	}
	return b, nil
}
