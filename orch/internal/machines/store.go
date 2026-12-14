package machines

import (
	"context"
	"errors"

	"github.com/garamsh/mvmd/lib/hostapi"
	"github.com/garamsh/mvmd/lib/machineapi"
)

// Entry is a stored Machine and the revision of its last write.
type Entry struct {
	Record
	Rev int64
}

// SnapshotEntry is a stored snapshot and the revision of its last write.
type SnapshotEntry struct {
	Snapshot
	Rev int64
}

// CallerEvent is a use event for a caller's log, made from the host's record number Seq.
type CallerEvent struct {
	Caller string
	Seq    int64
	Event  machineapi.Event
}

// EgressCursor is the last record of a host's egress ledger orch appended: the ledger's ID and the
// record's sequence in it. A host whose file was lost makes a ledger of another ID.
type EgressCursor struct {
	ID  string `json:"id"`
	Seq int64  `json:"seq"`
}

// MaxUseBatch is the most use events one AppendUse takes.
const MaxUseBatch = 100

// Allocation is what orch has given away on one host, under /naru/orch/host-allocations/<host>: the
// sum of the resources of the Machines bound there, volumes included (naru ADR 0110 item 2), and the
// revision it was read at, 0 when the host has none.
type Allocation struct {
	hostapi.Resources
	Rev int64
	// Takes is a write that takes capacity on the host, which the store refuses (ErrRaced) once the
	// host is abandoned: a pass that read the host before its abandonment places nothing there.
	Takes bool
}

// ErrRaced is a write's refusal when a record it depends on is taken or changed since it was read.
// The writer reads again.
var ErrRaced = errors.New("a record the write depends on changed since it was read")

