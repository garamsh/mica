package proxy

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// Zone holds the zone's wildcard certificate and key, read from two files, and loads them again
// when either changes, so a renewed pair is served to new handshakes without a restart.
type Zone struct {
	certFile, keyFile string
	log               *slog.Logger
	current           atomic.Pointer[tls.Certificate]

	mu sync.Mutex
	// seen is the digest of the two files last parsed, loaded or refused, so a poll that reads the
	// same bytes parses nothing and a refused pair is refused once.
	seen [2][sha256.Size]byte
}

// NewZone returns the zone's pair read from certFile, the certificate then its chain, and keyFile,
// its private key. It holds no pair until Load first succeeds.
func NewZone(certFile, keyFile string, log *slog.Logger) *Zone {
	return &Zone{certFile: certFile, keyFile: keyFile, log: log}
}

// Load reads the two files and, when either differs from the last read, parses them as a pair.
// The files are read whole each time, so a pair rewritten in place is seen as surely as one
// renamed over the old. A file that is missing or unreadable, a pair that does not parse, or a key
// that is not the certificate's leaves the pair in service and is returned as an error: an
// unreadable file at each read, a pair that does not load once, at the read that found it. A
// writer that replaces the two files one after the other is seen with a mismatched pair until it
// writes the second.
func (z *Zone) Load() error {
	z.mu.Lock()
	defer z.mu.Unlock()
	certPEM, err := os.ReadFile(z.certFile)
	if err != nil {
		return fmt.Errorf("the zone's certificate: %w", err)
	}
	keyPEM, err := os.ReadFile(z.keyFile)
	if err != nil {
		return fmt.Errorf("the zone's key: %w", err)
	}
	sum := [2][sha256.Size]byte{sha256.Sum256(certPEM), sha256.Sum256(keyPEM)}
	if sum == z.seen {
		return nil
	}
	z.seen = sum
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return fmt.Errorf("the zone's certificate and key: %w", err)
	}
	z.current.Store(&pair)
	z.log.Info("loaded the zone's certificate", "subject", pair.Leaf.Subject.String(), "serial", pair.Leaf.SerialNumber.String(), "not_after", pair.Leaf.NotAfter)
	return nil
}

// Watch loads the pair every interval until ctx ends, and logs each failure once per version of
// the files.
func (z *Zone) Watch(ctx context.Context, every time.Duration) {
	watch(ctx, every, z.Load, func(err error) { z.log.Warn("kept the zone's certificate it had", "err", err) })
}

// certificate is the pair in service, which a handshake takes once and keeps.
func (z *Zone) certificate() *tls.Certificate { return z.current.Load() }
