package v1alpha2

import (
	"errors"
	"fmt"
	"math"
	"net/netip"
	"path"
	"regexp"
	"slices"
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
// with none of os_boot, pod and a sha256 image digest, or with a network
// policy that is not valid (runtime-api.md). Whether more than one form is set
// is the service's to decide (ADR 0058), by CheckPodForm for the Pod form.
func (r *CreateMachineRequest) Validate() error {
	if err := requireIDs(map[string]string{"machine_id": r.GetMachineId(), "request_id": r.GetRequestId()}); err != nil {
		return err
	}
	if r.GetOsBoot() == nil && r.GetPod() == nil {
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

// CheckPodForm refuses a Pod-form Create Machine request (release 10, RA-180)
// that sets a field of another form: image_digest, command, args, env, user,
// files, working_dir, probes or os_boot, naming the first it finds in that
// order; a root disk of zero; and volumes that are not valid (ValidateVolumes).
// A request without pod is accepted.
func CheckPodForm(r *CreateMachineRequest) error {
	if r.GetPod() == nil {
		return nil
	}
	for _, f := range []struct {
		name string
		set  bool
	}{
		{"image_digest", r.GetImageDigest() != ""}, {"command", len(r.GetCommand()) > 0}, {"args", len(r.GetArgs()) > 0},
		{"env", len(r.GetEnv()) > 0}, {"user", r.GetUser() != ""}, {"files", len(r.GetFiles()) > 0},
		{"working_dir", r.GetWorkingDir() != ""}, {"probes", len(r.GetProbes()) > 0}, {"os_boot", r.GetOsBoot() != nil},
	} {
		if f.set {
			return fmt.Errorf("a Pod-form Machine takes no %s", f.name)
		}
	}
	if r.GetRootDiskBytes() == 0 {
		return fmt.Errorf("root_disk_bytes is zero: a Pod-form Machine has a root disk")
	}
	return ValidateVolumes(r.GetPod().GetVolumes())
}

// MaxVolumes is the most volumes a Pod-form Machine has, and MaxMounts the
// most mounts a container has.
const (
	MaxVolumes = 64
	MaxMounts  = 64
)

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// ValidateVolumes refuses more than MaxVolumes volumes, a name that is not a
// DNS label or is given twice, a medium that is not one, and a field that is
// not its medium's. A refusal names the volume.
func ValidateVolumes(volumes []*Volume) error {
	if len(volumes) > MaxVolumes {
		return fmt.Errorf("volumes: %d volumes, at most %d", len(volumes), MaxVolumes)
	}
	seen := make(map[string]bool, len(volumes))
	for _, v := range volumes {
		switch {
		case !dnsLabel.MatchString(v.GetName()):
			return fmt.Errorf("volume %q: the name is not a DNS label", v.GetName())
		case seen[v.GetName()]:
			return fmt.Errorf("volume %q: the name is given twice", v.GetName())
		case v.GetMedium() < VolumeMedium_VOLUME_MEDIUM_UNSPECIFIED || v.GetMedium() > VolumeMedium_VOLUME_MEDIUM_CLAIM:
			return fmt.Errorf("volume %q: the medium %d is not disk, memory, image or claim", v.GetName(), v.GetMedium())
		case v.GetMedium() == VolumeMedium_VOLUME_MEDIUM_IMAGE && !digestForm.MatchString(v.GetImageDigest()):
			return fmt.Errorf("volume %q: image_digest %q is not a sha256 digest", v.GetName(), v.GetImageDigest())
		case v.GetMedium() == VolumeMedium_VOLUME_MEDIUM_IMAGE && v.GetSizeBytes() != 0:
			return fmt.Errorf("volume %q: an image volume has no size_bytes", v.GetName())
		case v.GetMedium() != VolumeMedium_VOLUME_MEDIUM_IMAGE && v.GetImageDigest() != "":
			return fmt.Errorf("volume %q: image_digest is for an image volume", v.GetName())
		case v.GetMedium() == VolumeMedium_VOLUME_MEDIUM_CLAIM && v.GetSizeBytes() == 0:
			return fmt.Errorf("volume %q: a claim volume needs its capacity in size_bytes", v.GetName())
		case v.GetMedium() != VolumeMedium_VOLUME_MEDIUM_CLAIM && (v.GetHostPath() != "" || v.GetFsGroup() != 0):
			return fmt.Errorf("volume %q: host_path and fs_group are for a claim volume", v.GetName())
		case v.GetMedium() == VolumeMedium_VOLUME_MEDIUM_CLAIM:
			if err := checkHostPath(v.GetHostPath()); err != nil {
				return fmt.Errorf("volume %q: %w", v.GetName(), err)
			}
		}
		seen[v.GetName()] = true
	}
	return nil
}

// checkHostPath refuses a claim's path that is not absolute and clean, or that
// is the root.
func checkHostPath(p string) error {
	if !path.IsAbs(p) || path.Clean(p) != p || p == "/" {
		return fmt.Errorf("host_path %q is not an absolute, clean path below /", p)
	}
	return nil
}

var (
	containerNameForm = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	capabilityForm    = regexp.MustCompile(`^CAP_[A-Z_]+$`)
)

// MaxCapabilities is the most capabilities a container names.
const MaxCapabilities = 64

// CheckContainerName refuses a container name that is not 1 to 128 letters,
// digits, '-', '_' and '.'.
func CheckContainerName(name string) error {
	if !containerNameForm.MatchString(name) {
		return fmt.Errorf("the container name %q is not 1 to 128 letters, digits, '-', '_' and '.'", name)
	}
	return nil
}

// Validate refuses a call without its Machine, request ID or a container name
// of the form, a Kubernetes name that is not a DNS label, an image digest that
// is not sha256, probes or capabilities that are not valid, a terminal of a
// size that is not one, and mounts beyond MaxMounts or whose path is not
// absolute and clean (not "/", not under /proc, /sys or /dev), is used twice,
// or whose sub-path is not relative and clean. That the mounts name volumes
// of the Machine, the files and the environment are the service's to check
// against the Machine and the limits Create Machine states.
func (r *CreateContainerRequest) Validate() error {
	if err := requireIDs(map[string]string{"machine_id": r.GetMachineId(), "request_id": r.GetRequestId()}); err != nil {
		return err
	}
	if err := CheckContainerName(r.GetName()); err != nil {
		return err
	}
	if !dnsLabel.MatchString(r.GetKubernetesName()) {
		return fmt.Errorf("the Kubernetes name %q is not a DNS label", r.GetKubernetesName())
	}
	if err := validateDigest(r.GetImageDigest()); err != nil {
		return err
	}
	if err := ValidateProbes(r.GetProbes()); err != nil {
		return err
	}
	if err := checkAdditionalGIDs(r.GetAdditionalGids()); err != nil {
		return err
	}
	if len(r.GetCapabilities()) > MaxCapabilities {
		return fmt.Errorf("capabilities: %d, at most %d", len(r.GetCapabilities()), MaxCapabilities)
	}
	caps := map[string]bool{}
	for _, c := range r.GetCapabilities() {
		if !capabilityForm.MatchString(c) || caps[c] {
			return fmt.Errorf("capabilities: %q is not a capability name or is given twice", c)
		}
		caps[c] = true
	}
	if t := r.GetTerminal(); t != nil {
		if err := t.Validate(); err != nil {
			return err
		}
	}
	if len(r.GetMounts()) > MaxMounts {
		return fmt.Errorf("mounts: %d, at most %d", len(r.GetMounts()), MaxMounts)
	}
	paths := map[string]bool{}
	for _, m := range r.GetMounts() {
		p := m.GetPath()
		switch {
		case !path.IsAbs(p) || path.Clean(p) != p || p == "/":
			return fmt.Errorf("mount path %q is not absolute and clean, or is \"/\"", p)
		case p == "/proc" || p == "/sys" || p == "/dev" || strings.HasPrefix(p, "/proc/") || strings.HasPrefix(p, "/sys/") || strings.HasPrefix(p, "/dev/"):
			return fmt.Errorf("mount path %q is under a directory the guest keeps", p)
		case paths[p]:
			return fmt.Errorf("mount path %q is used twice", p)
		}
		paths[p] = true
		if sub := m.GetSubPath(); sub != "" && (path.IsAbs(sub) || path.Clean(sub) != sub || sub == ".." || strings.HasPrefix(sub, "../")) {
			return fmt.Errorf("mount sub-path %q is not relative and clean", sub)
		}
	}
	return nil
}

func requireContainer(machineID, name string) error {
	if err := requireIDs(map[string]string{"machine_id": machineID}); err != nil {
		return err
	}
	return CheckContainerName(name)
}

// Validate refuses a call without its Machine or a container name of the form.
func (r *StartContainerRequest) Validate() error {
	return requireContainer(r.GetMachineId(), r.GetName())
}

// Validate refuses a call without its Machine or a container name of the
// form, a signal outside 0 to 64, and a negative grace period.
func (r *StopContainerRequest) Validate() error {
	if err := requireContainer(r.GetMachineId(), r.GetName()); err != nil {
		return err
	}
	if r.GetSignal() < 0 || r.GetSignal() > 64 {
		return fmt.Errorf("the signal %d is not 0 or a Linux signal", r.GetSignal())
	}
	if g := r.GetGracePeriod(); g != nil {
		if err := g.CheckValid(); err != nil {
			return fmt.Errorf("grace_period: %w", err)
		}
		if g.AsDuration() < 0 {
			return fmt.Errorf("grace_period is negative")
		}
	}
	return nil
}

// Validate refuses a call without its Machine or a container name of the form.
func (r *DeleteContainerRequest) Validate() error {
	return requireContainer(r.GetMachineId(), r.GetName())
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
	seen := make(map[string]bool, len(r.GetClaims()))
	for _, c := range r.GetClaims() {
		if seen[c.GetVolume()] {
			return fmt.Errorf("claims: volume %q is given twice", c.GetVolume())
		}
		seen[c.GetVolume()] = true
		if err := checkHostPath(c.GetHostPath()); err != nil {
			return fmt.Errorf("claims: volume %q: %w", c.GetVolume(), err)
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
	if err := checkAdditionalGIDs(r.GetAdditionalGids()); err != nil {
		return err
	}
	if t := r.GetTerminal(); t != nil {
		return t.Validate()
	}
	return nil
}

// maxAdditionalGIDs is the most supplementary groups Linux gives a process
// (NGROUPS_MAX).
const maxAdditionalGIDs = 65536

// checkAdditionalGIDs refuses more groups than a process takes and the id that
// stands for none.
func checkAdditionalGIDs(gids []uint32) error {
	if len(gids) > maxAdditionalGIDs {
		return fmt.Errorf("additional_gids: %d, at most %d", len(gids), maxAdditionalGIDs)
	}
	if slices.Contains(gids, math.MaxUint32) {
		return fmt.Errorf("additional_gids: %d is not a group", uint32(math.MaxUint32))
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

// MaxRegistryCredentials is the most registries one pull names credentials for.
const MaxRegistryCredentials = 16

// Bounds of a registry credential's fields, in bytes.
const (
	maxCredentialName   = 512
	maxCredentialSecret = 8192
)

var registryHostForm = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:[0-9]{1,5})?$`)

// Validate refuses an image reference that is not a sha256 digest, and
// registry credentials that name a registry by anything but its host or
// host:port, that are more than MaxRegistryCredentials, or that hold neither
// a username with a password nor an identity token alone (release 13, RA-195).
// The error names the registry and never a secret.
func (r *PullImageRequest) Validate() error {
	if err := r.GetImage().Validate(); err != nil {
		return err
	}
	creds := r.GetRegistryCredentials()
	if len(creds) > MaxRegistryCredentials {
		return fmt.Errorf("registry_credentials: %d, at most %d", len(creds), MaxRegistryCredentials)
	}
	for host, c := range creds {
		switch {
		case !registryHostForm.MatchString(host):
			return fmt.Errorf("registry_credentials: %q is not a registry host or host:port", host)
		case c == nil:
			return fmt.Errorf("registry_credentials[%q]: unset", host)
		case len(c.GetUsername()) > maxCredentialName || len(c.GetPassword()) > maxCredentialSecret || len(c.GetIdentityToken()) > maxCredentialSecret:
			return fmt.Errorf("registry_credentials[%q]: a field is over its bound", host)
		case c.GetIdentityToken() != "" && c.GetPassword() != "":
			return fmt.Errorf("registry_credentials[%q]: an identity token and a password are both set", host)
		case c.GetIdentityToken() == "" && (c.GetUsername() == "" || c.GetPassword() == ""):
			return fmt.Errorf("registry_credentials[%q]: needs a username and a password, or an identity token", host)
		}
	}
	return nil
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

// Validate refuses a NetworkPolicy with an egress rule, which opens nothing
// since release 27, and one whose ingress rules are invalid (runtime-api.md).
func (p *NetworkPolicy) Validate() error {
	if len(p.GetEgress()) > 0 {
		return errors.New("egress: no policy opens a way out of a Machine since release 27; leave egress empty and allow the destination in the table of the node's egress gateway, which for a workspace is its EgressPolicy")
	}
	for i, rule := range p.GetIngress() {
		if err := rule.Validate(); err != nil {
			return fmt.Errorf("ingress rule %d: %w", i, err)
		}
	}
	return nil
}

// Validate refuses a Set Network Policy call whose policy is not valid
// (runtime-api.md).
func (r *SetNetworkPolicyRequest) Validate() error { return r.GetPolicy().Validate() }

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

// MinGuestPort and MaxGuestPort bound the ports ConnectGuestPort reaches: above the Guest Agent's
// and below VMADDR_PORT_ANY.
const (
	MinGuestPort = 1025
	MaxGuestPort = 1<<32 - 2
)

// Validate refuses a port that is not the guest's programs' to listen on.
func (r *ConnectGuestPortRequest) Validate() error {
	if p := r.GetPort(); p < MinGuestPort || p > MaxGuestPort {
		return fmt.Errorf("port %d is not %d to %d", p, MinGuestPort, uint32(MaxGuestPort))
	}
	return nil
}

// Validate refuses shared memory of no bytes.
func (r *AttachSharedMemoryRequest) Validate() error {
	if r.GetSizeBytes() == 0 {
		return errors.New("size_bytes is 0")
	}
	return nil
}

// Validate refuses a layer digest that is not a sha256 digest.
func (r *AttachLayerRequest) Validate() error { return validateLayerDigest(r.GetDigest()) }

// Validate refuses a layer digest that is not a sha256 digest.
func (r *DetachLayerRequest) Validate() error { return validateLayerDigest(r.GetDigest()) }

// Validate refuses more than MaxPlugins plugins, a name given twice or not of the guest's form, a
// layer that is not a sha256 digest, and more than MaxPluginServices services, a service name
// given twice or not of the form, a service with no program, or a restart policy it does not know.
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
			if _, known := RestartPolicy_name[int32(sv.GetRestart())]; !known {
				return fmt.Errorf("plugin %q: service %q has the unknown restart policy %d", p.GetName(), sv.GetName(), sv.GetRestart())
			}
		}
	}
	return nil
}
