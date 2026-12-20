package v1alpha2

import (
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"
)

var digestForm = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func validateDigest(digest string) error {
	if !digestForm.MatchString(digest) {
		return fmt.Errorf("image digest %q is not a sha256 digest", digest)
	}
	return nil
}

// Validate refuses an image reference whose repository carries a tag or an
// "@", or whose digest is not a sha256 digest.
func (r *ImageRef) Validate() error {
	repository := r.GetRepository()
	if repository == "" {
		return fmt.Errorf("image repository is empty")
	}
	if strings.Contains(repository, "@") {
		return fmt.Errorf("image repository %q carries a digest", repository)
	}
	if strings.Contains(repository[strings.LastIndex(repository, "/")+1:], ":") {
		return fmt.Errorf("image repository %q carries a tag", repository)
	}
	return validateDigest(r.GetDigest())
}

func requireIDs(ids map[string]string) error {
	for name, value := range ids {
		if value == "" {
			return fmt.Errorf("%s is empty", name)
		}
	}
	return nil
}

// Validate refuses a creating call without its identifier or request ID, or
// with neither os_boot nor a sha256 image digest, or with a network policy
// that is not valid (runtime-api.md). Whether both forms are set is the
// service's to decide (ADR 0058).
func (r *CreateMachineRequest) Validate() error {
	if err := requireIDs(map[string]string{"machine_id": r.GetMachineId(), "request_id": r.GetRequestId()}); err != nil {
		return err
	}
	if r.GetOsBoot() == nil {
		if err := validateDigest(r.GetImageDigest()); err != nil {
			return err
		}
	}
	if r.GetNetworkPolicy() != nil {
		if err := r.GetNetworkPolicy().Validate(); err != nil {
			return err
		}
	}
	return nil
}

// Validate refuses a creating call without its identifier or request ID.
func (r *CreateDiskRequest) Validate() error {
	return requireIDs(map[string]string{"disk_id": r.GetDiskId(), "request_id": r.GetRequestId()})
}

var diskDigestForm = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Validate refuses a start message without its identifier or request ID, with
// a size of zero, or with a filesystem other than none and ext4; a digest
// message whose sha256 is not 64 lowercase hexadecimal digits. An extent is the
// service's to check against the size.
func (r *CreateDiskFromStreamRequest) Validate() error {
	switch part := r.GetPart().(type) {
	case *CreateDiskFromStreamRequest_Start:
		start := part.Start
		if err := requireIDs(map[string]string{"disk_id": start.GetDiskId(), "request_id": start.GetRequestId()}); err != nil {
			return err
		}
		switch {
		case start.GetSizeBytes() == 0:
			return fmt.Errorf("size_bytes is zero")
		case start.GetFilesystem() != Filesystem_FILESYSTEM_NONE && start.GetFilesystem() != Filesystem_FILESYSTEM_EXT4:
			return fmt.Errorf("filesystem is neither none nor ext4")
		}
	case *CreateDiskFromStreamRequest_Digest:
		if !diskDigestForm.MatchString(part.Digest.GetSha256()) {
			return fmt.Errorf("sha256 %q is not 64 lowercase hexadecimal digits", part.Digest.GetSha256())
		}
	case nil:
		return fmt.Errorf("the message carries no part")
	}
	return nil
}

// Validate refuses a read that names both a disk and a disk snapshot, or
// neither.
func (r *ReadDiskRequest) Validate() error {
	if (r.GetDiskId() == "") == (r.GetSnapshotId() == "") {
		return fmt.Errorf("exactly one of disk_id and snapshot_id is set")
	}
	return nil
}

// Validate refuses a creating call without its disk, snapshot identifier or
// request ID.
func (r *SnapshotDiskRequest) Validate() error {
	return requireIDs(map[string]string{"disk_id": r.GetDiskId(), "snapshot_id": r.GetSnapshotId(), "request_id": r.GetRequestId()})
}

