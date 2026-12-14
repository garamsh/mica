package machines_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/garamsh/mvmd/lib/hostapi"
	"github.com/garamsh/mvmd/lib/machineapi"
	"github.com/garamsh/mvmd/lib/orchapi"
	"github.com/garamsh/mvmd/orch/internal/machines"
	machinesetcd "github.com/garamsh/mvmd/orch/internal/machines/etcd"
)

// placedOnA is a rig of h-a, which takes the Machine web as the larger host, and h-b, with web
// running on h-a and a file on its volume.
func placedOnA(t *testing.T) (*rig, machineapi.Machine) {
	t.Helper()
	r := newRig(t, host("h-a", 64*gib), host("h-b", 32*gib))
	m := r.create("web", spec())
	r.pass()
	require.Equal(t, "h-a", r.record("web").Binding.Host)
	require.NoError(t, r.svc.WriteFile(t.Context(), "garam", "web", "/data/state", []byte("kept")))
	return r, m
}

func (r *rig) move(req orchapi.MoveRequest) orchapi.Machine {
	r.t.Helper()
	m, err := r.svc.Move(r.t.Context(), "operator", "garam", "web", req)
	require.NoError(r.t, err)
	return m
}

// moved checks the Machine runs on h-b at epoch 2 with its volume's file, and h-a holds nothing of it.
func (r *rig) moved(m machineapi.Machine) {
	r.t.Helper()
	rec := r.record("web")
	assert.Nil(r.t, rec.Move, "the move ended")
	require.NotNil(r.t, rec.Binding)
	assert.Equal(r.t, machines.Binding{Host: "h-b", Epoch: 2}, *rec.Binding)
	assert.Equal(r.t, machineapi.PhaseRunning, rec.Status.Phase)
	assert.Empty(r.t, r.hosts.MicroVMs("h-a"), "the source's copy is gone")
	assert.Equal(r.t, "running", r.hosts.MicroVMs("h-b")["m-"+m.ID+"-2"].State)
	got, err := r.svc.ReadFile(r.t.Context(), "garam", "web", "/data/state")
	require.NoError(r.t, err)
	assert.Equal(r.t, []byte("kept"), got, "the volume came with it")
	assert.Equal(r.t, hostapi.Resources{}, r.allocation("h-a"), "the source's capacity is freed")
	assert.Equal(r.t, hostapi.Resources{CPU: 2, Memory: 4 * gib, Disk: 30 * gib}, r.allocation("h-b"))
}

func TestMove_StopsCopiesAndStartsTheMachineOnAnotherHost(t *testing.T) {
	r, m := placedOnA(t)
	got := r.move(orchapi.MoveRequest{})
	require.NotNil(t, got.Move)
	assert.Equal(t, orchapi.MoveRequested, got.Move.Step)
	assert.Equal(t, "h-a", got.Move.Source)
	r.pass()

	r.moved(m)
	creates := r.hosts.Creates("h-b")
	require.Len(t, creates, 1)
	assert.True(t, creates[0].NoStart, "the target is made stopped and started after the commit")
	assert.Equal(t, []hostapi.DiskSpec{{Name: "data", SizeBytes: 20 * gib, MountPath: "/data", Imported: true}}, creates[0].Disks, "on the imported volume")
	assert.Equal(t, []uint32{0}, r.hosts.Graces("h-a"), "the source was stopped first")
	phases, _ := r.phases(m.ID)
	assert.Equal(t, []machineapi.Phase{machineapi.PhasePending, machineapi.PhaseStarting, machineapi.PhaseRunning, machineapi.PhaseMoving, machineapi.PhaseRunning}, phases)
	ev := r.fleet.of(machines.EventMoved)
	require.Len(t, ev, 1)
	assert.Equal(t, map[string]string{"id": m.ID, "from": "h-a", "to": "h-b", "by": "operator"}, ev[0].Detail)
}

func TestMove_LeavesAMachineDesiredStoppedStopped(t *testing.T) {
	r, m := placedOnA(t)
	_, err := r.svc.Stop(t.Context(), "garam", "web", machineapi.StopRequest{})
	require.NoError(t, err)
	r.pass()
	r.move(orchapi.MoveRequest{})
	r.pass()

	rec := r.record("web")
	assert.Nil(t, rec.Move)
	assert.Equal(t, "h-b", rec.Binding.Host)
	assert.Equal(t, machineapi.PhaseStopped, rec.Status.Phase)
	assert.Equal(t, "created", r.hosts.MicroVMs("h-b")["m-"+m.ID+"-2"].State, "never started")
	assert.Empty(t, r.hosts.MicroVMs("h-a"))
}

// killing fails every write after the first n, as a leader that dies there leaves the store.
type killing struct {
	machines.Store
	mu     sync.Mutex
	writes int
	n      int
}

