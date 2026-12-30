package nodeauth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/lib/computerapi/dpop"
	"github.com/garamsh/mica/lib/nodeapi"
)

// configRecheckEvery is how often the configuration file is compared for a
// change.
var configRecheckEvery = 10 * time.Second

// shutdownGrace bounds how long open calls are waited for at shutdown.
const shutdownGrace = 10 * time.Second

// Options are what the node API's server takes besides its configuration.
type Options struct {
	// ConfigPath is the node agent's configuration file, read again when it
	// changes.
	ConfigPath string
	// Address is the TCP address the node API listens on.
	Address string
	// Endpoint is the node API's URL as Sandboxes are given it, or empty where
	// it is not known.
	Endpoint string
	// NodeName is the node's name, in each decision's context.
	NodeName string
	// Shim holds the VMs the node API acts on.
	Shim *node.Shim
	// APIServer answers the cluster's API server, which every configuration
	// needs; it is called at the first configuration that loads.
	APIServer func() (*APIServer, error)
	// Pods reads a Sandbox's Pod for the check of its spec for secret
	// references; nil refuses every call that runs in the guest.
	Pods node.PodReader
	Log  *slog.Logger
	// Middleware, when set, wraps the node API's handler for each call, as
	// mica-node's measure and trace of each call does; nil serves the calls
	// as they are.
	Middleware func(http.Handler) http.Handler
	// SessionsDir keeps what of the sessions of the Computer contract outlives
	// the node agent, where the configuration has them served.
	SessionsDir string
}

// Server serves the node API over TLS 1.3 by its configuration (ADR 0125
// items 4, 5 and 10). A change to the configuration file builds a new
// authenticator, authorizer and decision cache in place of the old ones; a
// change to a certificate or bundle file is read at its next use.
type Server struct {
	opts Options

	apiOnce sync.Once
	api     *APIServer
	apiErr  error
	// ports outlives a reload: the exposed ports it has read stay known.
	ports *node.PortBook
	// proofs outlives a reload, so that a used proof stays used.
	proofs *dpop.Verifier
	// sessions are nil where none are served. They outlive a reload, and ask
	// the current configuration.
	sessions *node.Sessions
	// serves is what the configuration said of them at the start.
	serves Sessions

	current atomic.Pointer[generation]
}

// generation is what one reading of the configuration built.
type generation struct {
	stamp   fileStamp
	pair    *watchedFiles[*tls.Certificate]
	handler http.Handler
	authn   *Authenticator
	authz   *Authorizer
	// sessions is what this reading says of them. Only the one at the start
	// sets whether and to whom they are served.
	sessions Sessions
}

// NewServer reads the configuration and builds what it names, failing if it
// does not load.
func NewServer(ctx context.Context, opts Options) (*Server, error) {
	s := &Server{opts: opts, proofs: dpop.NewVerifier()}
	cfg, err := Load(opts.ConfigPath)
	if err != nil {
		return nil, err
	}
	s.serves = cfg.Sessions
	if cfg.Sessions.Enabled {
		s.sessions, err = node.NewSessions(opts.Shim, node.SessionOptions{
			Credentials: s, Authz: s, Pods: opts.Pods, Dir: opts.SessionsDir, Origins: cfg.Sessions.Origins,
		}, opts.Log)
		if err != nil {
			return nil, err
		}
	}
	g, err := s.build(ctx)
	if err != nil {
		if s.sessions != nil {
			s.sessions.Close()
		}
		return nil, err
	}
	s.current.Store(g)
	return s, nil
}

// VerifyCertificate implements node.CredentialVerifier by the current configuration.
func (s *Server) VerifyCertificate(chain []*x509.Certificate) (node.Caller, error) {
	return s.current.Load().authn.VerifyCertificate(chain)
}

// VerifyToken implements node.CredentialVerifier by the current configuration.
func (s *Server) VerifyToken(ctx context.Context, proof string, r dpop.Request) (node.Caller, error) {
	return s.current.Load().authn.VerifyToken(ctx, proof, r)
}

// Authorize implements node.Authorizer by the current configuration.
func (s *Server) Authorize(ctx context.Context, access node.Access) (bool, error) {
	return s.current.Load().authz.Authorize(ctx, access)
}

// servedAs answers whether host names the node agent: its serving certificate
// is for it, or it is the endpoint's.
func (s *Server) servedAs(pair *watchedFiles[*tls.Certificate], host string) bool {
	if at, err := url.Parse(s.opts.Endpoint); err == nil && host != "" && strings.EqualFold(at.Hostname(), host) {
		return true
	}
	cert, err := pair.get()
	return err == nil && cert.Leaf.VerifyHostname(host) == nil
}

func (s *Server) apiServer() (*APIServer, error) {
	s.apiOnce.Do(func() {
		s.api, s.apiErr = s.opts.APIServer()
		if s.apiErr == nil {
			s.ports = node.NewPortBook(s.api)
		}
	})
	return s.api, s.apiErr
}