// Validate refuses a creating call without its identifier or request ID.
func (r *SnapshotMachineRequest) Validate() error {
	return requireIDs(map[string]string{"snapshot_id": r.GetSnapshotId(), "request_id": r.GetRequestId()})
}

// Validate refuses a creating call without its identifier or request ID, or
// with a network policy that is not valid (runtime-api.md).
func (r *RestoreMachineRequest) Validate() error {
	if err := requireIDs(map[string]string{"machine_id": r.GetMachineId(), "request_id": r.GetRequestId()}); err != nil {
		return err
	}
	if r.GetNetworkPolicy() != nil {
		if err := r.GetNetworkPolicy().Validate(); err != nil {
			return err
		}
	}
	return nil
}

// Validate refuses a creating call without its identifier or request ID, or
// with a terminal of a size that is not one.
func (r *ExecRequest) Validate() error {
	if err := requireIDs(map[string]string{"exec_id": r.GetExecId(), "request_id": r.GetRequestId()}); err != nil {
		return err
	}
	if t := r.GetTerminal(); t != nil {
		return t.Validate()
	}
	return nil
}

// maxTerminalCells is the most rows or columns a terminal has: the kernel's
// window size holds each in 16 bits.
const maxTerminalCells = 1<<16 - 1

// Validate refuses a size with a dimension of zero or above 65535.
func (t *TerminalSize) Validate() error {
	if t.GetRows() < 1 || t.GetRows() > maxTerminalCells || t.GetColumns() < 1 || t.GetColumns() > maxTerminalCells {
		return fmt.Errorf("the terminal size %dx%d is not 1 to %d rows and columns", t.GetRows(), t.GetColumns(), maxTerminalCells)
	}
	return nil
}

// Validate refuses a resize without its exec or its size, or with a size that
// is not one.
func (r *ResizeTerminalRequest) Validate() error {
	if r.GetExecId() == "" {
		return fmt.Errorf("exec_id is empty")
	}
	if r.GetSize() == nil {
		return fmt.Errorf("size is unset")
	}
	return r.GetSize().Validate()
}

// Validate refuses an image reference that is not a sha256 digest.
func (r *PullImageRequest) Validate() error {
	return r.GetImage().Validate()
}

// Validate refuses a NetworkRule whose fields violate the NetworkPolicy
// contract: an unparseable prefix; an unspecified or out-of-range protocol;
// ICMP with an IPv6 prefix or ICMPv6 with an IPv4 prefix; a port outside
// 1 to 65535; a range with first above last; ports on an ICMP, ICMPv6, or
// any-protocol rule (runtime-api.md).
func (r *NetworkRule) Validate() error {
	p := r.GetProtocol()
	switch p {
	case Protocol_PROTOCOL_TCP, Protocol_PROTOCOL_UDP,
		Protocol_PROTOCOL_ICMP, Protocol_PROTOCOL_ICMPV6, Protocol_PROTOCOL_ANY:
	default:
		return fmt.Errorf("network rule protocol %d is not a valid Protocol value", p)
	}

	prefix, err := netip.ParsePrefix(r.GetPrefix())
	if err != nil {
		return fmt.Errorf("network rule prefix %q: %w", r.GetPrefix(), err)
	}

	switch p {
	case Protocol_PROTOCOL_ICMP:
		if prefix.Addr().Is6() {
			return fmt.Errorf("ICMP rule must not use an IPv6 prefix")
		}
	case Protocol_PROTOCOL_ICMPV6:
		if !prefix.Addr().Is6() {
			return fmt.Errorf("ICMPv6 rule must not use an IPv4 prefix")
		}
	}

	if hasPorts := p == Protocol_PROTOCOL_TCP || p == Protocol_PROTOCOL_UDP; !hasPorts {
		if len(r.GetPorts()) > 0 {
			return fmt.Errorf("ICMP, ICMPv6, and any-protocol rules must not set ports")
		}
		return nil
	}

	for _, pr := range r.GetPorts() {
		if pr.GetFirst() < 1 {
			return fmt.Errorf("port range first must be >= 1, got %d", pr.GetFirst())
		}
		if pr.GetFirst() > 65535 {
			return fmt.Errorf("port range first must be <= 65535, got %d", pr.GetFirst())
		}
		if pr.GetLast() < 1 {
			return fmt.Errorf("port range last must be >= 1, got %d", pr.GetLast())
		}
		if pr.GetLast() > 65535 {
			return fmt.Errorf("port range last must be <= 65535, got %d", pr.GetLast())
		}
		if pr.GetFirst() > pr.GetLast() {
			return fmt.Errorf("port range first (%d) must not be above last (%d)", pr.GetFirst(), pr.GetLast())
		}
	}
	return nil
}