var errKilled = errors.New("the leader died")

func (k *killing) write() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.writes++
	if k.writes > k.n {
		return errKilled
	}
	return nil
}

func (k *killing) Update(ctx context.Context, rec machines.Record, rev int64, ev *machineapi.Event) (int64, error) {
	if err := k.write(); err != nil {
		return 0, err
	}
	return k.Store.Update(ctx, rec, rev, ev)
}

func (k *killing) Allocate(ctx context.Context, rec machines.Record, rev int64, host string, a machines.Allocation, ev *machineapi.Event) (int64, error) {
	if err := k.write(); err != nil {
		return 0, err
	}
	return k.Store.Allocate(ctx, rec, rev, host, a, ev)
}

func TestMove_ANewLeaderFinishesAMoveTheOldOneLeftAtAnyStep(t *testing.T) {
	for n := 0; ; n++ {
		r, m := placedOnA(t)
		r.move(orchapi.MoveRequest{})
		k := &killing{Store: r.store, n: n}
		old := machines.NewReconciler(machines.ReconcilerConfig{Store: k, Hosts: r.hosts, Clock: r.clock, Reserve: machines.Reserve{CPU: 1, Memory: 2 * gib}, Fleet: r.fleet})
		err := old.Reconcile(t.Context())
		if k.writes <= n {
			// The old leader finished with no write failed: every step was killed once.
			require.NoError(t, err)
			require.Greater(t, n, 5, "the move has a write per step")
			r.moved(m)
			return
		}
		require.ErrorIs(t, err, errKilled, "after %d writes", n)
		step := "none"
		if mv := r.record("web").Move; mv != nil {
			step = string(mv.Step)
		}
		// A new leader is a new reconciler over the same store and hosts.
		r.rec = machines.NewReconciler(machines.ReconcilerConfig{Store: r.store, Hosts: r.hosts, Clock: r.clock, Reserve: machines.Reserve{CPU: 1, Memory: 2 * gib}, Fleet: r.fleet})
		r.pass()
		t.Run(step, func(t *testing.T) { r.t = t; r.moved(m) })
	}
}

func TestMove_CopiesAVolumeAgainAfterTheTargetRefusedItsStream(t *testing.T) {
	r, m := placedOnA(t)
	r.hosts.RefuseImports("h-b", &hostapi.Error{Status: http.StatusConflict, Code: hostapi.CodeDigestMismatch, Message: "the stream's digest is not the request's"})
	r.move(orchapi.MoveRequest{})
	r.pass()

	rec := r.record("web")
	require.NotNil(t, rec.Move)
	assert.Equal(t, machines.MoveStopped, rec.Move.Step, "the move waits at the copy")
	assert.Contains(t, rec.Move.Reason, "the copy of the volume data failed and is tried again")
	assert.Equal(t, "h-a", rec.Binding.Host, "the Machine is still the source's")
	assert.Equal(t, machineapi.PhaseMoving, rec.Status.Phase)

	r.hosts.RefuseImports("h-b", nil)
	r.pass()
	r.moved(m)
	exports, imports := r.hosts.Transfers("h-a")
	assert.Equal(t, 2, exports, "a new grant for the second copy")
	assert.Zero(t, imports)
}

func TestMove_ACancelBeforeTheCommitStartsTheSourceAgainAndFreesTheTarget(t *testing.T) {
	r, m := placedOnA(t)
	r.hosts.RefuseImports("h-b", &hostapi.Error{Status: http.StatusServiceUnavailable, Code: hostapi.CodeBusy, Message: "busy"})
	r.move(orchapi.MoveRequest{})
	r.pass()
	r.pass()
	require.Equal(t, hostapi.Resources{CPU: 2, Memory: 4 * gib, Disk: 30 * gib}, r.allocation("h-b"), "the target's capacity is held")
	assert.Equal(t, "stopped", r.hosts.MicroVMs("h-a")["m-"+m.ID+"-1"].State, "the host's work leaves the stopped source to the move")
	assert.Empty(t, r.fleet.of(machines.EventAllocationDrift), "the move's reservation is accounted")
	assert.Empty(t, r.fleet.of(machines.EventRestart))
	got, err := r.svc.CancelMove(t.Context(), "garam", "web")
	require.NoError(t, err)
	assert.True(t, got.Move.Cancelled)
	r.pass()

	rec := r.record("web")
	assert.Nil(t, rec.Move)
	assert.Equal(t, machines.Binding{Host: "h-a", Epoch: 1}, *rec.Binding)
	assert.Equal(t, machineapi.PhaseRunning, rec.Status.Phase)
	assert.Equal(t, "running", r.hosts.MicroVMs("h-a")["m-"+m.ID+"-1"].State, "the source runs again")
	assert.Empty(t, r.hosts.MicroVMs("h-b"))
	assert.Equal(t, hostapi.Resources{}, r.allocation("h-b"), "the target's capacity is freed")
	ev := r.fleet.of(machines.EventMoveAborted)
	require.Len(t, ev, 1)
	assert.Equal(t, "stopped", ev[0].Detail["step"])
	assert.Equal(t, "the operator cancelled the move", ev[0].Detail["reason"])
}

