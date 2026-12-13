//go:build netns

package egresslimit_test

// Run under unshare --map-root-user --net:
//
//	unshare --map-root-user --net \
//	  go test -v -tags netns -run Conntrack \
//	  github.com/garamsh/mvmd/host/internal/egresslimit

import (
	"context"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"

	"github.com/garamsh/mvmd/host/internal/egresslimit"
)

// TestConntrack_ReportsAFinishedConnectionWithItsBytesAndTimes makes conntrack track the namespace's
// loopback with a table that names ct, closes one TCP connection, and reads the flow conntrack
// destroys for it.
func TestConntrack_ReportsAFinishedConnectionWithItsBytesAndTimes(t *testing.T) {
	lo, err := netlink.LinkByName("lo")
	require.NoError(t, err)
	require.NoError(t, netlink.LinkSetUp(lo))
	nft := exec.Command("nft", "-f", "-")
	nft.Stdin = strings.NewReader("table inet t {\n\tchain c {\n\t\ttype filter hook output priority 0; policy accept;\n\t\tct state new counter\n\t}\n}\n")
	out, err := nft.CombinedOutput()
	require.NoError(t, err, string(out))
	ct := egresslimit.Conntrack{}
	require.NoError(t, ct.Enable(), "conntrack's settings are the namespace's own")
	// A closed TCP flow lingers in TIME_WAIT; a second of it ends the flow within the test.
	require.NoError(t, os.WriteFile("/proc/sys/net/netfilter/nf_conntrack_tcp_timeout_time_wait", []byte("1\n"), 0o644))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, c)
		_, _ = c.Write(make([]byte, 3000))
		_ = c.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	got := make(chan egresslimit.Flow, 16)
	listenErr := make(chan error, 1)
	go func() { listenErr <- ct.Flows(ctx, func(f egresslimit.Flow) { got <- f }) }()
	time.Sleep(200 * time.Millisecond)

	c, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	_, err = c.Write(make([]byte, 1000))
	require.NoError(t, err)
	require.NoError(t, c.(*net.TCPConn).CloseWrite())
	_, _ = io.Copy(io.Discard, c)
	_ = c.Close()
	port := uint16(ln.Addr().(*net.TCPAddr).Port)
	for {
		select {
		case f := <-got:
			if f.DestPort != port {
				continue
			}
			assert.Equal(t, uint8(6), f.Protocol)
			assert.Equal(t, netip.MustParseAddr("127.0.0.1"), f.Destination)
			assert.Greater(t, f.BytesSent, uint64(1000), "the bytes the client sent, with their headers")
			assert.Greater(t, f.BytesReceived, uint64(3000), "the bytes it received, with their headers")
			assert.False(t, f.Start.IsZero(), "the flow's start, from conntrack's timestamps")
			assert.False(t, f.Stop.Before(f.Start))
			return
		case err := <-listenErr:
			t.Fatalf("the listener ended: %v", err)
		case <-ctx.Done():
			t.Fatal("conntrack destroyed no flow of the connection")
		}
	}
}
