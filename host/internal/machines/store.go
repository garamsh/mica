package machines

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"github.com/garamsh/mvmd/lib/atomicfile"
	"github.com/garamsh/mvmd/lib/machineapi"
)

// New returns the Machine API of the host over the records o.File holds, or none when it is absent.
func New(o Options) (*Server, error) {
	if o.Interval == 0 {
		o.Interval = 10 * time.Second
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	s := &Server{o: o, wake: make(chan struct{}, 1)}
	b, err := os.ReadFile(o.File)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		b = []byte("{}")
	case err != nil:
		return nil, fmt.Errorf("read the Machine records: %w", err)
	}
	if s.rec, err = decodeRecords(b); err != nil {
		return nil, fmt.Errorf("the Machine records %s: %w", o.File, err)
	}
	s.saved = b
	return s, nil
}

func decodeRecords(b []byte) (*records, error) {
	r := &records{}
	if err := json.Unmarshal(b, r); err != nil {
		return nil, err
	}
	if r.Machines == nil {
		r.Machines = map[string]*machine{}
	}
	if r.Snapshots == nil {
		r.Snapshots = map[string]*snapshot{}
	}
	if r.Aliases == nil {
		r.Aliases = map[string]*alias{}
	}
	if r.Secrets == nil {
		r.Secrets = map[string]*secret{}
	}
	if r.Logs == nil {
		r.Logs = map[string]*eventLog{}
	}
	return r, nil
}

// save writes the records whole, mode 0600, and wakes the reconciler. A write that fails leaves the
// records as last written, in memory as on disk, and the change is answered as the failure. It is
// called with s.mu held.
func (s *Server) save() error {
	b, err := json.Marshal(s.rec)
	if err == nil {
		err = atomicfile.Write(s.o.File, b, 0o600)
	}
	if err != nil {
		if r, derr := decodeRecords(s.saved); derr == nil {
			s.rec = r
		}
		return fmt.Errorf("write the Machine records: %w", err)
	}
	s.saved = b
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return nil
}

// emit appends the Machine's status to its caller's log and trims the log to what it keeps. It is
// called with s.mu held, before save.
func (s *Server) emit(typ machineapi.EventType, m *machine) {
	s.emitEvent(m.Caller, machineapi.Event{Type: typ, Machine: m.Name, ID: m.ID, Status: m.Status, Time: s.o.Now().UTC()})
}

// isUse reports whether the event counts or refuses a secret, which the log bounds apart from the
// rest.
func isUse(t machineapi.EventType) bool {
	switch t {
	case machineapi.EventSecretUse, machineapi.EventSealFailure, machineapi.EventLLMUsage, machineapi.EventLLMLimit:
		return true
	}
	return false
}

// emitEvent appends ev to the caller's log and trims it. It is called with s.mu held, before save.
func (s *Server) emitEvent(caller string, ev machineapi.Event) {
	s.appendEvent(caller, ev)
	s.trimLog(caller, ev.Time)
}

// appendEvent appends ev to the caller's log without trimming it.
func (s *Server) appendEvent(caller string, ev machineapi.Event) {
	l := s.rec.Logs[caller]
	if l == nil {
		l = &eventLog{}
		s.rec.Logs[caller] = l
	}
	l.Seq++
	l.Events = append(l.Events, logged{Seq: l.Seq, Event: ev})
}

// trimLog drops the caller's oldest use events beyond useLogSize, its oldest other events beyond
// logSize, and each older than logAge at now. The log's floor rises to the sequence of the newest
// event dropped.
func (s *Server) trimLog(caller string, now time.Time) {
	l := s.rec.Logs[caller]
	var use, other int
	for _, e := range l.Events {
		if isUse(e.Event.Type) {
			use++
		} else {
			other++
		}
	}
	kept := l.Events[:0:0]
	for _, e := range l.Events {
		over, limit := &other, logSize
		if isUse(e.Event.Type) {
			over, limit = &use, useLogSize
		}
		if *over > limit || now.Sub(e.Event.Time) > logAge {
			*over--
			l.Floor = max(l.Floor, e.Seq)
			continue
		}
		kept = append(kept, e)
	}
	l.Events = kept
}
