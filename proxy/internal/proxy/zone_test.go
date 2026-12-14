package proxy_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// zoneKept is the log line of a pair the proxy refused, keeping the one in service.
const zoneKept = "kept the zone's certificate it had"

// served is the serial of the certificate a new handshake for name is answered with.
func served(t *testing.T, f *fixture, name string) int64 {
	t.Helper()
	c, err := f.dialTLS(&tls.Config{ServerName: name})
	require.NoError(t, err)
	defer func() { _ = c.Close() }()
	return c.ConnectionState().PeerCertificates[0].SerialNumber.Int64()
}

func TestZone_ServesARenewedPairToNewHandshakesAndKeepsTheConnectionsOpenBefore(t *testing.T) {
	b := newBackend(t)
	f := newFixture(t, time.Hour, "", httpRoute(nameA, machineA, b.port))
	c, err := f.dialTLS(&tls.Config{ServerName: nameA, NextProtos: []string{"http/1.1"}})
	require.NoError(t, err)
	defer func() { _ = c.Close() }()
	br := bufio.NewReader(c)
	require.Equal(t, http.StatusOK, request(t, c, br, nameA).StatusCode)

	f.writeZone(f.pki.issue(4, "*.m.test"))
	require.Equal(t, int64(2), served(t, f, nameA), "control: the pair read at the last load serves until the next")
	require.NoError(t, f.zone.Load())

	assert.Equal(t, int64(4), served(t, f, nameA), "a new handshake is answered with the renewed certificate")
	assert.Equal(t, http.StatusOK, request(t, c, br, nameA).StatusCode, "the connection opened before keeps carrying requests")
	assert.Equal(t, int64(2), c.ConnectionState().PeerCertificates[0].SerialNumber.Int64(), "on the certificate its handshake took")
	assert.Equal(t, int64(2), b.hits.Load())
}

func TestZone_RefusesAPairThatDoesNotLoadAndKeepsTheOneInService(t *testing.T) {
	tests := []struct {
		name string
		// write puts the files in a state that does not load, given the renewed pair.
		write func(f *fixture, cert, key string)
		// reportedAgain is whether a second load of the same files fails again: a pair that was
		// read is refused once, a file that cannot be read each time.
		reportedAgain bool
	}{
		{name: "a certificate that does not parse", write: func(f *fixture, _, key string) { f.writeZone("not a certificate", key) }},
		{name: "a key that is not the certificate's", write: func(f *fixture, cert, _ string) {
			_, other := f.pki.issue(6, "*.m.test")
			f.writeZone(cert, other)
		}},
		{name: "a missing key file", reportedAgain: true, write: func(f *fixture, cert, key string) {
			f.writeZone(cert, key)
			require.NoError(f.t, os.Remove(f.zoneKey()))
			_, err := os.Stat(f.zoneKey())
			require.ErrorIs(f.t, err, os.ErrNotExist)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newBackend(t)
			f := newFixture(t, time.Hour, "", httpRoute(nameA, machineA, b.port))
			cert, key := f.pki.issue(5, "*.m.test")

			tt.write(f, cert, key)
			require.Error(t, f.zone.Load())
			assert.Equal(t, int64(2), served(t, f, nameA), "the pair in service before is kept")
			if tt.reportedAgain {
				assert.Error(t, f.zone.Load())
			} else {
				assert.NoError(t, f.zone.Load(), "the same files are not refused twice")
			}
			assert.Equal(t, int64(2), served(t, f, nameA))

			f.writeZone(cert, key)
			require.NoError(t, f.zone.Load(), "control: the renewed certificate with its own key loads")
			assert.Equal(t, int64(5), served(t, f, nameA))
		})
	}
}

func TestZone_WatchLoadsARenewedPairWithoutBeingAskedAndLogsARefusedOne(t *testing.T) {
	b := newBackend(t)
	f := newFixture(t, time.Hour, "", httpRoute(nameA, machineA, b.port))
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { f.zone.Watch(ctx, 10*time.Millisecond) })
	t.Cleanup(func() { cancel(); wg.Wait() })

	// The certificate file is written again unchanged, so the key alone changes and no other
	// version of the pair is read on the way.
	_, other := f.pki.issue(6, "*.m.test")
	f.writeZone(f.pki.zoneCert, other)
	require.Eventually(t, func() bool { return strings.Contains(f.logs.String(), zoneKept) }, 5*time.Second, 10*time.Millisecond)
	assert.Contains(t, f.logs.String(), "private key does not match public key")
	assert.Equal(t, int64(2), served(t, f, nameA), "the pair in service before is kept")

	f.writeZone(f.pki.issue(5, "*.m.test"))
	require.Eventually(t, func() bool { return served(t, f, nameA) == 5 }, 5*time.Second, 10*time.Millisecond)
}
