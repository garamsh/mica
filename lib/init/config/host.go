package config

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
)

// reportedLabels are the labels a host reports itself, which an operator cannot set: how it runs
// microVMs, metal or nested (naru ADR 0110 item 3).
var reportedLabels = []string{"mvmd.garam.sh/virtualization"}

// HostFile is the file init writes from spec.host, for mvm-hostd to read on each request
// (docs/architecture/naru/adr/0028-mvm-hostd-serves-the-host-api-and-keeps-mvmds-fencing-deadline.md).
// It is a file of spec.files that Parse derives, so a change to spec.host reaches a running Node
// by the apply that writes any file, with no reboot and no restart.
const HostFile = "/run/mvm-hostd/host.json"

// InitStatusFile is the file init writes for mvm-hostd to read on each request: the version init
// runs, the slot it booted from and how the last upgrade ended, which GET /v1/host reports. init
// rewrites it each time an upgrade ends.
const InitStatusFile = "/run/mvm-hostd/init.json"

// Host is where the Node is and how it is told apart: the region and labels mvm-hostd reports.
type Host struct {
	// Region is a DNS label.
	Region string `yaml:"region"`
	// Labels are label pairs: a key of a name and an optional DNS-subdomain prefix, and a value.
	Labels map[string]string `yaml:"labels,omitempty"`
	// Network is what mvm-hostd keeps the virtual networks from, and the egress and tunnel it
	// uses. It is nil when the host runs none.
	Network *HostNetwork `yaml:"network,omitempty"`
	// Orch is how mvm-hostd enrolls with orch. It is nil when the host does not enroll.
	Orch *HostOrch `yaml:"orch,omitempty"`
	// RevocationPublicKey is the PKIX PEM of the key that signs the revocation list. With it
	// mvm-hostd refuses a client certificate on the list, orch's among them, and every client while
	// no list newer than RevocationMaxAge can be had. Without it no revocation is checked. The list
	// is read from the signer on this Node when spec.signer is set, and otherwise fetched from orch,
	// at Orch.
	RevocationPublicKey string `yaml:"revocationPublicKey,omitempty"`
	// RevocationMaxAge is a Go duration: how long a list that cannot be refreshed is used. It is
	// DefaultRevocationMaxAge when empty.
	RevocationMaxAge string `yaml:"revocationMaxAge,omitempty"`
	// RevocationList is the signed list orch held when it admitted the host, so that a host which
	// restarts before orch answers has one. init writes it for mvm-hostd, which takes it when it is
	// newer than the list it kept.
	RevocationList string `yaml:"revocationList,omitempty"`
}

var (
	labelValueRE = regexp.MustCompile(`^([A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?)?$`)
	labelNameRE  = regexp.MustCompile(`^[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?$`)
	dnsSubdomain = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
)

const maxLabels = 64

func (v *validation) host(h *Host, files []File) {
	if h == nil {
		return
	}
	if !nameRE.MatchString(h.Region) {
		v.fail("spec.host.region", "must be lowercase letters, digits and '-', at most 63 characters, got %q", h.Region)
	}
	if len(h.Labels) > maxLabels {
		v.fail("spec.host.labels", "has %d labels; at most %d", len(h.Labels), maxLabels)
	}
	for k, val := range h.Labels {
		if !validLabelKey(k) {
			v.fail("spec.host.labels", "has the invalid key %q: an optional DNS subdomain prefix and '/', then a name of at most 63 characters", k)
		}
		if !labelValueRE.MatchString(val) {
			v.fail("spec.host.labels", "has the invalid value %q for %q: at most 63 letters, digits, '-', '_' and '.', beginning and ending with a letter or digit", val, k)
		}
		if slices.Contains(reportedLabels, k) {
			v.fail("spec.host.labels", "has %q, which the host reports itself (naru ADR 0110 item 3)", k)
		}
	}
}

func validLabelKey(k string) bool {
	prefix, name, found := strings.Cut(k, "/")
	if !found {
		return labelNameRE.MatchString(k)
	}
	return len(prefix) <= 253 && dnsSubdomain.MatchString(prefix) && labelNameRE.MatchString(name)
}

// withHostFile returns files without any entry at HostFile, which is the derived file of a
// configuration that was stored and is parsed again, and with the one spec.host derives when it
// is set. The file therefore follows spec.host: an apply that removes spec.host does not keep it.
func withHostFile(files []File, h *Host) []File {
	out := slices.DeleteFunc(slices.Clone(files), func(f File) bool { return f.Path == HostFile })
	if h != nil {
		out = append(out, hostFile(*h))
	}
	return out
}

// hostFile returns the entry of spec.files that carries spec.host.
func hostFile(h Host) File {
	labels := h.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	// A map's JSON keys are sorted, so equal hosts give equal content and an apply of an
	// unchanged spec.host writes nothing.
	b, _ := json.Marshal(struct {
		Region string            `json:"region"`
		Labels map[string]string `json:"labels"`
	}{h.Region, labels})
	return File{Path: HostFile, Mode: "0644", Content: string(b) + "\n"}
}
