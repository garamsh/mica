package etcd_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/machineapi"
	"github.com/garamsh/mvmd/orch/internal/machines"
	machinesetcd "github.com/garamsh/mvmd/orch/internal/machines/etcd"
	"github.com/garamsh/mvmd/orch/internal/orchtest"
)

func record(caller, name, id string) machines.Record {
	return machines.Record{Caller: caller, Name: name, ID: id, Status: machineapi.Status{Phase: machineapi.PhasePending}}
}

func event(r machines.Record, at time.Time) machineapi.Event {
	return machineapi.Event{Type: machineapi.EventStatus, Machine: r.Name, ID: r.ID, Status: r.Status, Time: at}
}

// update writes r through Update with its event, and keeps the error alone.
func update(ctx context.Context, s *machinesetcd.Store, r machines.Record, rev int64, at time.Time) error {
	ev := event(r, at)
	_, err := s.Update(ctx, r, rev, &ev)
	return err
}

func newStore(t *testing.T) *machinesetcd.Store {
	t.Helper()
	c := orchtest.Start(t, orchtest.Options{Members: 1})
	return machinesetcd.New(c.Members[0].Etcd())
}

func TestCreate_RefusesATakenNameOrID(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	now := time.Now()
	r := record("garam", "web", "0123456789abcdef")
	require.NoError(t, s.Create(ctx, r, 0, event(r, now)))
	assert.ErrorIs(t, s.Create(ctx, record("garam", "web", "fedcba9876543210"), 0, event(r, now)), machines.ErrRaced, "the caller's name")
	assert.ErrorIs(t, s.Create(ctx, record("functions", "api", "0123456789abcdef"), 0, event(r, now)), machines.ErrRaced, "another caller's id")
	require.NoError(t, s.Create(ctx, record("functions", "web", "fedcba9876543210"), 0, event(r, now)), "control: the name under another caller with a new id")
}

func TestUpdate_RefusesARecordThatChangedSinceItWasRead(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	r := record("garam", "web", "0123456789abcdef")
	require.NoError(t, s.Create(ctx, r, 0, event(r, time.Now())))
	_, rev, err := s.Machine(ctx, "garam", "web")
	require.NoError(t, err)
	require.NoError(t, update(ctx, s, r, rev, time.Now()), "the record as read")
	assert.ErrorIs(t, update(ctx, s, r, rev, time.Now()), machines.ErrRaced, "the same revision again")
}

func TestEvents_ACursorOlderThanTheLogKeepsIsExpired(t *testing.T) {
	s := newStore(t)
	machinesetcd.KeepEvents(s, 2)
	ctx := t.Context()
	_, start, err := s.Machines(ctx, "garam")
	require.NoError(t, err)
	r := record("garam", "web", "0123456789abcdef")
	require.NoError(t, s.Create(ctx, r, 0, event(r, time.Now())))
	for range 3 {
		_, rev, err := s.Machine(ctx, "garam", "web")
		require.NoError(t, err)
		require.NoError(t, update(ctx, s, r, rev, time.Now()))
	}
	all, _, err := s.Events(ctx, "garam", nil)
	require.NoError(t, err)
	require.Len(t, all, 2, "the log keeps its newest 2")

	_, _, err = s.Events(ctx, "garam", &start)
	assert.ErrorIs(t, err, machines.ErrCursorExpired, "a cursor before an event the log dropped")
	_, last, err := s.Machines(ctx, "garam")
	require.NoError(t, err)
	page, _, err := s.Events(ctx, "garam", &last)
	require.NoError(t, err, "a cursor after the drop is served")
	assert.Empty(t, page)
	other := record("functions", "api", "fedcba9876543210")
	require.NoError(t, s.Create(ctx, other, 0, event(other, time.Now())))
	_, _, err = s.Events(ctx, "functions", &start)
	require.NoError(t, err, "another caller's log dropped nothing")
}

