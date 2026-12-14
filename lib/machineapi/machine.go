package machineapi

import (
	"encoding/json"
	"time"
)

// Version is the version of the Machine API these types and this client speak.
const Version = "machines/v1alpha1"

// PathPrefix is the path every operation of Version is served under.
const PathPrefix = "/" + Version + "/"

// Redacted is what a read answers in place of a value it never returns: an env value of a spec, an
// alias's key and a secret's value.
const Redacted = "<set>"

// State is the desired state of a Machine.
type State string

// The desired states. An empty State in a create is StateRunning.
const (
	StateRunning State = "running"
	StateStopped State = "stopped"
)

// Phase is where a Machine is in its life, as the status reports it.
type Phase string

// The phases. A client reads a phase it does not know as PhaseUnknown.
const (
	PhasePending  Phase = "pending"
	PhaseStarting Phase = "starting"
	PhaseRunning  Phase = "running"
	PhaseStopping Phase = "stopping"
	PhaseStopped  Phase = "stopped"
	PhaseMoving   Phase = "moving"
	PhaseFailed   Phase = "failed"
	PhaseDeleting Phase = "deleting"
	// PhaseLost is a Machine whose host an operator abandoned: the caller deletes it, or an
	// operator moves it to another host with new, empty volumes.
	PhaseLost    Phase = "lost"
	PhaseUnknown Phase = "unknown"
)

// UnmarshalJSON reads a phase this version does not name as PhaseUnknown.
func (p *Phase) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	switch v := Phase(s); v {
	case PhasePending, PhaseStarting, PhaseRunning, PhaseStopping, PhaseStopped, PhaseMoving, PhaseFailed, PhaseDeleting, PhaseLost:
		*p = v
	default:
		*p = PhaseUnknown
	}
	return nil
}

// Machine is a Machine as the API answers it: the caller's name for it, the id orch gave it, which
// never changes, its spec and its status.
type Machine struct {
	Name   string `json:"name"`
	ID     string `json:"id"`
	Spec   Spec   `json:"spec"`
	Status Status `json:"status"`
}

