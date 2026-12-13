package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"time"

	"github.com/garamsh/mvmd/host/internal/api"
	"github.com/garamsh/mvmd/host/internal/egresslimit"
	"github.com/garamsh/mvmd/host/internal/mvmd"
	"github.com/garamsh/mvmd/host/internal/network"
	"github.com/garamsh/mvmd/lib/wire"
)

// The host's stop of a Machine for its egress tries when no flag sets it (ADR 0107 item 3): more than
// 50 packets to a mail port, or 1000 new connections past its number, in 10 minutes.
const (
	defaultEgressWindow          = 10 * time.Minute
	defaultEgressMailTries       = 50
	defaultEgressConnectionTries = 1000
)

// The bounds of --egress-window: at least a few of the watch's passes, at most a day.
const (
	minEgressWindow = time.Minute
	maxEgressWindow = 24 * time.Hour
)

// egressWatchInterval is how often the Machines' tries are read.
const egressWatchInterval = 15 * time.Second

// egressStopFlags are the flags of the stop for a Machine's egress tries.
type egressStopFlags struct {
	window                     time.Duration
	mailTries, connectionTries uint64
}

// check refuses a window outside its bounds and a most of tries that is zero, which would stop a
// Machine on its first try.
func (f egressStopFlags) check() error {
	if f.window < minEgressWindow || f.window > maxEgressWindow {
		return fmt.Errorf("--egress-window is %s, and is to be %s to %s", f.window, minEgressWindow, maxEgressWindow)
	}
	if f.mailTries == 0 {
		return fmt.Errorf("--egress-stop-mail-tries is 0, and is to be at least 1")
	}
	if f.connectionTries == 0 {
		return fmt.Errorf("--egress-stop-connection-tries is 0, and is to be at least 1")
	}
	return nil
}

// egressMachines lists the Machines of the host, the microVMs on no network, each with its address
// and owner.
func egressMachines(rt mvmd.Runtime, members func() []network.Member) func(context.Context) ([]egresslimit.Machine, error) {
	return func(ctx context.Context) ([]egresslimit.Machine, error) {
		ms, err := rt.ListMachines(ctx)
		if err != nil {
			return nil, err
		}
		member := map[netip.Addr]bool{}
		for _, x := range members() {
			member[x.Address] = true
		}
		var out []egresslimit.Machine
		for _, m := range ms {
			for _, s := range m.Addresses {
				if a, err := netip.ParseAddr(s); err == nil && !member[a] {
					out = append(out, egresslimit.Machine{Address: a, MicroVM: m.ID, Owner: api.MachineOwner(m)})
				}
			}
		}
		return out, nil
	}
}

// egressLimitStart is what the record of the connections and the stop for tries take.
type egressLimitStart struct {
	nets  *network.Manager
	rt    mvmd.Runtime
	gw    netip.Addr
	stops *egresslimit.Stops
	flags egressStopFlags
	log   *slog.Logger
}

// startEgressLimits turns on conntrack's byte counts and timestamps, then records each Machine's
// finished connections and stops a Machine over its tries, until ctx ends.
func startEgressLimits(ctx context.Context, s egressLimitStart) error {
	ct := egresslimit.Conntrack{}
	if err := ct.Enable(); err != nil {
		return err
	}
	machines := egressMachines(s.rt, s.nets.Members)
	rec := &egresslimit.Record{Flows: ct, Machines: machines, Log: s.log}
	if s.gw.IsValid() {
		gw, err := netip.ParseAddrPort(net.JoinHostPort(s.gw.String(), wire.EgressPort))
		if err != nil {
			return err
		}
		rec.Gateway = gw
	}
	go rec.Run(ctx)
	w := &egresslimit.Watch{
		Tries: s.nets, Machines: machines, Runtime: s.rt, Stops: s.stops,
		Window: s.flags.window, MailTries: s.flags.mailTries, ConnectionTries: s.flags.connectionTries,
		Interval: egressWatchInterval, Now: time.Now, Log: s.log,
	}
	go w.Run(ctx)
	return nil
}