func TestEvents_DropsEventsOlderThanTheAgeBound(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	now := time.Now()
	machinesetcd.SetClock(s, func() time.Time { return now })
	_, start, err := s.Machines(ctx, "garam")
	require.NoError(t, err)
	r := record("garam", "web", "0123456789abcdef")
	require.NoError(t, s.Create(ctx, r, 0, event(r, now.Add(-machinesetcd.MaxEventAge-time.Hour))))
	_, rev, err := s.Machine(ctx, "garam", "web")
	require.NoError(t, err)
	require.NoError(t, update(ctx, s, r, rev, now))

	all, _, err := s.Events(ctx, "garam", nil)
	require.NoError(t, err)
	require.Len(t, all, 1, "the event older than the bound is dropped")
	assert.Equal(t, now.UTC(), all[0].Time.UTC())
	_, _, err = s.Events(ctx, "garam", &start)
	assert.ErrorIs(t, err, machines.ErrCursorExpired)
}

func TestEvents_RefusesACursorAfterTheLog(t *testing.T) {
	s := newStore(t)
	_, rev, err := s.Machines(t.Context(), "garam")
	require.NoError(t, err)
	_, _, err = s.Events(t.Context(), "garam", &rev)
	require.NoError(t, err, "the cursor a list gave")
	ahead := rev + 1000
	_, _, err = s.Events(t.Context(), "garam", &ahead)
	assert.ErrorIs(t, err, machines.ErrBadCursor, strconv.FormatInt(ahead, 10))
}

func TestCreate_RefusesARestoreFromASnapshotThatChangedSinceItWasRead(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	src := record("garam", "src", "0123456789abcdef")
	require.NoError(t, s.Create(ctx, src, 0, event(src, time.Now())))
	_, mrev, err := s.Machine(ctx, "garam", "src")
	require.NoError(t, err)
	snap := machines.Snapshot{Caller: "garam", Snapshot: machineapi.Snapshot{Name: "before", Machine: "src", MachineID: src.ID}}
	require.NoError(t, s.CreateSnapshot(ctx, snap, mrev))
	_, srev, err := s.Snapshot(ctx, "garam", "before")
	require.NoError(t, err)

	restore := record("garam", "restored", "fedcba9876543210")
	restore.Spec.FromSnapshot = &machineapi.SnapshotSource{Snapshot: "before"}
	stored, srev, err := s.Snapshot(ctx, "garam", "before")
	require.NoError(t, err)
	require.NoError(t, s.DeleteSnapshot(ctx, stored, srev))
	assert.ErrorIs(t, s.Create(ctx, restore, srev, event(restore, time.Now())), machines.ErrRaced, "the snapshot deleted since it was read")
	_, _, err = s.Machine(ctx, "garam", "restored")
	assert.ErrorIs(t, err, machines.ErrNotFound, "nothing was written")

	require.NoError(t, s.CreateSnapshot(ctx, snap, mrev))
	_, srev, err = s.Snapshot(ctx, "garam", "before")
	require.NoError(t, err)
	require.NoError(t, s.Create(ctx, restore, srev, event(restore, time.Now())), "control: the snapshot as read")
}

func TestCreateSnapshot_RefusesAMachineThatChangedSinceItWasRead(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	r := record("garam", "web", "0123456789abcdef")
	require.NoError(t, s.Create(ctx, r, 0, event(r, time.Now())))
	_, rev, err := s.Machine(ctx, "garam", "web")
	require.NoError(t, err)
	r.Status.Phase = machineapi.PhaseDeleting
	require.NoError(t, update(ctx, s, r, rev, time.Now()))

	snap := machines.Snapshot{Caller: "garam", Snapshot: machineapi.Snapshot{Name: "before", Machine: "web", MachineID: r.ID}}
	assert.ErrorIs(t, s.CreateSnapshot(ctx, snap, rev), machines.ErrRaced, "the Machine marked deleting since it was read")
	_, _, err = s.Snapshot(ctx, "garam", "before")
	assert.ErrorIs(t, err, machines.ErrNotFound, "nothing was written")
	_, rev, err = s.Machine(ctx, "garam", "web")
	require.NoError(t, err)
	require.NoError(t, s.CreateSnapshot(ctx, snap, rev), "control: the Machine as read")
}

