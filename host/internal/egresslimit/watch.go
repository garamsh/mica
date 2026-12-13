package egresslimit

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"time"

	"github.com/garamsh/mvmd/host/internal/network"
)

// Counter reads each Machine's tries from the host's table: the packets it sent to a mail port, and
// the new connections past its count, that were dropped (ADR 0107 item 2).
type Counter interface {
	Tries(ctx context.Context) (map[netip.Addr]network.Tries, error)
}

// Stopper stops a microVM through mvmd.
type Stopper interface {
	StopMachine(ctx context.Context, id string, grace time.Duration) error
}

// StopGrace is how long the guest of a Machine stopped for its egress has to stop before it is ended.
const StopGrace = 10 * time.Second

// Watch stops a Machine whose tries in the last Window are more than the host's most of a kind, and
// keeps the stop in Stops before it stops it (ADR 0107 item 3).
type Watch struct {
	Tries    Counter
	Machines func(ctx context.Context) ([]Machine, error)
	Runtime  Stopper
	Stops    *Stops
	// Window is how far back tries count; MailTries and ConnectionTries are the most of each kind a
	// Machine may make in it.
	Window                     time.Duration
	MailTries, ConnectionTries uint64
	Interval                   time.Duration
	Now                        func() time.Time
	Log                        *slog.Logger

	last map[netip.Addr]network.Tries
	seen map[netip.Addr][]sample
}

// sample is the tries a pass found a Machine made since the pass before, and the microVM that held
// the address then.
type sample struct {
	at      time.Time
	microVM string
	tries   network.Tries
}

// Once reads the tries, adds what each Machine made since the last pass to its window, and stops each
// Machine past a most. A count lower than the last, as after the table was replaced, counts from zero.
// Tries count toward the microVM that held the address when they were read: an address a new microVM
// took starts its window empty, so a Machine is never stopped for the tries of one deleted before it.
func (w *Watch) Once(ctx context.Context) error {
	now := w.Now()
	cur, err := w.Tries.Tries(ctx)
	if err != nil {
		return fmt.Errorf("read the tries: %w", err)
	}
	if w.seen == nil {
		w.seen = map[netip.Addr][]sample{}
	}
	fresh := map[netip.Addr]network.Tries{}
	for a, t := range cur {
		if d := since(t, w.last[a]); d != (network.Tries{}) {
			fresh[a] = d
		}
	}
	var byAddr map[netip.Addr]Machine
	if len(fresh) > 0 || len(w.seen) > 0 {
		// The last count stays until the Machines are read, so tries a failed read missed are counted
		// on the next pass.
		if byAddr, err = w.machines(ctx); err != nil {
			return err
		}
	}
	w.last = cur
	for a, d := range fresh {
		m, ok := byAddr[a]
		if !ok {
			// No Machine holds the address now: the tries were another's, which is gone.
			continue
		}
		if ss := w.seen[a]; len(ss) > 0 && ss[0].microVM != m.MicroVM {
			delete(w.seen, a)
		}
		w.seen[a] = append(w.seen[a], sample{at: now, microVM: m.MicroVM, tries: d})
	}
	for a, ss := range w.seen {
		for len(ss) > 0 && now.Sub(ss[0].at) >= w.Window {
			ss = ss[1:]
		}
		m, ok := byAddr[a]
		if len(ss) == 0 || !ok || ss[0].microVM != m.MicroVM {
			// The window is empty, or the microVM that made the tries no longer holds the address.
			delete(w.seen, a)
			continue
		}
		w.seen[a] = ss
		kind, why := w.past(ss)
		if why == "" {
			continue
		}
		if err := w.stop(ctx, m, Stop{Reason: ReasonEgressLimit, Detail: why, At: now.UTC()}, kind); err != nil {
			w.Log.Error("cannot stop a Machine over its egress tries", "microvm", m.MicroVM, "err", err.Error())
			continue
		}
		delete(w.seen, a)
	}
	return nil
}

// machines reads the Machines of the host by their addresses.
func (w *Watch) machines(ctx context.Context) (map[netip.Addr]Machine, error) {
	ms, err := w.Machines(ctx)
	if err != nil {
		return nil, fmt.Errorf("list the Machines: %w", err)
	}
	byAddr := make(map[netip.Addr]Machine, len(ms))
	for _, m := range ms {
		byAddr[m.Address] = m
	}
	return byAddr, nil
}

// past names the kind of tries ss holds more of than the host's most, and says so in words; both are
// empty when ss is within both.
func (w *Watch) past(ss []sample) (kind, why string) {
	var sum network.Tries
	for _, s := range ss {
		sum.Mail += s.tries.Mail
		sum.Connections += s.tries.Connections
	}
	switch {
	case sum.Mail > w.MailTries:
		return "mail", fmt.Sprintf("the Machine sent %d packets to a mail port in %s, more than the host's %d", sum.Mail, w.Window, w.MailTries)
	case sum.Connections > w.ConnectionTries:
		return "connections", fmt.Sprintf("the Machine tried %d new connections past its number in %s, more than the host's %d", sum.Connections, w.Window, w.ConnectionTries)
	}
	return "", ""
}

// stop keeps the stop of m, then stops its microVM, and records both on the journal.
func (w *Watch) stop(ctx context.Context, m Machine, st Stop, kind string) error {
	if err := w.Stops.Put(m.MicroVM, st); err != nil {
		return err
	}
	if err := w.Runtime.StopMachine(ctx, m.MicroVM, StopGrace); err != nil {
		return err
	}
	w.Log.Warn("egress limit stop", "microvm", m.MicroVM, "caller", m.Owner.Caller, "machine", m.Owner.Machine,
		"address", m.Address.String(), "reason", st.Reason, "tries", kind, "detail", st.Detail)
	return nil
}

// since is what t counted past last, each field from zero where it is lower than last's.
func since(t, last network.Tries) network.Tries {
	d := func(cur, prev uint64) uint64 {
		if cur < prev {
			return cur
		}
		return cur - prev
	}
	return network.Tries{Mail: d(t.Mail, last.Mail), Connections: d(t.Connections, last.Connections)}
}

// Run makes a pass every Interval until ctx ends; a failed pass is logged and the next one tries again.
func (w *Watch) Run(ctx context.Context) {
	t := time.NewTicker(w.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := w.Once(ctx); err != nil && ctx.Err() == nil {
				w.Log.Error("cannot watch the Machines' egress tries", "err", err.Error())
			}
		}
	}
}
