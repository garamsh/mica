package release

import (
	"encoding/json"
	"fmt"
)

// The VMMs a release ships, by the name each micad reports, at the one version
// its Driver is written against. A change of a version keeps every VM saved
// under the one before from being restored (ADR 0211).
const (
	Firecracker            = "firecracker"
	FirecrackerVersion     = "1.17.0"
	CloudHypervisor        = "cloud-hypervisor"
	CloudHypervisorVersion = "54.0"
)

// ShippedVMMs answers the version of each VMM, by name, that the release tag
// ships. A program knows only its own release's, so any other tag, and every
// tag for a build that was not stamped, is an error.
func ShippedVMMs(tag string) (map[string]string, error) {
	if version == "" {
		return nil, fmt.Errorf("this program was built from a checkout and is of no release")
	}
	if !Same(version, tag) {
		return nil, fmt.Errorf("this program is of %s and knows only that release's VMMs", version)
	}
	return map[string]string{Firecracker: FirecrackerVersion, CloudHypervisor: CloudHypervisorVersion}, nil
}

// Same answers whether two tags name one release, a leading v or not. A tag
// that is not a release's is the same as none.
func Same(a, b string) bool {
	x, err := Parse(a)
	if err != nil {
		return false
	}
	y, err := Parse(b)
	return err == nil && x == y
}

// AnnotationNodeVMMs is the annotation each node agent writes on its Node, the
// VMM each of its handlers starts and restores VMs with, as JSON of NodeVMMs,
// which mica compares with a release's (ADR 0211).
const AnnotationNodeVMMs = "mica.garam.sh/vmms"

// ConditionVMMReplaced is the Sandbox condition the node agent writes while
// the Sandbox's VM runs in a VMM of another version than the node restores a
// VM with, as after an upgrade: a snapshot of it is not restored there. Its
// message names both. It is absent otherwise (ADR 0211).
const ConditionVMMReplaced = "mica.garam.sh/VMMReplaced"

// VMM is a VMM's name and version, as micad reports them.
type VMM struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// NodeVMMs is the value of AnnotationNodeVMMs.
type NodeVMMs struct {
	// Release is the node agent that wrote it. A node agent from before the
	// annotation leaves it as it is, so a reader takes it only while the node
	// agent running is of this release.
	Release string `json:"release"`
	// Handlers are the VMMs of every containerd runtime handler the node
	// serves. The VMM of one whose micad has not answered is empty.
	Handlers map[string]VMM `json:"handlers"`
}

// ParseNodeVMMs reads the value of AnnotationNodeVMMs.
func ParseNodeVMMs(value string) (NodeVMMs, error) {
	var n NodeVMMs
	if err := json.Unmarshal([]byte(value), &n); err != nil {
		return NodeVMMs{}, fmt.Errorf("%s is not JSON of a release and its handlers' VMMs: %w", AnnotationNodeVMMs, err)
	}
	return n, nil
}

// String answers the annotation's value.
func (n NodeVMMs) String() string {
	b, _ := json.Marshal(n)
	return string(b)
}