// Validate refuses a NetworkPolicy whose rules are invalid (runtime-api.md).
func (p *NetworkPolicy) Validate() error {
	for i, rule := range p.GetEgress() {
		if err := rule.Validate(); err != nil {
			return fmt.Errorf("egress rule %d: %w", i, err)
		}
	}
	for i, rule := range p.GetIngress() {
		if err := rule.Validate(); err != nil {
			return fmt.Errorf("ingress rule %d: %w", i, err)
		}
	}
	return nil
}

// The bounds Create Machine holds its probes to (runtime-api.md, RA-42).
const (
	maxProbes        = 8
	maxProbePath     = 2048
	maxProbeDuration = 24 * time.Hour
)

var probeNameForm = regexp.MustCompile(`^[A-Za-z0-9._-]{1,63}$`)

// ValidateProbes refuses the probes Create Machine refuses as invalid, which
// are those the Guest Agent would refuse (ADR 0054, RA-42): more than 8, a
// name that is not 1 to 63 letters, digits, '-', '_' and '.' or is given
// twice, a probe with no kind, an exec with no program, a port outside 1 to
// 65535, an http_get path that does not begin with '/', is over 2048 bytes or
// holds a space, a control or a non-ASCII character, a scheme other than
// http, and an initial delay outside 0 to 24 h or a period or timeout outside
// 1 ms to 24 h. A refusal names the probe.
func ValidateProbes(probes []*Probe) error {
	if len(probes) > maxProbes {
		return fmt.Errorf("probes: %d probes, at most %d", len(probes), maxProbes)
	}
	seen := make(map[string]bool, len(probes))
	for _, p := range probes {
		if err := p.validate(); err != nil {
			return fmt.Errorf("probe %q: %w", p.GetName(), err)
		}
		if seen[p.GetName()] {
			return fmt.Errorf("probe %q: the name is given twice", p.GetName())
		}
		seen[p.GetName()] = true
	}
	return nil
}

func (p *Probe) validate() error {
	if !probeNameForm.MatchString(p.GetName()) {
		return fmt.Errorf("the name is not 1 to 63 letters, digits, '-', '_' and '.'")
	}
	port := func(port uint32) error {
		if port == 0 || port > 65535 {
			return fmt.Errorf("port %d is not from 1 to 65535", port)
		}
		return nil
	}
	switch k := p.GetKind().(type) {
	case *Probe_Exec:
		if argv := k.Exec.GetArgv(); len(argv) == 0 || argv[0] == "" {
			return fmt.Errorf("the exec has no program")
		}
	case *Probe_Tcp:
		if err := port(k.Tcp.GetPort()); err != nil {
			return err
		}
	case *Probe_HttpGet:
		g := k.HttpGet
		if err := port(g.GetPort()); err != nil {
			return err
		}
		path := g.GetPath()
		if !strings.HasPrefix(path, "/") || len(path) > maxProbePath || strings.ContainsFunc(path, func(r rune) bool { return r <= ' ' || r >= 0x7f }) {
			return fmt.Errorf("the path does not begin with '/', is over %d bytes, or holds a space, a control or a non-ASCII character", maxProbePath)
		}
		if g.GetScheme() != "" && g.GetScheme() != "http" {
			return fmt.Errorf("scheme %q is not http", g.GetScheme())
		}
	default:
		return fmt.Errorf("it has no kind")
	}
	for _, d := range []struct {
		field string
		value *durationpb.Duration
		least time.Duration
	}{
		{"initial_delay", p.GetInitialDelay(), 0},
		{"period", p.GetPeriod(), time.Millisecond},
		{"timeout", p.GetTimeout(), time.Millisecond},
	} {
		if d.value == nil {
			continue
		}
		if err := d.value.CheckValid(); err != nil {
			return fmt.Errorf("%s: %w", d.field, err)
		}
		if v := d.value.AsDuration(); v < d.least || v > maxProbeDuration {
			return fmt.Errorf("%s %v is not from %v to %v", d.field, v, d.least, maxProbeDuration)
		}
	}
	return nil
}

