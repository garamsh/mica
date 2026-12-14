package etcd

import (
	"context"
	"fmt"
	"strconv"

	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/garamsh/mvmd/orch/internal/machines"
)

// The prefixes of the use events and of the cursors of the hosts' egress records.
const (
	UseEventPrefix     = "/naru/orch/machine-use-events/"
	UseFloorPrefix     = "/naru/orch/machine-use-event-floors/"
	EgressCursorPrefix = "/naru/orch/egress-record-cursors/"
	maxUseEvents       = 20000
)

func useEventsOf(caller string) string   { return UseEventPrefix + caller + "/" }
func useFloorKey(caller string) string   { return UseFloorPrefix + caller }
func egressCursorKey(host string) string { return EgressCursorPrefix + host }

// EgressCursor returns the sequence of the last record of the host's egress gateway that was
// appended, 0 when none.
func (s *Store) EgressCursor(ctx context.Context, host string) (int64, error) {
	resp, err := s.kv.Get(ctx, egressCursorKey(host))
	if err != nil || len(resp.Kvs) == 0 {
		return 0, err
	}
	return strconv.ParseInt(string(resp.Kvs[0].Value), 10, 64)
}

// AppendUse appends the use events to their callers' logs, each in the log of its own bound, and
// moves the host's cursor from one to the other in the same transaction, while the cursor is still
// from; ErrRaced otherwise. A call appends at most MaxUseBatch events, below etcd's 128 operations.
func (s *Store) AppendUse(ctx context.Context, host string, from, to int64, evs []machines.CallerEvent) error {
	if len(evs) > machines.MaxUseBatch {
		return fmt.Errorf("append %d use events at once: at most %d", len(evs), machines.MaxUseBatch)
	}
	key := egressCursorKey(host)
	cond := clientv3.Compare(clientv3.CreateRevision(key), "=", 0)
	if from != 0 {
		cond = clientv3.Compare(clientv3.Value(key), "=", strconv.FormatInt(from, 10))
	}
	ops := make([]clientv3.Op, 0, len(evs)+1)
	callers := map[string]bool{}
	for _, e := range evs {
		callers[e.Caller] = true
		ops = append(ops, clientv3.OpPut(fmt.Sprintf("%s%020d-%s-%012d", useEventsOf(e.Caller), e.Event.Time.UnixNano(), host, e.Seq), encode(e.Event)))
	}
	ops = append(ops, clientv3.OpPut(key, strconv.FormatInt(to, 10)))
	resp, err := s.kv.Txn(ctx).If(cond).Then(ops...).Commit()
	if err != nil {
		return err
	}
	if !resp.Succeeded {
		return machines.ErrRaced
	}
	for c := range callers {
		s.trimLog(ctx, useEventsOf(c), useFloorKey(c), s.keepUse)
	}
	return nil
}
