// Package machines serves the Machine API, machines/v1alpha1, from mvm-hostd in single-host mode
// (naru ADR 0146): the Machines of this host alone, with their records in a file of hostd's state
// directory, a reconciler that makes mvmd hold what the records ask through hostd's own code, and
// callers whose certificates the signer on the same host issues. It runs no orch and no etcd, and
// imports nothing of orch/.
package machines

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	"github.com/garamsh/mvmd/lib/egressapi"
	"github.com/garamsh/mvmd/lib/hostapi"
	"github.com/garamsh/mvmd/lib/identity"
	"github.com/garamsh/mvmd/lib/machineapi"
	"github.com/garamsh/mvmd/lib/routeapi"
)

// Host is hostd's own microVM, snapshot and guest code, as the Machine API calls it in process: the
// host API's operations, *hostapi.Client over api.Server.Local. A microVM, disk snapshot or file
// that is not there is a *hostapi.Error of status 404.
type Host interface {
	Host(ctx context.Context) (hostapi.Host, error)
	MicroVMs(ctx context.Context) ([]hostapi.MicroVM, error)
	CreateMicroVM(ctx context.Context, r hostapi.CreateRequest) (hostapi.MicroVM, error)
	StartMicroVM(ctx context.Context, name string) (hostapi.MicroVM, error)
	StopMicroVM(ctx context.Context, name string, r hostapi.StopRequest) (hostapi.MicroVM, error)
	DeleteMicroVM(ctx context.Context, name string) error
	SnapshotDisk(ctx context.Context, microVM, disk string, r hostapi.DiskSnapshotRequest) (hostapi.DiskSnapshot, error)
	DiskSnapshots(ctx context.Context) ([]hostapi.DiskSnapshot, error)
	DeleteDiskSnapshot(ctx context.Context, name string) error
	Exec(ctx context.Context, microVM string, r hostapi.ExecRequest) (hostapi.ExecResult, error)
	StartExecSession(ctx context.Context, microVM, id string, r hostapi.ExecSessionRequest) (hostapi.ExecSession, error)
	ExecSessionOutput(ctx context.Context, microVM, id string, after uint64) (io.ReadCloser, error)
	WriteExecSessionInput(ctx context.Context, microVM, id string, r hostapi.ExecInputRequest) (hostapi.ExecInputResult, error)
	SignalExecSession(ctx context.Context, microVM, id string, signal int32) error
	ReadFile(ctx context.Context, microVM, path string) ([]byte, error)
	WriteFile(ctx context.Context, microVM, path string, content []byte) error
	PutRoutes(ctx context.Context, t routeapi.Table) (hostapi.RoutesAnswer, error)
}

// Credentials is the signer on the same host, as a caller's registration and renewal reach it: the
// Machine API passes each and adds no authority (naru ADR 0146 item 5). Its refusals are answered
// as SignerSocket's are. Its authorities are what the host's proxy checks a caller-only service's
// clients against (ADR 0082 item 4).
type Credentials interface {
	RegisterCaller(ctx context.Context, token string, csr []byte) (identity.Issued, error)
	RenewCaller(ctx context.Context, signed []byte) (identity.Issued, error)
	Authorities(ctx context.Context) (identity.Authorities, error)
}

// Options are what the Machine API of a single host is made of.
type Options struct {
	// Zone is the zone of the stable names, --machine-zone.
	Zone string
	// File is the records file, written whole, mode 0600, on every change and read at start.
	File string
	Host Host
	// Signer is the host's signer; Revocations the list a caller's certificate is checked against,
	// nil for a host that checks none.
	Signer      Credentials
	Revocations *identity.RevocationList
	// AliasDomains are the domains outside the zone each caller may publish aliases in, by caller,
	// from hostd's configuration (naru ADR 0146 item 6).
	AliasDomains map[string][]string
	// Routes has the reconciler put the proxy's routes through the host, which a host that runs a
	// proxy takes (naru ADR 0146 item 7).
	Routes bool
	// CallerOnly forwards every service's names only for its Machine's caller, as if each were
	// callerOnly, --machine-caller-only: a host whose proxy only the host's own users reach, where
	// a service open to any client would be open to each of them (ADR 0108).
	CallerOnly bool
	// Gateway is the host side of every microVM's tap, --machine-gateway, which the host's proxy
	// reaches a Machine from. Each Machine admits it at its services' ports and nothing else does
	// (ADR 0082); no address admits nothing.
	Gateway netip.Addr
	// Forbidden are the prefixes no Machine of the host reaches, --forbidden-prefix: a create whose
	// egress rule overlaps one is 422 egress-forbidden (ADR 0088, MA-54).
	Forbidden []netip.Prefix
	// Egress is hostd's egress component, which each pass gives the secrets the Machines bind; nil on
	// a host with no egress gateway.
	Egress Egress
	// Interval is the time between the reconciler's passes; zero is 10 seconds. A write of the API
	// starts one at once.
	Interval time.Duration
	Log      *slog.Logger
	// Now is the clock of the events and the alias certificates' checks; nil is time.Now.
	Now func() time.Time
}

// The event log a caller has, as orch bounds its own (machines.md, MA-19).
const (
	logSize = 20000
	logAge  = 7 * 24 * time.Hour
	// useLogSize bounds the use events of a log apart from its status events, so they never push a
	// status event out (naru ADR 0117 item 2).
	useLogSize = 20000
)