// pluginName is a plugin's or a plugin service's name as the guest takes it.
var pluginName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,63}$`)

// The most plugins Apply plugins names, and the most services of one plugin.
const (
	MaxPlugins        = 32
	MaxPluginServices = 8
)

func validateLayerDigest(digest string) error {
	if !digestForm.MatchString(digest) {
		return fmt.Errorf("layer digest %q is not a sha256 digest", digest)
	}
	return nil
}

// Validate refuses a layer digest that is not a sha256 digest.
func (r *AttachLayerRequest) Validate() error { return validateLayerDigest(r.GetDigest()) }

// Validate refuses a layer digest that is not a sha256 digest.
func (r *DetachLayerRequest) Validate() error { return validateLayerDigest(r.GetDigest()) }

// Validate refuses more than MaxPlugins plugins, a name given twice or not of the guest's form, a
// layer that is not a sha256 digest, and more than MaxPluginServices services, a service name
// given twice or not of the form, or a service with no program.
func (r *ApplyPluginsRequest) Validate() error {
	if len(r.GetPlugins()) > MaxPlugins {
		return fmt.Errorf("%d plugins, above %d", len(r.GetPlugins()), MaxPlugins)
	}
	names := map[string]bool{}
	for _, p := range r.GetPlugins() {
		if !pluginName.MatchString(p.GetName()) {
			return fmt.Errorf("plugin name %q is not 1 to 63 letters, digits, '_', '.' and '-'", p.GetName())
		}
		if names[p.GetName()] {
			return fmt.Errorf("plugin %q is named twice", p.GetName())
		}
		names[p.GetName()] = true
		if err := validateLayerDigest(p.GetUsrLayer()); err != nil {
			return fmt.Errorf("plugin %q: %w", p.GetName(), err)
		}
		if p.GetEtcLayer() != "" {
			if err := validateLayerDigest(p.GetEtcLayer()); err != nil {
				return fmt.Errorf("plugin %q: %w", p.GetName(), err)
			}
		}
		if len(p.GetServices()) > MaxPluginServices {
			return fmt.Errorf("plugin %q has %d services, above %d", p.GetName(), len(p.GetServices()), MaxPluginServices)
		}
		services := map[string]bool{}
		for _, sv := range p.GetServices() {
			if !pluginName.MatchString(sv.GetName()) {
				return fmt.Errorf("plugin %q: service name %q is not 1 to 63 letters, digits, '_', '.' and '-'", p.GetName(), sv.GetName())
			}
			if services[sv.GetName()] {
				return fmt.Errorf("plugin %q: service %q is named twice", p.GetName(), sv.GetName())
			}
			services[sv.GetName()] = true
			if len(sv.GetArgv()) == 0 || sv.GetArgv()[0] == "" {
				return fmt.Errorf("plugin %q: service %q names no program", p.GetName(), sv.GetName())
			}
		}
	}
	return nil
}
