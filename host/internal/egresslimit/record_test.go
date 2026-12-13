package egresslimit_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/host/internal/egresslimit"
)

// fakeFlows delivers each batch of flows on one listen, which then fails, and ends Run after the last.
type fakeFlows struct {
	batches [][]egresslimit.Flow
	cancel  context.CancelFunc
	before  func()
}

func (f *fakeFlows) Flows(ctx context.Context, each func(egresslimit.Flow)) error {
	if f.before != nil {
		f.before()
	}
	if len(f.batches) == 0 {
		f.cancel()
		<-ctx.Done()
		return nil
	}
	b := f.batches[0]
	f.batches = f.batches[1:]
	for _, fl := range b {
		each(fl)
	}
	return assert.AnError
}

func lines(t *testing.T, buf *bytes.Buffer, msg string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for l := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(l), &m))
		if m["msg"] == msg {
			out = append(out, m)
		}
	}
	return out
}

func TestRecord_WritesOneLinePerFinishedConnectionOfAMachineAndNothingElse(t *testing.T) {
	start := time.Date(2026, 12, 12, 1, 2, 3, 0, time.UTC)
	direct := egresslimit.Flow{Protocol: 6, Source: machineA.Address, Destination: netip.MustParseAddr("93.184.215.14"), SourcePort: 40000, DestPort: 443,
		BytesSent: 1200, BytesReceived: 56000, Start: start, Stop: start.Add(1500 * time.Millisecond)}
	viaGateway := egresslimit.Flow{Protocol: 6, Source: machineA.Address, Destination: netip.MustParseAddr("10.0.0.1"), SourcePort: 40001, DestPort: 3128,
		BytesSent: 900, BytesReceived: 4000, Start: start, Stop: start.Add(time.Second)}
	dns := egresslimit.Flow{Protocol: 17, Source: machineB.Address, Destination: netip.MustParseAddr("1.1.1.1"), SourcePort: 5353, DestPort: 53, Start: start, Stop: start}
	notAMachine := egresslimit.Flow{Protocol: 6, Source: netip.MustParseAddr("192.168.1.20"), Destination: machineA.Address, DestPort: 8080, Start: start, Stop: start}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src := &fakeFlows{batches: [][]egresslimit.Flow{{direct, viaGateway}, {dns, notAMachine}}, cancel: cancel}
	var buf bytes.Buffer
	reads := 0
	r := &egresslimit.Record{
		Flows: src, Gateway: netip.MustParseAddrPort("10.0.0.1:3128"), Log: slog.New(slog.NewJSONHandler(&buf, nil)), Retry: time.Millisecond,
		Machines: func(context.Context) ([]egresslimit.Machine, error) {
			reads++
			return []egresslimit.Machine{machineA, machineB}, nil
		},
	}
	r.Run(ctx)

	got := lines(t, &buf, "egress connection")
	require.Len(t, got, 3, "one line per finished connection a Machine began; none for one it did not begin")
	assert.Equal(t, map[string]any{
		"time": got[0]["time"], "level": "INFO", "msg": "egress connection", "microvm": "m-a-1", "caller": "org-1", "machine": "bot",
		"protocol": "tcp", "destination": "93.184.215.14", "port": float64(443), "via": "direct",
		"start": "2026-12-12T01:02:03Z", "durationMs": float64(1500), "bytesSent": float64(1200), "bytesReceived": float64(56000),
	}, got[0], "the line names whose, where to, when, how long and how much, and nothing the connection carried")
	assert.Equal(t, "gateway", got[1]["via"], "a connection to the gateway's port is marked as through the gateway")
	assert.Equal(t, "10.0.0.1", got[1]["destination"])
	assert.Equal(t, "udp", got[2]["protocol"])
	assert.Equal(t, "m-b-1", got[2]["microvm"])
	assert.Equal(t, 1, reads, "the Machines are read once for flows close together")
	assert.Len(t, lines(t, &buf, "egress connections may have gone unrecorded; listening again"), 2, "a failed source is logged and listened to again")
}

func TestRecord_AnAddressANewMicroVMTookNamesItFromTheNextRead(t *testing.T) {
	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	flow := egresslimit.Flow{Protocol: 6, Source: machineA.Address, Destination: netip.MustParseAddr("93.184.215.14"), DestPort: 443}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	steps := []time.Duration{0, time.Second, 5 * time.Second}
	src := &fakeFlows{batches: [][]egresslimit.Flow{{flow}, {flow}, {flow}}, cancel: cancel, before: func() {
		if len(steps) > 0 {
			now = now.Add(steps[0])
			steps = steps[1:]
		}
	}}
	held := machineA
	var buf bytes.Buffer
	r := &egresslimit.Record{
		Flows: src, Log: slog.New(slog.NewJSONHandler(&buf, nil)), Now: func() time.Time { return now }, Retry: time.Millisecond,
		Machines: func(context.Context) ([]egresslimit.Machine, error) {
			m := held
			held = egresslimit.Machine{Address: machineA.Address, MicroVM: "m-a-2"}
			return []egresslimit.Machine{m}, nil
		},
	}
	r.Run(ctx)
	got := lines(t, &buf, "egress connection")
	require.Len(t, got, 3)
	assert.Equal(t, "m-a-1", got[0]["microvm"])
	assert.Equal(t, "m-a-1", got[1]["microvm"], "within a read's five seconds the address keeps the Machine read")
	assert.Equal(t, "m-a-2", got[2]["microvm"], "the next read names the microVM that took the address")
}