func TestMove_ATargetThatRefusesTheMachineEndsTheMoveOnTheSource(t *testing.T) {
	r, m := placedOnA(t)
	r.hosts.Refuse("h-b", &hostapi.Error{Status: http.StatusUnprocessableEntity, Message: "image: not found"})
	r.move(orchapi.MoveRequest{})
	r.pass()

	rec := r.record("web")
	assert.Nil(t, rec.Move)
	assert.Equal(t, "h-a", rec.Binding.Host)
	assert.Equal(t, "running", r.hosts.MicroVMs("h-a")["m-"+m.ID+"-1"].State)
	assert.Equal(t, hostapi.Resources{}, r.allocation("h-b"))
	ev := r.fleet.of(machines.EventMoveAborted)
	require.Len(t, ev, 1)
	assert.Equal(t, "the target refused the Machine: image: not found", ev[0].Detail["reason"])
}

func TestMove_ADeleteBeforeTheCommitEndsTheMoveAndThenTheMachine(t *testing.T) {
	r, m := placedOnA(t)
	r.hosts.RefuseImports("h-b", &hostapi.Error{Status: http.StatusServiceUnavailable, Code: hostapi.CodeBusy, Message: "busy"})
	r.move(orchapi.MoveRequest{})
	r.pass()
	_, err := r.svc.Delete(t.Context(), "garam", "web")
	require.NoError(t, err)
	r.pass()
	r.pass()

	_, _, err = r.store.Machine(t.Context(), "garam", "web")
	assert.ErrorIs(t, err, machines.ErrNotFound, "the Machine is gone")
	assert.Empty(t, r.hosts.MicroVMs("h-a"))
	assert.Empty(t, r.hosts.MicroVMs("h-b"))
	assert.Equal(t, hostapi.Resources{}, r.allocation("h-a"))
	assert.Equal(t, hostapi.Resources{}, r.allocation("h-b"))
	_, deleted := r.phases(m.ID)
	assert.True(t, deleted)
}

func TestMove_WaitsWhileNoOtherHostFitsAndSaysWhy(t *testing.T) {
	r := newRig(t, host("h-a", 64*gib), host("h-b", 4*gib))
	r.create("web", spec())
	r.pass()
	r.move(orchapi.MoveRequest{})
	r.pass()

	rec := r.record("web")
	require.NotNil(t, rec.Move)
	assert.Equal(t, machines.MoveRequested, rec.Move.Step)
	assert.Contains(t, rec.Move.Reason, "memory")
	assert.Equal(t, machineapi.PhaseRunning, rec.Status.Phase, "the Machine runs on where it is")

	_, err := r.svc.CancelMove(t.Context(), "garam", "web")
	require.NoError(t, err)
	r.pass()
	assert.Nil(t, r.record("web").Move, "a cancel ends a move that reserved nothing")
	ev := r.fleet.of(machines.EventMoveAborted)
	require.Len(t, ev, 1)
	assert.Equal(t, "requested", ev[0].Detail["step"])
	assert.Equal(t, machineapi.PhaseRunning, r.record("web").Status.Phase)
}

func TestMove_WaitsWhileTheOnlyOtherHostRunsNoGateway(t *testing.T) {
	r := newRig(t, host("h-a", 64*gib), ungated("h-b", 64*gib))
	r.create("web", spec())
	r.pass()
	r.move(orchapi.MoveRequest{})
	r.pass()

	rec := r.record("web")
	require.NotNil(t, rec.Move)
	assert.Equal(t, machines.MoveRequested, rec.Move.Step, "no target is reserved")
	assert.Contains(t, rec.Move.Reason, "no host runs an egress gateway: none on h-b")
	assert.Empty(t, r.hosts.Creates("h-b"))

	r.hosts.Gateway("h-b", true)
	r.pass()
	assert.Nil(t, r.record("web").Move, "control: the move ends once the host runs a gateway")
	assert.Equal(t, "h-b", r.record("web").Binding.Host)
}

