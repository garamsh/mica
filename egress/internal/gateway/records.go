package gateway

import (
	"crypto/rand"
	"encoding/hex"
	"slices"
	"sync"
	"time"

	"github.com/garamsh/mvmd/lib/egressapi"
)

const (
	// maxRecords bounds the records the gateway holds for its host to read: past it the oldest are
	// forgotten, so a host that does not read cannot grow the gateway.
	maxRecords = 50000
	// maxRecordsAnswer bounds the records one read answers.
	maxRecordsAnswer = 1000
)

// records holds, in memory, the numbered counts the host reads and then forgets (ADR 0104 item 10).
// A restart of the gateway starts them again under a new epoch.
type records struct {
	mu    sync.Mutex
	epoch string
	seq   int64
	held  []egressapi.Record
	// uses counts the values put in, by minute, until the minute ends; lacked holds the secrets
	// whose seal failed to open that were recorded, until they open or no workspace binds them.
	uses   map[useKey]*egressapi.SecretUse
	lacked map[sealKey]string
}

type useKey struct {
	use
	host   string
	minute time.Time
}

type sealKey struct {
	use
}

func newRecords() *records {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return &records{epoch: hex.EncodeToString(b[:]), uses: map[useKey]*egressapi.SecretUse{}, lacked: map[sealKey]string{}}
}

// add numbers r and holds it.
func (r *records) add(rec egressapi.Record) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.addLocked(rec)
}

func (r *records) addLocked(rec egressapi.Record) {
	r.seq++
	rec.Seq = r.seq
	r.held = append(r.held, rec)
	if over := len(r.held) - maxRecords; over > 0 {
		r.held = slices.Clone(r.held[over:])
	}
}

// use counts one value of secret put in at now for workspace's request to host.
func (r *records) use(u use, host string, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	k := useKey{u, host, now.Truncate(time.Minute)}
	c := r.uses[k]
	if c == nil {
		c = &egressapi.SecretUse{Workspace: u.workspace, Secret: u.secret, Host: host, Minute: k.minute}
		r.uses[k] = c
	}
	c.Count++
}

// close moves the counts of every minute that ended by now, and the LLM counts given, into the
// records, ordered by minute, workspace and secret.
func (r *records) close(now time.Time, llm []egressapi.LLMUsage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	current := now.Truncate(time.Minute)
	var ended []egressapi.SecretUse
	for k, c := range r.uses {
		if k.minute.Before(current) {
			ended = append(ended, *c)
			delete(r.uses, k)
		}
	}
	slices.SortFunc(ended, func(a, b egressapi.SecretUse) int {
		if c := a.Minute.Compare(b.Minute); c != 0 {
			return c
		}
		for _, c := range [][2]string{{a.Workspace, b.Workspace}, {a.Secret.String(), b.Secret.String()}, {a.Host, b.Host}} {
			if c[0] != c[1] {
				if c[0] < c[1] {
					return -1
				}
				return 1
			}
		}
		return 0
	})
	for i := range ended {
		r.addLocked(egressapi.Record{SecretUse: &ended[i]})
	}
	for i := range llm {
		r.addLocked(egressapi.Record{LLMUsage: &llm[i]})
	}
}

// seals records, once each, the secrets of the table that the gateway lacks, and forgets those
// that no longer lack: a secret that fails again later is recorded again.
func (r *records) seals(now time.Time, lacking map[sealKey]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k := range r.lacked {
		if _, ok := lacking[k]; !ok {
			delete(r.lacked, k)
		}
	}
	keys := make([]sealKey, 0, len(lacking))
	for k := range lacking {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b sealKey) int {
		if c := compare(a.workspace, b.workspace); c != 0 {
			return c
		}
		return compare(a.secret.String(), b.secret.String())
	})
	for _, k := range keys {
		if r.lacked[k] == lacking[k] {
			continue
		}
		r.lacked[k] = lacking[k]
		r.addLocked(egressapi.Record{SealFailure: &egressapi.SealFailure{Workspace: k.workspace, Secret: k.secret, Reason: lacking[k], At: now.UTC()}})
	}
}

func compare(a, b string) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

// after returns the records after seq of epoch, at most maxRecordsAnswer, and every record held
// for an epoch that is not this one's.
func (r *records) after(epoch string, seq int64) egressapi.Records {
	r.mu.Lock()
	defer r.mu.Unlock()
	if epoch != r.epoch {
		seq = 0
	}
	i, _ := slices.BinarySearchFunc(r.held, seq, func(rec egressapi.Record, s int64) int { return int(rec.Seq - s) })
	if i < len(r.held) && r.held[i].Seq == seq {
		i++
	}
	out := slices.Clone(r.held[i:min(i+maxRecordsAnswer, len(r.held))])
	return egressapi.Records{Epoch: r.epoch, Records: out}
}

// forget drops the records up to and including seq of epoch.
func (r *records) forget(epoch string, seq int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if epoch != r.epoch {
		return
	}
	i, _ := slices.BinarySearchFunc(r.held, seq, func(rec egressapi.Record, s int64) int { return int(rec.Seq - s) })
	if i < len(r.held) && r.held[i].Seq == seq {
		i++
	}
	r.held = slices.Clone(r.held[i:])
}