// Spec is what a caller asks a Machine to be: the body of PUT .../machines/{name}. A read answers
// it with every env value as Redacted and every file without its content.
type Spec struct {
	// Image is repository@sha256:<64 hex digits>.
	Image         string   `json:"image"`
	CPU           uint32   `json:"cpu"`
	MemoryBytes   uint64   `json:"memoryBytes"`
	RootDiskBytes uint64   `json:"rootDiskBytes"`
	Volumes       []Volume `json:"volumes,omitempty"`
	// Command, Args, Env, User, WorkingDir and Files are mvmd's run configuration of Create
	// Machine, with its meaning: Command replaces the image's entrypoint, Args its command.
	Command    []string          `json:"command,omitempty"`
	Args       []string          `json:"args,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	User       string            `json:"user,omitempty"`
	WorkingDir string            `json:"workingDir,omitempty"`
	Files      []File            `json:"files,omitempty"`
	// Services are the ports a proxy may reach; the first is the default service (naru ADR 0112).
	Services      []Service     `json:"services,omitempty"`
	NetworkPolicy NetworkPolicy `json:"networkPolicy"`
	Shape         Shape         `json:"shape"`
	// State is left out of create's comparison; start and stop change it.
	State State `json:"state,omitempty"`
	// FromSnapshot makes a restore: the volumes are made from the snapshot, which must hold
	// volumes of the same names and sizes.
	FromSnapshot *SnapshotSource `json:"fromSnapshot,omitempty"`
	// GatewayHosts are the destination hosts the egress gateway forwards the Machine's requests to,
	// and SecretBindings the placeholders it puts its caller's secrets in place of; each binding
	// names a secret the caller has (ADR 0081 items 3, 6, 7 and 12). Added in spec release 4.
	GatewayHosts   []string        `json:"gatewayHosts,omitempty"`
	SecretBindings []SecretBinding `json:"secretBindings,omitempty"`
	// EgressLimits are what the server holds the Machine's egress to (ADR 0105). Added in spec
	// release 8.
	EgressLimits *EgressLimits `json:"egressLimits,omitempty"`
	// HostDirectory is the one directory of the Machine's host its guest reads and writes at
	// MountPath (ADR 0110). Only a server that serves one host and is set to allow it takes one;
	// any other refuses it, 422 invalid naming spec.hostDirectory. Added in spec release 9.
	HostDirectory *HostDirectory `json:"hostDirectory,omitempty"`
}

// HostDirectory is a directory of a single host a Machine's guest mounts. Path is absolute and clean
// on the host and must lie below the root the host allows; the server resolves it, so a read answers
// the path as resolved. MountPath is where the guest mounts it, a clean absolute path that is not, contains or lies inside a volume's.
// It is fixed for the Machine's life.
type HostDirectory struct {
	Path      string `json:"path"`
	MountPath string `json:"mountPath"`
}

// EgressLimits are the limits of a Machine's egress: the rate its packets leave its host at, in
// Mbit/s, and the connections it holds open at once. A field absent or zero takes the server's own
// default, and one above the server's most is held to that most; the Machine's spec keeps what was
// asked. Its packets to the mail ports 25, 465 and 587 are dropped whatever these say.
type EgressLimits struct {
	BandwidthMbps uint32 `json:"bandwidthMbps,omitempty"`
	Connections   uint32 `json:"connections,omitempty"`
}

// MaxEgressLimit bounds each field of EgressLimits.
const MaxEgressLimit = 1_000_000

// Volume is a disk that lives as long as its Machine and moves with it, formatted ext4 and
// mounted at MountPath.
type Volume struct {
	Name      string `json:"name"`
	SizeBytes uint64 `json:"sizeBytes"`
	MountPath string `json:"mountPath"`
}

// File is a file placed in the guest before the entrypoint runs. A read answers it without
// Content and with SizeBytes, which a create does not take.
type File struct {
	Path      string `json:"path"`
	Mode      uint32 `json:"mode"`
	Content   []byte `json:"content,omitempty"`
	SizeBytes uint64 `json:"sizeBytes,omitempty"`
}

// ServiceProtocol is how a proxy carries a service.
type ServiceProtocol string

// The service protocols: http carries HTTP/1.1, HTTP/2 and WebSocket; tcp is TLS from the client
// terminated at the proxy by SNI, and plain TCP to the Machine.
const (
	ServiceHTTP ServiceProtocol = "http"
	ServiceTCP  ServiceProtocol = "tcp"
)

// ProxyProtocolV2 is the one ProxyProtocol a service takes: the proxy writes the client's address
// first.
const ProxyProtocolV2 = "v2"

// Service is a port of the Machine a proxy may reach, under a DNS label without "--".
type Service struct {
	Name          string          `json:"name"`
	Port          uint16          `json:"port"`
	Protocol      ServiceProtocol `json:"protocol"`
	ProxyProtocol string          `json:"proxyProtocol,omitempty"`
	// CallerOnly makes a proxy forward the service only for a client that presents a caller
	// certificate of the Machine's own caller.
	CallerOnly bool `json:"callerOnly,omitempty"`
}

// NetworkPolicy is the Machine's egress: a packet leaves only if a rule matches. What reaches the
// Machine is its services, from the proxies, and nothing else.
type NetworkPolicy struct {
	Egress []Rule `json:"egress,omitempty"`
}

// Rule is one egress rule: a destination prefix, a protocol (tcp, udp, icmp, icmpv6 or any) and,
// for tcp and udp, the destination ports, every port when empty.
type Rule struct {
	Prefix   string      `json:"prefix"`
	Protocol string      `json:"protocol"`
	Ports    []PortRange `json:"ports,omitempty"`
}

// PortRange is First to Last, inclusive.
type PortRange struct {
	First uint16 `json:"first"`
	Last  uint16 `json:"last"`
}

// Shape is what a host must offer to run the Machine. A caller names a shape, never a host.
type Shape struct {
	Region string `json:"region,omitempty"`
	// Labels are values a host must carry.
	Labels map[string]string `json:"labels,omitempty"`
	GPU    *GPU              `json:"gpu,omitempty"`
}

// GPU is a count of whole devices of one model (naru ADR 0111).
type GPU struct {
	Model string `json:"model"`
	Count uint32 `json:"count"`
}

// SnapshotSource names the snapshot a restore makes its volumes from.
type SnapshotSource struct {
	Snapshot string `json:"snapshot"`
}

// Status is what orch last learned of the Machine.
type Status struct {
	Phase Phase `json:"phase"`
	// Reason says why a pending, failed or unknown Machine is so, naming what of the spec or shape
	// cannot be met and no figure of the fleet's capacity.
	Reason string `json:"reason,omitempty"`
	// StopReason is set while a Machine its host stopped on its own stays stopped: StopEgressLimit is
	// the only one. Such a Machine's desired state is stopped, and it runs again when its caller starts
	// it, which clears this. A client reads a value it does not know as a stop of another kind.
	StopReason         string       `json:"stopReason,omitempty"`
	Address            Address      `json:"address"`
	Generation         uint64       `json:"generation"`
	ObservedGeneration uint64       `json:"observedGeneration"`
	Capabilities       Capabilities `json:"capabilities"`
}

// StopEgressLimit is the StopReason of a Machine its host stopped for its egress: more packets to a mail
// port, or more new connections past its number, in the host's window than the host allows.
const StopEgressLimit = "egress-limit"

// Address is how the Machine is reached: Name is its stable name, <id>.<zone>, which no move
// changes. Its other services are <service>--<id>.<zone>.
type Address struct {
	Name string `json:"name"`
}

// StopRequest is the body of POST .../machines/{name}/stop: how long the guest has to stop before
// it is ended, at most MaxGraceSeconds.
type StopRequest struct {
	GraceSeconds uint32 `json:"graceSeconds,omitempty"`
}

// MaxGraceSeconds is the most a stop's grace may be: the host ends a stop within its own call.
const MaxGraceSeconds = 240

// MachineList is the body of GET .../machines: the caller's Machines, ordered by name, and the
// cursor of the event log the list is current at, from which GET .../events misses nothing.
type MachineList struct {
	Machines []Machine `json:"machines"`
	Cursor   string    `json:"cursor"`
}

// EventType says what an Event reports.
type EventType string

// The event types. A client skips a type it does not know.
const (
	// EventStatus is a change of the Machine's status, which the event carries.
	EventStatus EventType = "status"
	// EventDeleted is the Machine gone, its volumes with it, and its name free.
	EventDeleted EventType = "deleted"
	// EventSecretUse is the count of the values a host's gateway put in for the Machine's requests of
	// a secret to a host in a minute, from spec release 13: Secret, Host, Minute and Count. It holds
	// no value.
	EventSecretUse EventType = "machine.secret-use"
	// EventSealFailure is a secret of the Machine whose sealed value its host's gateway could not
	// open, from spec release 13: Secret, Reason and At. The gateway refuses the requests that need
	// the value until the caller puts the secret again.
	EventSealFailure EventType = "machine.seal-failure"
	// EventLLMUsage is the Machine's use of an llm secret for a model in a minute, from spec release
	// 13: Secret, Model, Minute, Requests, InputTokens, OutputTokens and Refused.
	EventLLMUsage EventType = "machine.llm-usage"
	// EventLLMLimit is a request of the Machine past a limit of an llm secret, from spec release 13:
	// Secret, Model, Limit, At and RetryAfter.
	EventLLMLimit EventType = "machine.llm-limit"
)

// Event is one change of one of the caller's Machines, or from spec release 13 one count or refusal
// of its secrets. An event of a type from release 13 carries the Machine's status as it was when the
// event was logged, and the fields its type names; none holds a value, a sealed value, a path or a
// query.
type Event struct {
	Type    EventType `json:"type"`
	Machine string    `json:"machine"`
	ID      string    `json:"id"`
	Status  Status    `json:"status"`
	Time    time.Time `json:"time"`
	// Secret is the name of the caller's secret the event is about.
	Secret string `json:"secret,omitempty"`
	// Host is the destination host of a secret's use.
	Host string `json:"host,omitempty"`
	// Model is the model of an llm secret's use or limit.
	Model string `json:"model,omitempty"`
	// Minute is the start of the minute a count is of.
	Minute *time.Time `json:"minute,omitempty"`
	// Count is the values put in during the minute.
	Count        int64 `json:"count,omitempty"`
	Requests     int64 `json:"requests,omitempty"`
	InputTokens  int64 `json:"inputTokens,omitempty"`
	OutputTokens int64 `json:"outputTokens,omitempty"`
	// Refused is the requests the gateway refused during the minute.
	Refused int64 `json:"refused,omitempty"`
	// Reason says why a sealed value did not open.
	Reason string `json:"reason,omitempty"`
	// Limit names the limit a request passed, and At and RetryAfter say when and until when.
	Limit      string     `json:"limit,omitempty"`
	At         *time.Time `json:"at,omitempty"`
	RetryAfter *time.Time `json:"retryAfter,omitempty"`
}

// EventPage is the body of GET .../events: the events after the cursor asked for, oldest first,
// and the cursor to ask from next.
type EventPage struct {
	Events []Event `json:"events"`
	Cursor string  `json:"cursor"`
}

// ExecRequest is the body of POST .../machines/{name}/exec: the command, run without input (a
// caller with input writes it as a guest file first), and the seconds it may run, at most
// MaxExecSeconds; 0 is MaxExecSeconds. It names no environment: the command runs with the
// Machine's Spec.Env.
type ExecRequest struct {
	Command        []string `json:"command"`
	TimeoutSeconds uint32   `json:"timeoutSeconds,omitempty"`
}

// MaxExecSeconds is the most an exec runs before it is ended with SIGKILL.
const MaxExecSeconds = 600

// MaxGuestBytes is the most an exec's output, stdout and stderr together, or a guest file holds:
// above it the call is 413.
const MaxGuestBytes = 16 << 20

// ExecResult is what an exec returns, whole. A command a signal ended has Signal, its number as on
// Linux, and ExitCode 128 plus it, as a shell gives. A command still running at its timeout is ended
// with SIGKILL and is a result, not an error: TimedOut, Signal 9, ExitCode 137, and the Stdout and
// Stderr it wrote until then. A command that did not start has ExitCode 127 and the reason in Stderr.
type ExecResult struct {
	ExitCode int32  `json:"exitCode"`
	Signal   int32  `json:"signal,omitempty"`
	TimedOut bool   `json:"timedOut,omitempty"`
	Stdout   []byte `json:"stdout"`
	Stderr   []byte `json:"stderr"`
}