func TestMove_WaitsToCreateTheMachineOnATargetThatLostItsGateway(t *testing.T) {
	r, m := placedOnA(t)
	busyTarget(r, "h-b")
	r.move(orchapi.MoveRequest{})
	r.pass()
	require.Equal(t, machines.MoveStopped, r.record("web").Move.Step, "the setup: the move waits at the copy to h-b")

	r.hosts.Gateway("h-b", false)
	r.hosts.RefuseImports("h-b", nil)
	r.pass()
	rec := r.record("web")
	require.NotNil(t, rec.Move)
	assert.Equal(t, "the move waits to create the Machine on the target: the host h-b runs no egress gateway (mvm-hostd --machine-gateway), so the Machine cannot be created there", rec.Move.Reason)
	assert.Empty(t, r.hosts.Creates("h-b"), "the target's create, which it refuses 501, is not asked")

	r.hosts.Gateway("h-b", true)
	r.pass()
	r.moved(m)
}

func TestMove_ACancelAfterTheTargetsCreateDeletesItsCopy(t *testing.T) {
	r, m := placedOnA(t)
	r.move(orchapi.MoveRequest{})
	// The leader dies at the commit: the target holds its never-started copy.
	k := &killing{Store: r.store, n: 5}
	old := machines.NewReconciler(machines.ReconcilerConfig{Store: k, Hosts: r.hosts, Clock: r.clock, Reserve: machines.Reserve{CPU: 1, Memory: 2 * gib}, Fleet: r.fleet})
	require.ErrorIs(t, old.Reconcile(t.Context()), errKilled)
	require.Equal(t, machines.MoveCreated, r.record("web").Move.Step)
	require.Equal(t, "created", r.hosts.MicroVMs("h-b")["m-"+m.ID+"-2"].State)
	_, err := r.svc.CancelMove(t.Context(), "garam", "web")
	require.NoError(t, err)
	r.pass()

	assert.Empty(t, r.hosts.MicroVMs("h-b"), "the target's copy is deleted with its volumes")
	assert.Equal(t, "running", r.hosts.MicroVMs("h-a")["m-"+m.ID+"-1"].State)
	assert.Equal(t, machines.Binding{Host: "h-a", Epoch: 1}, *r.record("web").Binding)
}

func TestMove_ANewMoveTakesAnEpochAboveOneWhoseHostDidNotAnswer(t *testing.T) {
	r, m := placedOnA(t)
	r.hosts.RefuseImports("h-b", &hostapi.Error{Status: http.StatusServiceUnavailable, Code: hostapi.CodeBusy, Message: "busy"})
	r.move(orchapi.MoveRequest{})
	r.pass()
	require.Equal(t, uint64(2), r.record("web").Move.Target.Epoch)
	r.hosts.Fail("h-b")
	_, err := r.svc.CancelMove(t.Context(), "garam", "web")
	require.NoError(t, err)
	r.pass()
	require.Nil(t, r.record("web").Move, "aborted with its target away")

	r.hosts.Recover("h-b")
	r.hosts.RefuseImports("h-b", nil)
	r.move(orchapi.MoveRequest{})
	r.pass()
	rec := r.record("web")
	require.Nil(t, rec.Move)
	assert.Equal(t, machines.Binding{Host: "h-b", Epoch: 3}, *rec.Binding, "no epoch the first move took is taken again")
	assert.Equal(t, "running", r.hosts.MicroVMs("h-b")["m-"+m.ID+"-3"].State)
}

func TestMove_RefusesAMoveTheServiceCannotRecord(t *testing.T) {
	r := newRig(t, host("h-a", 64*gib), host("h-b", 32*gib))
	s := spec()
	s.Shape.Region = "kr-seoul"
	r.create("web", s)
	r.pass()
	_, err := r.svc.Move(t.Context(), "operator", "garam", "nope", orchapi.MoveRequest{})
	assert.ErrorIs(t, err, machines.ErrNotFound)
	_, err = r.svc.Move(t.Context(), "operator", "garam", "web", orchapi.MoveRequest{Shape: &orchapi.MoveShape{Region: "us-east"}})
	assert.ErrorIs(t, err, machineapi.ErrInvalid, "a region the Machine's shape does not allow")
	_, err = r.svc.CancelMove(t.Context(), "garam", "web")
	assert.ErrorIs(t, err, machines.ErrNoMove)

	r.hosts.RefuseImports("h-b", &hostapi.Error{Status: http.StatusServiceUnavailable, Code: hostapi.CodeBusy, Message: "busy"})
	first := r.move(orchapi.MoveRequest{})
	again := r.move(orchapi.MoveRequest{})
	assert.Equal(t, first.Move, again.Move, "a repeat answers the move in progress")
	_, err = r.svc.Move(t.Context(), "operator", "garam", "web", orchapi.MoveRequest{Shape: &orchapi.MoveShape{Labels: map[string]string{"gpu": "yes"}}})
	assert.ErrorIs(t, err, machines.ErrMoving, "another move while one is in progress")

	unplaced := newRig(t)
	unplaced.create("web", spec())
	_, err = unplaced.svc.Move(t.Context(), "operator", "garam", "web", orchapi.MoveRequest{})
	assert.ErrorIs(t, err, machines.ErrNotPlaced)
}