func TestClaimZone_KeepsTheZoneFirstClaimed(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	got, err := s.ClaimZone(ctx, "")
	require.NoError(t, err)
	assert.Empty(t, got, "none recorded, and an empty zone claims nothing")
	got, err = s.ClaimZone(ctx, "m.example.test")
	require.NoError(t, err)
	assert.Equal(t, "m.example.test", got, "the first claim")
	got, err = s.ClaimZone(ctx, "other.example.test")
	require.NoError(t, err)
	assert.Equal(t, "m.example.test", got, "a later claim of another zone gets the first")
	got, err = s.ClaimZone(ctx, "")
	require.NoError(t, err)
	assert.Equal(t, "m.example.test", got, "an empty zone reads it")
}

func TestRouting_ReadsTheMachinesAndTheAliasesAtOneRevision(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	r := record("garam", "web", "0123456789abcdef")
	require.NoError(t, s.Create(ctx, r, 0, event(r, time.Now())))
	_, rev, err := s.Machine(ctx, "garam", "web")
	require.NoError(t, err)
	require.NoError(t, s.CreateAlias(ctx, machines.Alias{Hostname: "app.m.example", Caller: "garam", Machine: "web", MachineID: r.ID}, r, rev))

	recs, aliases, at, err := s.Routing(ctx)
	require.NoError(t, err)
	require.Len(t, recs, 1)
	assert.Equal(t, r.ID, recs[0].ID)
	require.Len(t, aliases, 1)
	assert.Equal(t, "app.m.example", aliases[0].Hostname)
	_, last, err := s.Machine(ctx, "garam", "web")
	require.NoError(t, err)
	assert.GreaterOrEqual(t, at, last, "the revision read is at or after every write it holds")
}

func TestCreateAlias_RefusesAHostnameTakenOrAMachineChangedSinceItWasRead(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	r := record("garam", "web", "0123456789abcdef")
	require.NoError(t, s.Create(ctx, r, 0, event(r, time.Now())))
	_, rev, err := s.Machine(ctx, "garam", "web")
	require.NoError(t, err)
	a := machines.Alias{Hostname: "app.m.example", Caller: "garam", Machine: "web", MachineID: r.ID}
	require.NoError(t, s.CreateAlias(ctx, a, r, rev), "control: the Machine as read and a free hostname")

	_, now, err := s.Machine(ctx, "garam", "web")
	require.NoError(t, err)
	assert.ErrorIs(t, s.CreateAlias(ctx, a, r, now), machines.ErrRaced, "a hostname taken")
	b := machines.Alias{Hostname: "two.m.example", Caller: "garam", Machine: "web", MachineID: r.ID}
	assert.ErrorIs(t, s.CreateAlias(ctx, b, r, rev), machines.ErrRaced, "the Machine written since it was read, by the first alias")
	_, _, err = s.Alias(ctx, "two.m.example")
	assert.ErrorIs(t, err, machines.ErrNotFound, "nothing was written")
}

func TestMarkDeleting_RefusesAMachineGivenAnAliasSinceItWasRead(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	r := record("garam", "web", "0123456789abcdef")
	require.NoError(t, s.Create(ctx, r, 0, event(r, time.Now())))
	_, rev, err := s.Machine(ctx, "garam", "web")
	require.NoError(t, err)
	require.NoError(t, s.CreateAlias(ctx, machines.Alias{Hostname: "app.m.example", Caller: "garam", Machine: "web", MachineID: r.ID}, r, rev))

	deleting := r
	deleting.Status.Phase = machineapi.PhaseDeleting
	assert.ErrorIs(t, s.MarkDeleting(ctx, deleting, rev, nil, event(deleting, time.Now())), machines.ErrRaced,
		"read before the alias, so the delete would leave it routing to a deleting Machine")
	_, now, err := s.Machine(ctx, "garam", "web")
	require.NoError(t, err)
	held, err := s.Aliases(ctx)
	require.NoError(t, err)
	require.NoError(t, s.MarkDeleting(ctx, deleting, now, held, event(deleting, time.Now())), "control: the Machine and its aliases as read")
	_, _, err = s.Alias(ctx, "app.m.example")
	assert.ErrorIs(t, err, machines.ErrNotFound, "the alias goes in the delete's write")
}

func use(r machines.Record, n int64, at time.Time) machines.CallerEvent {
	return machines.CallerEvent{Caller: r.Caller, Seq: n, Event: machineapi.Event{Type: machineapi.EventSecretUse, Machine: r.Name, ID: r.ID, Status: r.Status, Time: at, Secret: "github", Count: n}}
}