// Store keeps the records and each caller's event log. A revision is etcd's: an event's cursor is
// the revision that committed it, so a cursor only grows, whichever member wrote it.
type Store interface {
	// Machine returns the caller's Machine and the revision of its last write; ErrNotFound when
	// there is none.
	Machine(ctx context.Context, caller, name string) (Record, int64, error)
	// Machines returns the caller's Machines, ordered by name, and the revision the read is current
	// at, which is the cursor of the caller's log the list is current at.
	Machines(ctx context.Context, caller string) ([]Record, int64, error)
	// All returns every caller's Machines, ordered by caller and name.
	All(ctx context.Context) ([]Entry, error)
	// Create writes r and appends ev to its caller's log in one transaction, while no Machine of the
	// caller's has the name, none of any caller's has the id, and, when r restores from a snapshot,
	// that snapshot is still the one written at from; ErrRaced otherwise.
	Create(ctx context.Context, r Record, from int64, ev machineapi.Event) error
	// Update writes r, and appends ev when it is not nil, in one transaction, while the record is
	// still the one written at rev; ErrRaced otherwise. It returns the revision it wrote at.
	Update(ctx context.Context, r Record, rev int64, ev *machineapi.Event) (int64, error)
	// Snapshot returns the caller's snapshot and the revision of its write; ErrNotFound when there
	// is none.
	Snapshot(ctx context.Context, caller, name string) (Snapshot, int64, error)
	// AllSnapshots returns every caller's snapshots.
	AllSnapshots(ctx context.Context) ([]SnapshotEntry, error)
	// UpdateSnapshot writes s, and del when it is not nil, while s is still the one written at rev,
	// and returns the revision it wrote at; ErrRaced otherwise.
	UpdateSnapshot(ctx context.Context, s Snapshot, rev int64, del *Deletion) (int64, error)
	// Snapshots returns the caller's snapshots, ordered by name.
	Snapshots(ctx context.Context, caller string) ([]Snapshot, error)
	// CreateSnapshot writes s while the caller has no snapshot of its name and the snapshot's Machine
	// is still the one written at machine; ErrRaced otherwise.
	CreateSnapshot(ctx context.Context, s Snapshot, machine int64) error
	// DeleteSnapshot removes s, while it is still the one written at rev, and records its Deletion
	// when it names a host; ErrRaced otherwise.
	DeleteSnapshot(ctx context.Context, s Snapshot, rev int64) error
	// Deletions returns every snapshot deletion, done or not.
	Deletions(ctx context.Context) ([]Deletion, error)
	// PutDeletion writes d, as done once its disk snapshots are gone.
	PutDeletion(ctx context.Context, d Deletion) error
	// DropDeletion removes a deletion, once it is done and TombstoneAge old.
	DropDeletion(ctx context.Context, id string) error
	// Tombstones returns every removed Machine's tombstone by id.
	Tombstones(ctx context.Context) (map[string]Tombstone, error)
	// DropTombstone removes a tombstone once it is TombstoneAge old.
	DropTombstone(ctx context.Context, id string) error
	// Allocations returns each host's allocation that has one.
	Allocations(ctx context.Context) (map[string]Allocation, error)
	// Bind writes r, which names its binding, with its host's allocation of a new sum, while r is
	// still the one written at rev and the allocation the one read; ErrRaced otherwise. So two
	// placements never both take the last of a host.
	// It returns the revision it wrote at, the record's and the allocation's.
	Bind(ctx context.Context, r Record, rev int64, alloc Allocation) (int64, error)
	// Allocate writes r, and ev when it is not nil, with the host's allocation of a new sum, while r
	// is still the one written at rev and the allocation the one read; ErrRaced otherwise. A move
	// holds and frees its target's and its source's capacity so. It returns the revision it wrote at.
	Allocate(ctx context.Context, r Record, rev int64, host string, alloc Allocation, ev *machineapi.Event) (int64, error)
	// Remove deletes r and frees its id and name, appending ev, writes its tombstone, dated by ev,
	// and writes its host's allocation's new sum when alloc is not nil, while r and the allocation
	// are still the ones read; ErrRaced otherwise.
	// It returns the revision it wrote at, the allocation's.
	Remove(ctx context.Context, r Record, rev int64, alloc *Allocation, ev machineapi.Event) (int64, error)
	// Events returns the caller's events committed after the revision after, oldest first, and the
	// revision the read is current at. A nil after is the whole log. A revision above the current one
	// is ErrBadCursor; one older than the log keeps is ErrCursorExpired.
	Events(ctx context.Context, caller string, after *int64) ([]machineapi.Event, int64, error)
	// EgressCursor returns the last record of the host's egress gateway appended as a use event, the
	// zero cursor when none.
	EgressCursor(ctx context.Context, host string) (EgressCursor, error)
	// AppendUse appends the use events, at most MaxUseBatch, to their callers' logs, which bound them
	// apart from the status events, and moves the host's cursor from one sequence to the other in the
	// same transaction, while it is still from; ErrRaced otherwise.
	AppendUse(ctx context.Context, host string, from, to EgressCursor, evs []CallerEvent) error
	// MarkDeleting writes r, marked deleting, removes aliases, its Machine's, and appends ev in one
	// transaction, while r and each alias are still the ones read; ErrRaced otherwise. An alias's
	// create writes its Machine, so one created since r was read fails the guard.
	MarkDeleting(ctx context.Context, r Record, rev int64, aliases []AliasEntry, ev machineapi.Event) error
	// Alias returns the alias of hostname and the revision of its write; ErrNotFound when there is
	// none.
	Alias(ctx context.Context, hostname string) (Alias, int64, error)
	// Aliases returns every alias, ordered by hostname.
	Aliases(ctx context.Context) ([]AliasEntry, error)
	// CreateAlias writes a while no alias holds its hostname, and writes m again, so its revision
	// moves, while m is still the one written at machine; ErrRaced otherwise.
	CreateAlias(ctx context.Context, a Alias, m Record, machine int64) error
	// DeleteAlias removes a while it is still the one written at rev; ErrRaced otherwise.
	DeleteAlias(ctx context.Context, a Alias, rev int64) error
	// Secret returns the caller's secret; ErrNotFound when there is none.
	Secret(ctx context.Context, caller, name string) (Secret, error)
	// Secrets returns the caller's secrets, ordered by name.
	Secrets(ctx context.Context, caller string) ([]Secret, error)
	// PutSecret writes s over what its name held, and reports whether it made it, once check takes
	// what the name held, nil when nothing, and while that and the gateway key s is sealed to are
	// still the ones read: check's error otherwise, or ErrGatewayKeyNotFound when the store holds no
	// key s.KeyID.
	PutSecret(ctx context.Context, s Secret, check func(stored *Secret) error) (created bool, err error)
	// GatewaySecrets returns every caller's secrets and the revision of the store they were read at.
	GatewaySecrets(ctx context.Context) ([]Secret, int64, error)
	// DeleteSecret removes the caller's secret; ErrNotFound when there is none.
	DeleteSecret(ctx context.Context, caller, name string) error
	// GatewayKeys returns the gateway keys a secret's value may be sealed to, ordered by ID.
	GatewayKeys(ctx context.Context) ([]machineapi.GatewayKey, error)
	// PutGatewayKey writes k, and reports whether the store did not hold it.
	PutGatewayKey(ctx context.Context, k machineapi.GatewayKey) (created bool, err error)
	// DeleteGatewayKey removes the key id while no secret is sealed to it: ErrGatewayKeyInUse while
	// one is, and ErrNotFound when the store holds no such key.
	DeleteGatewayKey(ctx context.Context, id string) error
	// Caller returns what the operator granted the caller; an empty grant when nothing.
	Caller(ctx context.Context, name string) (Caller, error)
	// Callers returns every grant, ordered by name.
	Callers(ctx context.Context) ([]Caller, error)
	// PutCaller writes the caller's grant.
	PutCaller(ctx context.Context, c Caller) error
	// ClaimZone records zone as the zone of the cluster's stable names when none is recorded, and
	// returns the recorded one. An empty zone claims nothing and returns what is recorded, if any.
	ClaimZone(ctx context.Context, zone string) (string, error)
}