func TestMove_RefusesACancelPastTheCommit(t *testing.T) {
	r, _ := placedOnA(t)
	source := r.record("web").PrivateAddress
	require.True(t, source.IsValid(), "the setup: the source reported the Machine's address")
	r.move(orchapi.MoveRequest{})
	gate := &fakeRoutes{}
	r.rec = machines.NewReconciler(machines.ReconcilerConfig{
		Store: r.store, Hosts: r.hosts, Clock: r.clock, Reserve: machines.Reserve{CPU: 1, Memory: 2 * gib}, Fleet: r.fleet,
		Routes: gate,
	})
	r.pass()
	rec := r.record("web")
	require.NotNil(t, rec.Move)
	assert.Equal(t, machines.MoveStarted, rec.Move.Step, "the move waits for the routes")
	assert.Equal(t, "a proxy may still route the Machine to h-a", rec.Move.Reason)
	assert.Len(t, r.hosts.MicroVMs("h-a"), 1, "the source's copy stays until the routes are delivered")
	assert.True(t, rec.PrivateAddress.IsValid())
	assert.NotEqual(t, source, rec.PrivateAddress, "the commit routes the Machine to the address the target gave it")
	require.NotNil(t, rec.Move.Routed)
	committed := rec.Move.Routed.Rev

	r.pass()
	assert.Len(t, r.hosts.MicroVMs("h-a"), 1, "a pass more leaves it")
	assert.Empty(t, r.fleet.of(machines.EventOlderEpoch), "the source's copy is the move's, not an older epoch")
	assert.Empty(t, r.fleet.of(machines.EventAllocationDrift), "the source's capacity is held until the clean up")
	_, err := r.svc.CancelMove(t.Context(), "garam", "web")
	assert.ErrorIs(t, err, machines.ErrMoving)
	gate.mu.Lock()
	gate.done = true
	asked := append([]machines.Unrouted(nil), gate.asked...)
	gate.mu.Unlock()
	require.NotEmpty(t, asked)
	for _, a := range asked {
		assert.Equal(t, committed, a.Rev, "every pass waits on the one revision the clean up recorded")
	}
	r.pass()
	assert.Nil(t, r.record("web").Move)
	assert.Empty(t, r.hosts.MicroVMs("h-a"), "deleted once every proxy has loaded a table that routes the Machine to the target")
}

func TestMove_TheCommitRoutesTheMachineToTheTargetInTheWriteThatRebindsIt(t *testing.T) {
	r, _ := placedOnA(t)
	source := r.record("web").PrivateAddress
	r.move(orchapi.MoveRequest{})
	r.rec = machines.NewReconciler(machines.ReconcilerConfig{
		Store: r.store, Hosts: r.hosts, Clock: r.clock, Reserve: machines.Reserve{CPU: 1, Memory: 2 * gib}, Fleet: r.fleet,
		Routes: &fakeRoutes{},
	})
	now, err := r.kv.Get(t.Context(), machinesetcd.MachinePrefix, clientv3.WithPrefix(), clientv3.WithCountOnly())
	require.NoError(t, err)
	watch := r.kv.Watch(t.Context(), machinesetcd.MachinePrefix, clientv3.WithPrefix(), clientv3.WithRev(now.Header.Revision+1))
	r.pass()
	require.Equal(t, "h-b", r.record("web").Binding.Host, "the setup: the pass committed the move")
	rebound, commit := false, int64(0)
	for !rebound {
		var resp clientv3.WatchResponse
		select {
		case resp = <-watch:
		case <-time.After(10 * time.Second):
			t.Fatal("no write of the Machine bound to the target was seen")
		}
		require.NoError(t, resp.Err())
		for _, ev := range resp.Events {
			var rec machines.Record
			require.NoError(t, json.Unmarshal(ev.Kv.Value, &rec))
			if rec.Binding != nil && rec.Binding.Host == "h-b" {
				assert.NotEqual(t, source, rec.PrivateAddress, "the first write bound to the target no longer names the source's address")
				assert.Equal(t, rec.Move.TargetAddress, rec.PrivateAddress, "but the target's")
				assert.True(t, rec.PrivateAddress.IsValid())
				rebound, commit = true, ev.Kv.ModRevision
				break
			}
		}
	}
	routed := r.record("web").Move.Routed
	require.NotNil(t, routed, "the clean up recorded what it waits on")
	assert.GreaterOrEqual(t, routed.Rev, commit, "a revision at or after the commit, whose tables no longer route the Machine to the source")
}