func TestAppendUse_AMachinesUseEventsBeyondTheirBoundDropItsOldestUseEventsAndNoStatusEvent(t *testing.T) {
	s := newStore(t)
	machinesetcd.KeepUseEvents(s, 3)
	ctx := t.Context()
	now := time.Now()
	r := record("garam", "web", "0123456789abcdef")
	require.NoError(t, s.Create(ctx, r, 0, event(r, now)))
	_, rev, err := s.Machine(ctx, "garam", "web")
	require.NoError(t, err)
	require.NoError(t, update(ctx, s, r, rev, now.Add(time.Second)))

	require.NoError(t, s.AppendUse(ctx, "h-a", machines.EgressCursor{}, machines.EgressCursor{ID: "l1", Seq: 5}, []machines.CallerEvent{use(r, 1, now), use(r, 2, now), use(r, 3, now), use(r, 4, now), use(r, 5, now)}))

	evs, _, err := s.Events(ctx, "garam", nil)
	require.NoError(t, err)
	var counts []int64
	status := 0
	for _, e := range evs {
		if e.Type == machineapi.EventStatus {
			status++
		} else {
			counts = append(counts, e.Count)
		}
	}
	assert.Equal(t, 2, status, "both status events stay")
	assert.Equal(t, []int64{3, 4, 5}, counts, "the newest three use events stay, oldest first")
}

func TestAppendUse_AUseEventsDropExpiresACursorBeforeIt(t *testing.T) {
	s := newStore(t)
	machinesetcd.KeepUseEvents(s, 1)
	ctx := t.Context()
	r := record("garam", "web", "0123456789abcdef")
	require.NoError(t, s.Create(ctx, r, 0, event(r, time.Now())))
	_, cursor, err := s.Events(ctx, "garam", nil)
	require.NoError(t, err)
	require.NoError(t, s.AppendUse(ctx, "h-a", machines.EgressCursor{}, machines.EgressCursor{ID: "l1", Seq: 2}, []machines.CallerEvent{use(r, 1, time.Now()), use(r, 2, time.Now())}))
	_, _, err = s.Events(ctx, "garam", &cursor)
	assert.ErrorIs(t, err, machines.ErrCursorExpired, "the log no longer holds what followed the cursor")
}

func TestAppendUse_TheCursorMovesWithTheEventsAndOnlyFromWhereItWas(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	r := record("garam", "web", "0123456789abcdef")
	require.NoError(t, s.Create(ctx, r, 0, event(r, time.Now())))
	cur, err := s.EgressCursor(ctx, "h-a")
	require.NoError(t, err)
	assert.Zero(t, cur, "none yet")

	require.NoError(t, s.AppendUse(ctx, "h-a", machines.EgressCursor{}, machines.EgressCursor{ID: "l1", Seq: 4}, []machines.CallerEvent{use(r, 4, time.Now())}))
	assert.ErrorIs(t, s.AppendUse(ctx, "h-a", machines.EgressCursor{}, machines.EgressCursor{ID: "l1", Seq: 4}, []machines.CallerEvent{use(r, 4, time.Now())}), machines.ErrRaced, "the same batch again, from a cursor read before")
	assert.ErrorIs(t, s.AppendUse(ctx, "h-a", machines.EgressCursor{ID: "l1", Seq: 2}, machines.EgressCursor{ID: "l1", Seq: 6}, nil), machines.ErrRaced, "a cursor that is not the stored one")
	cur, err = s.EgressCursor(ctx, "h-a")
	require.NoError(t, err)
	assert.Equal(t, machines.EgressCursor{ID: "l1", Seq: 4}, cur)
	evs, _, err := s.Events(ctx, "garam", nil)
	require.NoError(t, err)
	assert.Len(t, evs, 2, "the status event and one use event, not two")
	require.NoError(t, s.AppendUse(ctx, "h-a", machines.EgressCursor{ID: "l1", Seq: 4}, machines.EgressCursor{ID: "l1", Seq: 9}, nil), "records that make no event still move the cursor")
	cur, _ = s.EgressCursor(ctx, "h-a")
	assert.Equal(t, machines.EgressCursor{ID: "l1", Seq: 9}, cur)
}