// maxAliasesPerMachine is the most aliases a Machine holds (MA-42).
const maxAliasesPerMachine = 64

// refusal is an answer of the API that is not a success: its status, code and message.
type refusal struct {
	status int
	code   machineapi.Code
	msg    string
	// earliest is the earliest offset of an exec output the guest holds, on CodeOutputGone.
	earliest uint64
}

func (r *refusal) Error() string { return r.msg }

func refuse(status int, code machineapi.Code, format string, a ...any) error {
	return &refusal{status: status, code: code, msg: fmt.Sprintf(format, a...)}
}

// Server is the Machine API of one host and its reconciler.
type Server struct {
	o    Options
	wake chan struct{}
	// registrations bounds the registrations of each source and of all together.
	registrations limiter

	mu sync.Mutex
	// rec is the records as last written to o.File, and saved its bytes, to which a failed write
	// returns.
	rec   *records
	saved []byte
	// lastRoutes are the routes of the last table put, whose revision moves when they change.
	lastRoutes []routeapi.Route
	// givenSecrets are the secrets the egress component last took, values and all, which stay in
	// memory only.
	givenSecrets []egressapi.Secret
}

// records is the records file: every caller's Machines, snapshots, aliases and secrets, and each
// caller's event log. It holds the specs' env values and files, the aliases' keys and the secrets'
// values, so it is mode 0600.
type records struct {
	// Machines, Snapshots and Secrets are by caller and name, "<caller>/<name>"; Aliases by hostname.
	Machines  map[string]*machine  `json:"machines"`
	Snapshots map[string]*snapshot `json:"snapshots"`
	Aliases   map[string]*alias    `json:"aliases"`
	Secrets   map[string]*secret   `json:"secrets"`
	Logs      map[string]*eventLog `json:"logs"`
	// RoutesRevision is the revision of the last routing table put to the host.
	RoutesRevision int64 `json:"routesRevision,omitempty"`
	// EgressCursor is the sequence of the last egress record appended to the logs as a use event.
	EgressCursor int64 `json:"egressCursor,omitempty"`
	// EgressLedger is the id of the egress ledger the cursor is of.
	EgressLedger string `json:"egressLedger,omitempty"`
}

// machine is a Machine's record: its spec as created, with the values a read never answers.
type machine struct {
	Caller string            `json:"caller"`
	Name   string            `json:"name"`
	ID     string            `json:"id"`
	Spec   machineapi.Spec   `json:"spec"`
	Status machineapi.Status `json:"status"`
	// StopGraceSeconds is the grace of the last stop.
	StopGraceSeconds uint32 `json:"stopGraceSeconds,omitempty"`
	// Placed is a Machine whose shape the host met, which holds its share of the host's capacity.
	Placed bool `json:"placed,omitempty"`
	// Refused is the generation whose create the host refused, which is not tried again.
	Refused uint64 `json:"refused,omitempty"`
	// Address is the private address mvmd gave the microVM, which the proxy's routes name.
	Address netip.Addr `json:"address,omitzero"`
}

// microVM is the name of the Machine's microVM: the epoch never moves on one host (naru ADR 0146
// item 3).
func (m *machine) microVM() string { return machineapi.MachinePrefix + m.ID + "-0" }

func (m *machine) read() machineapi.Machine {
	return machineapi.Machine{Name: m.Name, ID: m.ID, Spec: m.Spec.Redact(), Status: m.Status}
}

// snapshot is a snapshot's record. Its disk snapshots on the host are s-<id>-<i>, one for each
// volume of its spec, in order.
type snapshot struct {
	Caller   string              `json:"caller"`
	ID       string              `json:"id"`
	Snapshot machineapi.Snapshot `json:"snapshot"`
}

func diskSnapshot(id string, i int) string { return fmt.Sprintf("s-%s-%d", id, i) }

// alias is an alias's record: the request, key included, and its read.
type alias struct {
	Caller    string                  `json:"caller"`
	MachineID string                  `json:"machineId"`
	Request   machineapi.AliasRequest `json:"request"`
	Alias     machineapi.Alias        `json:"alias"`
}

// eventLog is a caller's events, oldest first; Seq is the sequence number of the newest, and a
// cursor is a sequence number.
type eventLog struct {
	Seq uint64 `json:"seq"`
	// Floor is the sequence of the newest event the log dropped, 0 when none.
	Floor  uint64   `json:"floor,omitempty"`
	Events []logged `json:"events"`
}

type logged struct {
	Seq   uint64           `json:"seq"`
	Event machineapi.Event `json:"event"`
}

// capabilities are what a Machine of one host can do: snapshots of its volumes, and no move
// (naru ADR 0146 item 8). A GPU is the Machine's own.
func capabilities(s machineapi.Spec) machineapi.Capabilities {
	c := offered()
	if g := s.Shape.GPU; g != nil {
		gpu := *g
		c.GPU = &gpu
	}
	return c
}

// offered are the capabilities info answers: every value a Machine of this server reports.
func offered() machineapi.Capabilities {
	return machineapi.Capabilities{Snapshot: []machineapi.SnapshotKind{machineapi.SnapshotVolumes}, Move: []machineapi.MoveKind{}}
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func key(caller, name string) string { return caller + "/" + name }