func TestMove_RoutesTheMachineToTheAddressTheTargetGivesItAtItsStart(t *testing.T) {
	r, _ := placedOnA(t)
	source := r.record("web").PrivateAddress
	r.hosts.AddressAtStart = true
	r.move(orchapi.MoveRequest{})
	r.rec = machines.NewReconciler(machines.ReconcilerConfig{
		Store: r.store, Hosts: r.hosts, Clock: r.clock, Reserve: machines.Reserve{CPU: 1, Memory: 2 * gib}, Fleet: r.fleet,
		Routes: &fakeRoutes{},
	})
	r.pass()
	rec := r.record("web")
	require.NotNil(t, rec.Move)
	require.Equal(t, machines.MoveStarted, rec.Move.Step, "the setup: the target started the Machine")
	assert.False(t, rec.Move.TargetAddress.IsValid(), "the setup: the target gave no address before the start")
	assert.True(t, rec.PrivateAddress.IsValid(), "the address the target reports at the start")
	assert.NotEqual(t, source, rec.PrivateAddress)
}

func TestMove_NarrowsTheTargetByTheShapeAsked(t *testing.T) {
	c := host("h-c", 16*gib)
	c.Labels = map[string]string{"disk": "nvme"}
	r := newRig(t, host("h-a", 64*gib), host("h-b", 32*gib), c)
	r.create("web", spec())
	r.pass()
	r.move(orchapi.MoveRequest{Shape: &orchapi.MoveShape{Labels: map[string]string{"disk": "nvme"}}})
	r.pass()
	assert.Equal(t, "h-c", r.record("web").Binding.Host, "the only host with the label, although h-b has more memory")
}

func TestDrain_MovesOneMachineAtATimeFromAHost(t *testing.T) {
	r := newRig(t, host("h-a", 64*gib), host("h-b", 16*gib))
	r.create("one", spec())
	r.create("two", spec())
	r.pass()
	require.Equal(t, "h-a", r.record("one").Binding.Host)
	require.Equal(t, "h-a", r.record("two").Binding.Host)
	r.hosts.RefuseImports("h-b", &hostapi.Error{Status: http.StatusServiceUnavailable, Code: hostapi.CodeBusy, Message: "busy"})
	r.hosts.Drain("h-a", true)
	r.pass()
	r.pass()
	require.NotNil(t, r.record("one").Move, "the first by name moves")
	assert.Equal(t, orchapi.ByDrain, r.record("one").Move.By)
	assert.Nil(t, r.record("two").Move, "the next waits for it, although h-b has room for both")

	r.hosts.RefuseImports("h-b", nil)
	r.pass()
	assert.Equal(t, "h-b", r.record("one").Binding.Host)
	r.pass()
	assert.Equal(t, "h-b", r.record("two").Binding.Host, "then the next")
	assert.Empty(t, r.fleet.of(machines.EventDrainHeld))
}

func TestDrain_HoldsAtAMachineThatFitsOnNoOtherHost(t *testing.T) {
	r := newRig(t, host("h-a", 64*gib), host("h-b", 4*gib))
	r.create("one", spec())
	r.pass()
	r.hosts.Drain("h-a", true)
	r.pass()
	assert.Nil(t, r.record("one").Move, "it stays")
	assert.Equal(t, "h-a", r.record("one").Binding.Host)
	held := r.fleet.of(machines.EventDrainHeld)
	require.Len(t, held, 1)
	assert.Equal(t, "h-a", held[0].Detail["host"])
	assert.Equal(t, "no host has 4.0 GiB of memory free; the most free is 2.0 GiB", held[0].Detail["reason"])
	r.pass()
	assert.Len(t, r.fleet.of(machines.EventDrainHeld), 1, "one event while the reason is the same")

	r.hosts.Drain("h-a", false)
	r.pass()
	r.hosts.Drain("h-a", true)
	r.pass()
	assert.Len(t, r.fleet.of(machines.EventDrainHeld), 2, "a drain again holds afresh, with its event")
}

func TestDrain_HoldsAtMostTwoMovesInTheFleet(t *testing.T) {
	// Every Machine is on its own host; a fourth, h-d, too small to be placed on first, is where
	// they go.
	r := newRig(t, host("h-a", 64*gib), host("h-b", 64*gib), host("h-c", 64*gib), host("h-d", 20*gib))
	for _, n := range []string{"one", "two", "three"} {
		r.create(n, spec())
		r.pass()
	}
	hosts := map[string]bool{}
	for _, n := range []string{"one", "two", "three"} {
		hosts[r.record(n).Binding.Host] = true
	}
	require.Len(t, hosts, 3, "one Machine per host")
	r.hosts.RefuseImports("h-d", &hostapi.Error{Status: http.StatusServiceUnavailable, Code: hostapi.CodeBusy, Message: "busy"})
	for _, h := range []string{"h-a", "h-b", "h-c"} {
		r.hosts.Drain(h, true)
	}
	r.pass()
	r.pass()
	moving := 0
	for _, n := range []string{"one", "two", "three"} {
		if r.record(n).Move != nil {
			moving++
		}
	}
	assert.Equal(t, 2, moving, "two moves in the fleet, and the third host's waits")
}