// build reads the configuration file and builds a generation from it.
func (s *Server) build(ctx context.Context) (*generation, error) {
	stamp, err := stampOf(s.opts.ConfigPath)
	if err != nil {
		return nil, fmt.Errorf("the node agent's configuration: %w", err)
	}
	cfg, err := Load(s.opts.ConfigPath)
	if err != nil {
		return nil, err
	}
	pair, err := watchKeyPair(cfg.TLS)
	if err != nil {
		return nil, fmt.Errorf("nodeAPI.tls: %w", err)
	}
	// The built-in rule asks the API server, and a decision server is sent
	// the Sandbox's labels, which are read from it (ADR 0159).
	api, err := s.apiServer()
	if err != nil {
		return nil, fmt.Errorf("the node API needs the cluster's API server: %w", err)
	}
	z := cfg.Authorization.AuthZEN
	authn, err := NewAuthenticator(ctx, cfg.Authentication, api, s.proofs, func(host string) bool { return s.servedAs(pair, host) }, s.opts.Log)
	if err != nil {
		return nil, err
	}
	var d decider = &subjectAccessReview{api: api}
	var labels labelReader
	timeout := defaultDecisionTimeout
	if z.URL != "" {
		zen, err := newAuthZEN(z, api, s.opts.NodeName, s.opts.Log)
		if err != nil {
			_ = authn.Close()
			return nil, err
		}
		zen.prepare(ctx)
		d, labels, timeout = zen, api, z.Timeout
	}
	authz := newAuthorizer(d, labels, timeout, cfg.Authorization.Cache)
	return &generation{
		stamp:   stamp,
		pair:    pair,
		handler: node.NewNodeAPI(s.opts.Shim, authn, authz, s.opts.Pods, node.PortOptions{Book: s.ports, URLs: cfg.Preview.URLs}, s.opts.Log),
		authn:   authn,
		authz:   authz, sessions: cfg.Sessions,
	}, nil
}

// reload builds a new generation when the configuration file has changed,
// keeping the old one when the new one does not load.
func (s *Server) reload(ctx context.Context) {
	old := s.current.Load()
	stamp, err := stampOf(s.opts.ConfigPath)
	if err != nil || stamp == old.stamp {
		return
	}
	g, err := s.build(ctx)
	if err != nil {
		s.opts.Log.Error("node API configuration changed and does not load; the old one stays", "error", err)
		return
	}
	s.current.Store(g)
	if err := old.authn.Close(); err != nil {
		s.opts.Log.Warn("close the old node API authenticator", "error", err)
	}
	if g.sessions.Enabled != s.serves.Enabled || !slices.Equal(g.sessions.Origins, s.serves.Origins) {
		s.opts.Log.Warn("nodeAPI.sessions changed, which holds from the next start of mica-node", "serves", s.serves, "configured", g.sessions)
	}
	s.opts.Log.Info("node API configuration reloaded", "path", s.opts.ConfigPath)
}

// TLSConfig is the node API's TLS: 1.3 only, a client certificate asked for
// and not required, so that a bearer caller uses the same port; the
// certificate is verified by the authenticator against its sources.
func (s *Server) TLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		ClientAuth: tls.RequestClientCert,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return s.current.Load().pair.get()
		},
		NextProtos: []string{"h2", "http/1.1"},
	}
}

// ServeHTTP serves a call by the current configuration.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if v := recover(); v != nil {
			if v == http.ErrAbortHandler {
				panic(v)
			}
			s.opts.Log.Error("node API handler panicked", "panic", v, "method", r.Method, "path", r.URL.Path)
			nodeapi.WriteProblem(w, nodeapi.Problem{Type: "about:blank", Title: "Internal Server Error", Status: http.StatusInternalServerError}, false)
		}
	}()
	s.current.Load().handler.ServeHTTP(w, r)
}

// Serve listens on the address and serves the node API until ctx ends.
func (s *Server) Serve(ctx context.Context) error {
	lis, err := net.Listen("tcp", s.opts.Address)
	if err != nil {
		return fmt.Errorf("listen for the node API on %s: %w", s.opts.Address, err)
	}
	return s.ServeListener(ctx, lis)
}

// ServeListener serves the node API on lis until ctx ends.
func (s *Server) ServeListener(ctx context.Context, lis net.Listener) error {
	var h http.Handler = s
	if s.opts.Middleware != nil {
		h = s.opts.Middleware(h)
	}
	srv := &http.Server{
		Handler:           h,
		TLSConfig:         s.TLSConfig(),
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          slog.NewLogLogger(s.opts.Log.Handler(), slog.LevelWarn),
	}
	ctx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(configRecheckEvery)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				// The sessions end while the guest can still be asked to end what
				// they held. The time for the open calls begins after it.
				if s.sessions != nil {
					s.sessions.Close()
				}
				shutdown, cancel := context.WithTimeout(context.Background(), shutdownGrace)
				defer cancel()
				// Shutdown waits for the open calls, and a call's command may wait
				// for its client.
				s.opts.Shim.EndCalls()
				_ = srv.Shutdown(shutdown)
				return
			case <-tick.C:
				s.reload(ctx)
			}
		}
	}()
	s.opts.Log.Info("serving the node API", "address", lis.Addr().String())
	err := srv.ServeTLS(lis, "", "")
	stop()
	<-done
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	if cerr := s.current.Load().authn.Close(); cerr != nil {
		s.opts.Log.Warn("close the node API authenticator", "error", cerr)
	}
	if err != nil {
		return fmt.Errorf("serve the node API: %w", err)
	}
	return nil
}
