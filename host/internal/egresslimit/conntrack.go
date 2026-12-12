package egresslimit

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ti-mo/conntrack"
	"github.com/ti-mo/netfilter"
)

// Conntrack is the kernel's connection tracking as a FlowSource: the flows it destroys, with the bytes
// and times that its accounting and its timestamps, which Enable turns on, add to them.
type Conntrack struct {
	// ProcSys is the root of the kernel's settings; empty is /proc/sys.
	ProcSys string
}

// Enable turns on conntrack's byte counts and timestamps, without which a destroyed flow carries
// neither. It needs the conntrack module, which the table inet naru loads.
func (c Conntrack) Enable() error {
	root := c.ProcSys
	if root == "" {
		root = "/proc/sys"
	}
	for _, k := range []string{"nf_conntrack_acct", "nf_conntrack_timestamp"} {
		if err := os.WriteFile(filepath.Join(root, "net/netfilter", k), []byte("1\n"), 0o644); err != nil {
			return fmt.Errorf("turn on %s: %w", k, err)
		}
	}
	return nil
}

// eventBuffer is how many flows wait for the recorder before the listener blocks and the kernel's
// socket buffer fills.
const eventBuffer = 4096

// Flows listens for destroyed flows until ctx ends, or until the listener fails, as when the kernel
// dropped flows it could not deliver (ENOBUFS).
func (Conntrack) Flows(ctx context.Context, each func(Flow)) error {
	c, err := conntrack.Dial(nil)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	evs := make(chan conntrack.Event, eventBuffer)
	errs, err := c.Listen(evs, 1, []netfilter.NetlinkGroup{netfilter.GroupCTDestroy})
	if err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-errs:
			return err
		case ev := <-evs:
			if f := ev.Flow; f != nil {
				each(Flow{
					Protocol: f.TupleOrig.Proto.Protocol, Source: f.TupleOrig.IP.SourceAddress, Destination: f.TupleOrig.IP.DestinationAddress,
					SourcePort: f.TupleOrig.Proto.SourcePort, DestPort: f.TupleOrig.Proto.DestinationPort,
					BytesSent: f.CountersOrig.Bytes, BytesReceived: f.CountersReply.Bytes, Start: f.Timestamp.Start, Stop: f.Timestamp.Stop,
				})
			}
		}
	}
}