func TestMove_AbortsWhenTheSourceRunsAgainAfterItsStop(t *testing.T) {
	r, m := placedOnA(t)
	r.hosts.RefuseImports("h-b", &hostapi.Error{Status: http.StatusServiceUnavailable, Code: hostapi.CodeBusy, Message: "busy"})
	r.move(orchapi.MoveRequest{})
	r.pass()
	require.Equal(t, machines.MoveStopped, r.record("web").Move.Step)
	r.pass()
	require.NotNil(t, r.record("web").Move, "control: a stopped source keeps the move waiting at its copy")
	// The source's host reboots, and restartOnBoot starts the Machine there.
	r.hosts.Exit("h-a", "m-"+m.ID+"-1", "running")
	r.hosts.RefuseImports("h-b", nil)
	r.hosts.Stale("h-a", true)
	r.pass()
	require.NotNil(t, r.record("web").Move, "a repeated answer is no evidence the source runs")
	r.hosts.Stale("h-a", false)
	r.pass()

	rec := r.record("web")
	assert.Nil(t, rec.Move)
	assert.Equal(t, machines.Binding{Host: "h-a", Epoch: 1}, *rec.Binding, "the Machine stays where it runs")
	assert.Empty(t, r.hosts.MicroVMs("h-b"))
	assert.Equal(t, hostapi.Resources{}, r.allocation("h-b"))
	ev := r.fleet.of(machines.EventMoveAborted)
	require.Len(t, ev, 1)
	assert.Equal(t, machines.ReasonSourceRanAgain, ev[0].Detail["reason"])
}

// busyTarget refuses every import of the host, so a move waits at its copy.
func busyTarget(r *rig, host string) {
	r.hosts.RefuseImports(host, &hostapi.Error{Status: http.StatusServiceUnavailable, Code: hostapi.CodeBusy, Message: "busy"})
}

func TestMove_RunsNoMoveAnEarlierPassStillRanWhileThisPassRead(t *testing.T) {
	r, m := placedOnA(t)
	busyTarget(r, "h-b")
	r.move(orchapi.MoveRequest{})
	r.rec = machines.NewReconciler(machines.ReconcilerConfig{Store: r.store, Hosts: r.hosts, Clock: r.clock, Reserve: machines.Reserve{CPU: 1, Memory: 2 * gib}, Fleet: r.fleet, Interval: 50 * time.Millisecond})
	// The source's stop outlasts the pass that sent it.
	release := r.hosts.Hang("h-a")
	r.pass()
	require.Equal(t, machines.MoveReserved, r.record("web").Move.Step)
	require.Equal(t, "running", r.hosts.MicroVMs("h-a")["m-"+m.ID+"-1"].State, "control: the stop has not returned")

	// The next pass lists the source running; the stop returns and the earlier pass writes it
	// stopped, and then that the copy waits, before this pass reads the records.
	var once sync.Once
	r.hosts.AfterList = func() {
		once.Do(func() {
			release()
			require.Eventually(t, func() bool {
				mv := r.record("web").Move
				return mv != nil && mv.Step == machines.MoveStopped && strings.Contains(mv.Reason, "copy")
			}, 5*time.Second, 10*time.Millisecond)
		})
	}
	r.pass()
	r.hosts.AfterList = nil

	rec := r.record("web")
	require.NotNil(t, rec.Move, "the stale listing aborted nothing")
	assert.Empty(t, r.fleet.of(machines.EventMoveAborted))
	assert.Equal(t, "stopped", r.hosts.MicroVMs("h-a")["m-"+m.ID+"-1"].State, "the source was not started again")
	r.hosts.RefuseImports("h-b", nil)
	r.pass()
	// The pass waits for its move only an interval, and the move goes on after it.
	require.Eventually(t, func() bool { return r.record("web").Move == nil }, 5*time.Second, 10*time.Millisecond)
	r.moved(m)
}

