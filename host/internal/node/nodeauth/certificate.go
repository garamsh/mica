package nodeauth

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spiffe/go-spiffe/v2/bundle/x509bundle"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/spiffe/go-spiffe/v2/svid/x509svid"
	"github.com/spiffe/go-spiffe/v2/workloadapi"

	"github.com/garamsh/mvmd/host/internal/node"
)

// Caller sources of ADR 0125 item 2.
const (
	sourceOIDC   = "oidc"
	sourceX509   = "x509"
	sourceSPIFFE = "spiffe"
)

// workloadAPIWait bounds the wait for a Workload API's first bundles.
const workloadAPIWait = 30 * time.Second

// caSource is an entry of nodeAPI.authentication.x509.
type caSource struct {
	cfg   X509Source
	roots *watchedFiles[*x509.CertPool]
}

func newCASource(cfg X509Source) (*caSource, error) {
	roots, err := watchCertPool(cfg.CertificateAuthority)
	if err != nil {
		return nil, fmt.Errorf("x509 source %s: %w", cfg.Name, err)
	}
	return &caSource{cfg: cfg, roots: roots}, nil
}

// authenticate answers the caller chain names when it chains to the
// source's CA for client authentication; ok is false when it does not.
func (s *caSource) authenticate(chain []*x509.Certificate, now time.Time) (node.Caller, bool, error) {
	roots, err := s.roots.get()
	if err != nil {
		return node.Caller{}, false, err
	}
	leaf := chain[0]
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: pool(chain[1:]),
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		CurrentTime:   now,
	}); err != nil {
		return node.Caller{}, false, nil
	}
	var name string
	switch s.cfg.Username.From {
	case FromCommonName:
		name = leaf.Subject.CommonName
	case FromDNSName:
		if len(leaf.DNSNames) > 0 {
			name = leaf.DNSNames[0]
		}
	case FromURI:
		if len(leaf.URIs) > 0 {
			name = leaf.URIs[0].String()
		}
	}
	if name == "" {
		return node.Caller{}, true, fmt.Errorf("the certificate has no %s to name its caller", s.cfg.Username.From)
	}
	caller := node.Caller{Name: *s.cfg.Username.Prefix + name, Source: sourceX509, Issuer: s.cfg.Name}
	return caller, true, refuseSystem(caller)
}

func pool(certs []*x509.Certificate) *x509.CertPool {
	p := x509.NewCertPool()
	for _, c := range certs {
		p.AddCert(c)
	}
	return p
}

// spiffeBundles are the configured trust domains' X.509 bundles, each from a
// file or from the SPIFFE Workload API. It is an x509bundle.Source.
type spiffeBundles struct {
	files   map[spiffeid.TrustDomain]*watchedFiles[*x509bundle.Bundle]
	sockets map[spiffeid.TrustDomain]*workloadBundles
}

func newSPIFFEBundles(ctx context.Context, sources []SPIFFESource, log *slog.Logger) (*spiffeBundles, error) {
	b := &spiffeBundles{
		files:   map[spiffeid.TrustDomain]*watchedFiles[*x509bundle.Bundle]{},
		sockets: map[spiffeid.TrustDomain]*workloadBundles{},
	}
	for _, s := range sources {
		td, err := spiffeid.TrustDomainFromString(s.TrustDomain)
		if err != nil {
			_ = b.Close()
			return nil, fmt.Errorf("spiffe trust domain %q: %w", s.TrustDomain, err)
		}
		if s.BundleFile != "" {
			w, err := watch(func(c [][]byte) (*x509bundle.Bundle, error) { return x509bundle.Parse(td, c[0]) }, s.BundleFile)
			if err != nil {
				_ = b.Close()
				return nil, fmt.Errorf("spiffe trust domain %s: %w", td, err)
			}
			b.files[td] = w
			continue
		}
		src, err := watchWorkloadAPI(ctx, s.WorkloadAPISocket, log)
		if err != nil {
			_ = b.Close()
			return nil, fmt.Errorf("spiffe trust domain %s: the Workload API at %s: %w", td, s.WorkloadAPISocket, err)
		}
		b.sockets[td] = src
	}
	return b, nil
}

