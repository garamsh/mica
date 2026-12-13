package machines

import (
	"context"
	"io"
	"net/netip"
	"time"

	"github.com/garamsh/mvmd/lib/machineapi"
	"github.com/garamsh/mvmd/lib/orchapi"
)

// Clock is the time events are dated by.
type Clock interface {
	Now() time.Time
}

// Service is what the Machine API does for a caller, and what the operator API reads of every
// caller's Machines. Every call names the caller, so it reaches only the caller's records.
type Service interface {
	// Create records the Machine name, or answers it as it is when it has the same spec, State aside.
	// created is true when this call recorded it.
	Create(ctx context.Context, caller, name string, spec machineapi.Spec) (m machineapi.Machine, created bool, err error)
	Machine(ctx context.Context, caller, name string) (machineapi.Machine, error)
	Machines(ctx context.Context, caller string) (machineapi.MachineList, error)
	// Start and Stop set the desired state; a repeat changes nothing.
	Start(ctx context.Context, caller, name string) (machineapi.Machine, error)
	Stop(ctx context.Context, caller, name string, r machineapi.StopRequest) (machineapi.Machine, error)
	// Delete marks the Machine deleting. The reconciler removes it once its volumes are gone.
	Delete(ctx context.Context, caller, name string) (machineapi.Machine, error)
	// PutSnapshot records the snapshot name of r.Machine, or answers it as it is when it is of the
	// same Machine. created is true when this call recorded it.
	PutSnapshot(ctx context.Context, caller, name string, r machineapi.SnapshotRequest) (s machineapi.Snapshot, created bool, err error)
	Snapshot(ctx context.Context, caller, name string) (machineapi.Snapshot, error)
	Snapshots(ctx context.Context, caller string) ([]machineapi.Snapshot, error)
	DeleteSnapshot(ctx context.Context, caller, name string) error
	// Exec runs a command in the running Machine's guest, and ReadFile and WriteFile read and
	// replace one of its files, whole, through the Machine's host.
	Exec(ctx context.Context, caller, name string, r machineapi.ExecRequest) (machineapi.ExecResult, error)
	// The calls of an exec session (naru ADR 0148): the caller names a command, reads its output
	// while it runs, from an offset it may read again from, writes its input, and signals it.
	// ExecOutput returns the host's lines as they come, which the caller closes.
	StartExecSession(ctx context.Context, caller, name, id string, r machineapi.ExecSessionRequest) (machineapi.ExecSession, error)
	ExecOutput(ctx context.Context, caller, name, id string, after uint64) (io.ReadCloser, error)
	WriteExecInput(ctx context.Context, caller, name, id string, r machineapi.ExecInputRequest) (machineapi.ExecInputResult, error)
	SignalExec(ctx context.Context, caller, name, id string, signal int32) error
	ReadFile(ctx context.Context, caller, name, path string) ([]byte, error)
	WriteFile(ctx context.Context, caller, name, path string, content []byte) error
	// Events returns the caller's events after the cursor since, the whole log when since is empty.
	Events(ctx context.Context, caller, since string) (machineapi.EventPage, error)
	// All is every caller's Machines, and OperatorMachine one, for the operator API.
	All(ctx context.Context) ([]orchapi.Machine, error)
	OperatorMachine(ctx context.Context, caller, name string) (orchapi.Machine, error)
	// Move records a move of the caller's Machine, by the operator's subject or ByDrain, which the
	// reconciler carries out; a repeat of the move in progress answers it. CancelMove abandons the
	// move before its commit.
	Move(ctx context.Context, by, caller, name string, req orchapi.MoveRequest) (orchapi.Machine, error)
	CancelMove(ctx context.Context, caller, name string) (orchapi.Machine, error)
	// AbandonedVolumes lists the volumes Machines left on abandoned hosts, and
	// DeleteAbandonedVolumes forgets one Machine's at one epoch.
	AbandonedVolumes(ctx context.Context) ([]orchapi.AbandonedVolumes, error)
	DeleteAbandonedVolumes(ctx context.Context, caller, name, host string, epoch uint64) error
	// PutAlias publishes hostname for one of the caller's Machines; created is true when this call
	// recorded it. Alias and DeleteAlias reach the caller's own alias.
	PutAlias(ctx context.Context, caller, hostname string, r machineapi.AliasRequest) (a machineapi.Alias, created bool, err error)
	Alias(ctx context.Context, caller, hostname string) (machineapi.Alias, error)
	DeleteAlias(ctx context.Context, caller, hostname string) error
	// PutSecret sets the caller's secret, replacing what its name held; created is true when this
	// call made it. Secret, Secrets and DeleteSecret reach the caller's own secrets. No answer holds
	// a value (ADR 0081 item 6).
	PutSecret(ctx context.Context, caller, name string, r machineapi.SecretRequest) (s machineapi.Secret, created bool, err error)
	Secret(ctx context.Context, caller, name string) (machineapi.Secret, error)
	Secrets(ctx context.Context, caller string) ([]machineapi.Secret, error)
	DeleteSecret(ctx context.Context, caller, name string) error
	// GatewayKeys answers the gateway keys a secret's value may be sealed to, ordered by ID; the
	// operator adds one from its PEM, as openssl pkey -pubout writes it, and deletes one no secret
	// is sealed to (ADR 0104 item 2). A secret's PUT names one of them, its keyId, or is refused.
	GatewayKeys(ctx context.Context) ([]machineapi.GatewayKey, error)
	AddGatewayKey(ctx context.Context, pem []byte) (k machineapi.GatewayKey, created bool, err error)
	DeleteGatewayKey(ctx context.Context, id string) error
	// PutCaller and Callers are the operator's grants of alias domains (naru ADR 0112 item 3).
	PutCaller(ctx context.Context, c Caller) (Caller, error)
	Callers(ctx context.Context) ([]Caller, error)
}

// retries bounds how often a write reads again after another write got in first.
const retries = 8

type service struct {
	store Store
	clock Clock
	// zone is the zone of the stable names, such as "garam.run", where no alias is taken.
	zone string
	// guests reaches the Machines' guests; nil on a member that reaches no host.
	guests Guests
	// forbidden are the prefixes no Machine reaches, --forbidden-prefix (ADR 0088).
	forbidden []netip.Prefix
}

// NewService returns the Service over store, giving each Machine its stable name under zone and
// reaching its guest through guests, which may be nil on a member that reaches no host. A create
// whose egress rule overlaps one of forbidden is refused with a *machineapi.EgressForbiddenError.
func NewService(store Store, clock Clock, zone string, guests Guests, forbidden []netip.Prefix) Service {
	return &service{store: store, clock: clock, zone: zone, guests: guests, forbidden: forbidden}
}

// event is the record's status as an event of its caller's log.
func (s *service) event(typ machineapi.EventType, r Record) machineapi.Event {
	return machineapi.Event{Type: typ, Machine: r.Name, ID: r.ID, Status: r.Status, Time: s.clock.Now().UTC()}
}
