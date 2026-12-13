package egresslimit

import (
	"context"
	"log/slog"
	"net/netip"
	"strconv"
	"sync"
	"time"
)

// Flow is a finished connection as conntrack reports it at its end: its protocol, the addresses and
// ports of its first packet, the bytes each way, and when it began and ended.
type Flow struct {
	Protocol                 uint8
	Source, Destination      netip.Addr
	SourcePort, DestPort     uint16
	BytesSent, BytesReceived uint64
	Start, Stop              time.Time
}

// FlowSource delivers each finished connection until ctx ends or it fails.
type FlowSource interface {
	Flows(ctx context.Context, each func(Flow)) error
}

// Record writes one line on the journal for each finished connection a Machine began: whose, where to
// and how much, and nothing it carried (ADR 0107 item 1).
type Record struct {
	Flows FlowSource
	// Machines lists the Machines of the host, read again for a flow at most every refreshEvery; an
	// address keeps the Machine last read for it, so a flow that ends after its microVM is gone still
	// names it, and one a new microVM took names the new one from the next read.
	Machines func(ctx context.Context) ([]Machine, error)
	// Gateway is the egress gateway's address and port, which a connection through the gateway reaches.
	Gateway netip.AddrPort
	Log     *slog.Logger
	// Now is the clock of the reads of the Machines; nil is time.Now.
	Now func() time.Time
	// Retry is how long Run waits to listen again after the source failed; zero is a second.
	Retry time.Duration

	mu     sync.Mutex
	byAddr map[netip.Addr]Machine
	read   time.Time
}

// refreshEvery is the least time between two reads of the Machines.
const refreshEvery = 5 * time.Second

// retry is how long Run waits to listen again after the source failed, unless Retry says otherwise.
const retry = time.Second

// Run records the flows until ctx ends. A failed source, which may have missed flows, is logged and
// listened to again after Retry.
func (r *Record) Run(ctx context.Context) {
	wait := r.Retry
	if wait == 0 {
		wait = retry
	}
	for {
		err := r.Flows.Flows(ctx, func(f Flow) { r.flow(ctx, f) })
		if ctx.Err() != nil {
			return
		}
		msg := "the egress connections' source stopped"
		if err != nil {
			msg = err.Error()
		}
		r.Log.Warn("egress connections may have gone unrecorded; listening again", "err", msg)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (r *Record) flow(ctx context.Context, f Flow) {
	m, ok := r.machine(ctx, f.Source)
	if !ok {
		return
	}
	attrs := []any{"microvm", m.MicroVM, "caller", m.Owner.Caller, "machine", m.Owner.Machine, "protocol", protocolName(f.Protocol),
		"destination", f.Destination.String()}
	if f.DestPort != 0 {
		attrs = append(attrs, "port", f.DestPort)
	}
	via := "direct"
	if r.Gateway.IsValid() && f.Destination == r.Gateway.Addr() && f.DestPort == r.Gateway.Port() {
		via = "gateway"
	}
	attrs = append(attrs, "via", via, "start", f.Start.UTC().Format(time.RFC3339Nano),
		"durationMs", f.Stop.Sub(f.Start).Milliseconds(), "bytesSent", f.BytesSent, "bytesReceived", f.BytesReceived)
	r.Log.Info("egress connection", attrs...)
}

// machine is the Machine whose address a is, from the Machines read at most refreshEvery ago.
func (r *Record) machine(ctx context.Context, a netip.Addr) (Machine, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	if t := now(); r.read.IsZero() || t.Sub(r.read) >= refreshEvery {
		r.read = t
		ms, err := r.Machines(ctx)
		if err != nil {
			r.Log.Error("cannot list the Machines for their connections", "err", err.Error())
		}
		if r.byAddr == nil {
			r.byAddr = map[netip.Addr]Machine{}
		}
		for _, m := range ms {
			r.byAddr[m.Address] = m
		}
	}
	m, ok := r.byAddr[a]
	return m, ok
}

func protocolName(p uint8) string {
	switch p {
	case 1:
		return "icmp"
	case 6:
		return "tcp"
	case 17:
		return "udp"
	case 132:
		return "sctp"
	}
	return "ip-" + strconv.Itoa(int(p))
}