// GetX509BundleForTrustDomain answers td's bundle if td is configured.
func (b *spiffeBundles) GetX509BundleForTrustDomain(td spiffeid.TrustDomain) (*x509bundle.Bundle, error) {
	if w, ok := b.files[td]; ok {
		return w.get()
	}
	if s, ok := b.sockets[td]; ok {
		return s.bundle(td)
	}
	return nil, fmt.Errorf("trust domain %s is not configured", td)
}

func (b *spiffeBundles) empty() bool { return len(b.files)+len(b.sockets) == 0 }

// Close ends the Workload API connections.
func (b *spiffeBundles) Close() error {
	var errs []error
	for _, s := range b.sockets {
		errs = append(errs, s.close())
	}
	return errors.Join(errs...)
}

// workloadBundles are the X.509 bundles a SPIFFE Workload API streams, kept
// as they change.
type workloadBundles struct {
	client *workloadapi.Client
	cancel context.CancelFunc
	done   chan struct{}
	log    *slog.Logger
	socket string

	mu    sync.RWMutex
	set   *x509bundle.Set
	first chan struct{}
	once  sync.Once
}

// watchWorkloadAPI starts watching the bundles of the Workload API at
// socket, and waits for the first.
func watchWorkloadAPI(ctx context.Context, socket string, log *slog.Logger) (*workloadBundles, error) {
	client, err := workloadapi.New(ctx, workloadapi.WithAddr("unix://"+socket))
	if err != nil {
		return nil, err
	}
	watchCtx, cancel := context.WithCancel(context.Background())
	w := &workloadBundles{client: client, cancel: cancel, done: make(chan struct{}), log: log, socket: socket, first: make(chan struct{})}
	go func() {
		defer close(w.done)
		_ = client.WatchX509Bundles(watchCtx, w)
	}()
	wait, stop := context.WithTimeout(ctx, workloadAPIWait)
	defer stop()
	select {
	case <-w.first:
		return w, nil
	case <-wait.Done():
		_ = w.close()
		return nil, errors.New("no bundles came from the Workload API in time")
	}
}

// OnX509BundlesUpdate keeps the bundles the Workload API sent.
func (w *workloadBundles) OnX509BundlesUpdate(set *x509bundle.Set) {
	w.mu.Lock()
	w.set = set
	w.mu.Unlock()
	w.once.Do(func() { close(w.first) })
}

// OnX509BundlesWatchError logs a broken stream; the client reconnects.
func (w *workloadBundles) OnX509BundlesWatchError(err error) {
	if !errors.Is(err, context.Canceled) {
		w.log.Warn("SPIFFE Workload API bundle stream", "socket", w.socket, "error", err)
	}
}

func (w *workloadBundles) bundle(td spiffeid.TrustDomain) (*x509bundle.Bundle, error) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.set.GetX509BundleForTrustDomain(td)
}

func (w *workloadBundles) close() error {
	w.cancel()
	<-w.done
	return w.client.Close()
}

// isSPIFFE answers whether a certificate carries a SPIFFE URI, which only
// the SPIFFE sources judge.
func isSPIFFE(leaf *x509.Certificate) bool {
	return slices.ContainsFunc(leaf.URIs, func(u *url.URL) bool { return strings.EqualFold(u.Scheme, "spiffe") })
}

// authenticateSPIFFE answers the caller an X.509-SVID chain names, verified
// against its trust domain's bundle for client authentication.
func (b *spiffeBundles) authenticate(chain []*x509.Certificate, now time.Time) (node.Caller, error) {
	id, _, err := x509svid.Verify(chain, b, x509svid.WithTime(now))
	if err != nil {
		return node.Caller{}, err
	}
	leaf := chain[0]
	if len(leaf.ExtKeyUsage) > 0 && !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageClientAuth) && !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageAny) {
		return node.Caller{}, errors.New("the SVID is not for client authentication")
	}
	return node.Caller{Name: id.String(), Source: sourceSPIFFE, Issuer: id.TrustDomain().Name()}, nil
}