func TestMove_AnAbortWritesItsDecisionBeforeAnyHostCallAndANewLeaderEndsIt(t *testing.T) {
	r, m := placedOnA(t)
	r.move(orchapi.MoveRequest{})
	old := func(n int) *machines.Reconciler {
		return machines.NewReconciler(machines.ReconcilerConfig{Store: &killing{Store: r.store, n: n}, Hosts: r.hosts, Clock: r.clock, Reserve: machines.Reserve{CPU: 1, Memory: 2 * gib}, Fleet: r.fleet})
	}
	// The leader dies at the commit, leaving the target's never-started copy.
	require.ErrorIs(t, old(5).Reconcile(t.Context()), errKilled)
	require.Equal(t, machines.MoveCreated, r.record("web").Move.Step)
	_, err := r.svc.CancelMove(t.Context(), "garam", "web")
	require.NoError(t, err)

	// A leader whose decision's write fails makes no host call.
	require.ErrorIs(t, old(0).Reconcile(t.Context()), errKilled)
	assert.Equal(t, "created", r.hosts.MicroVMs("h-b")["m-"+m.ID+"-2"].State, "the target's copy is kept")
	assert.Equal(t, "stopped", r.hosts.MicroVMs("h-a")["m-"+m.ID+"-1"].State, "the source is not started")
	assert.Empty(t, r.record("web").Move.Abort)

	// One that writes it and dies before the end leaves the decision for the next.
	require.ErrorIs(t, old(1).Reconcile(t.Context()), errKilled)
	assert.Equal(t, "the operator cancelled the move", r.record("web").Move.Abort)
	assert.Empty(t, r.hosts.MicroVMs("h-b"))
	r.pass()
	rec := r.record("web")
	assert.Nil(t, rec.Move)
	assert.Equal(t, machines.Binding{Host: "h-a", Epoch: 1}, *rec.Binding)
	assert.Equal(t, "running", r.hosts.MicroVMs("h-a")["m-"+m.ID+"-1"].State)
	assert.Equal(t, hostapi.Resources{}, r.allocation("h-b"))
	assert.Len(t, r.fleet.of(machines.EventMoveAborted), 1)
}

func TestDrain_MovesAMachineItsSourceNeverMadeWithNewVolumes(t *testing.T) {
	r := newRig(t, host("h-a", 64*gib), host("h-b", 32*gib))
	r.hosts.Refuse("h-a", &hostapi.Error{Status: http.StatusUnprocessableEntity, Message: "image: not found"})
	m := r.create("web", spec())
	r.pass()
	require.Equal(t, machineapi.PhaseFailed, r.record("web").Status.Phase)
	require.Empty(t, r.hosts.MicroVMs("h-a"), "control: the source holds no microVM")
	r.hosts.Drain("h-a", true)
	r.pass()

	rec := r.record("web")
	assert.Nil(t, rec.Move, "the move did not wait for a copy of nothing")
	assert.Equal(t, machines.Binding{Host: "h-b", Epoch: 2}, *rec.Binding)
	assert.Equal(t, "running", r.hosts.MicroVMs("h-b")["m-"+m.ID+"-2"].State)
	creates := r.hosts.Creates("h-b")
	require.Len(t, creates, 1)
	assert.False(t, creates[0].Disks[0].Imported, "the volume is made new")
	exports, _ := r.hosts.Transfers("h-a")
	assert.Zero(t, exports)
}

func TestMove_AnAbortWhoseSourceDoesNotAnswerShowsTheMachineUnknown(t *testing.T) {
	r, _ := placedOnA(t)
	busyTarget(r, "h-b")
	r.move(orchapi.MoveRequest{})
	r.pass()
	r.hosts.Fail("h-a")
	_, err := r.svc.CancelMove(t.Context(), "garam", "web")
	require.NoError(t, err)
	r.pass()

	rec := r.record("web")
	assert.Nil(t, rec.Move)
	assert.Equal(t, machineapi.PhaseUnknown, rec.Status.Phase)
	assert.Equal(t, machines.ReasonNotAnswering, rec.Status.Reason)
}

func TestMove_AbortsAMoveWhoseTargetStaysSilent(t *testing.T) {
	r, m := placedOnA(t)
	busyTarget(r, "h-b")
	r.move(orchapi.MoveRequest{})
	r.pass()
	r.hosts.Fail("h-b")
	r.pass()
	mv := r.record("web").Move
	require.NotNil(t, mv)
	assert.False(t, mv.TargetSilent.IsZero())
	r.hosts.Recover("h-b")
	r.pass()
	assert.True(t, r.record("web").Move.TargetSilent.IsZero(), "a target that answers again starts the bound afresh")

	r.hosts.Fail("h-b")
	r.pass()
	r.clock.Advance(9 * time.Minute)
	r.pass()
	require.NotNil(t, r.record("web").Move, "the move waits within the bound")
	r.clock.Advance(2 * time.Minute)
	r.pass()

	rec := r.record("web")
	assert.Nil(t, rec.Move)
	assert.Equal(t, "running", r.hosts.MicroVMs("h-a")["m-"+m.ID+"-1"].State, "the source runs again")
	assert.Equal(t, hostapi.Resources{}, r.allocation("h-b"))
	ev := r.fleet.of(machines.EventMoveAborted)
	require.Len(t, ev, 1)
	assert.Equal(t, "the target h-b did not answer for 10m0s", ev[0].Detail["reason"])
}
