// Package api is the host API of mvm-hostd (docs/architecture/naru/host.md): HTTPS and JSON over
// mutual TLS, TLS 1.3 only, with the role of a client taken from its certificate's Organization as
// the Node API does (naru ADR 0017), and mvmd behind it.
package api

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	hostegress "github.com/garamsh/mvmd/host/internal/egress"
	"github.com/garamsh/mvmd/host/internal/egresslimit"
	"github.com/garamsh/mvmd/host/internal/mvmd"
	"github.com/garamsh/mvmd/lib/hostapi"
	"github.com/garamsh/mvmd/lib/identity"
)

// Deps is what the server reads and acts through.
type Deps struct {
	Runtime mvmd.Runtime
	// ClientCAFile is the pool of authorities hostd trusts its callers through (--client-ca), whose
	// expiry GET /v1/host reports (naru ADR 0121); empty reports none.
	ClientCAFile string
	// RefreshedCAFile is the agent's store of the re-signings of those authorities (naru ADR 0122),
	// whose ends GET /v1/host reports with theirs; empty or absent adds none.
	RefreshedCAFile string
	// HostFile is the file init writes from spec.host: the region and labels /v1/host reports. It is
	// read on every request, so an apply that changes spec.host shows with no restart.
	HostFile string
	// InitFile is the file init writes with the version it runs, its slot and the last upgrade, which
	// /v1/host reports. A file that is absent is reported as no information.
	InitFile string
	// MachineGateway is the gateway of the Machines' network, an address of the prefix mvmd gives
	// their addresses from. mvmd's API does not report it, and an OS-form microVM's seed names it.
	// Invalid means unset, and an OS-form request is then refused.
	MachineGateway netip.Addr
	// ForbiddenPrefixes are the prefixes no microVM of the host reaches, --forbidden-prefix, each
	// masked: a create or a resume whose egress rule overlaps one is 422 egress-forbidden, and GET
	// /v1/host reports them (ADR 0088). The host's firewall drops a Machine's packets to them.
	ForbiddenPrefixes []netip.Prefix
	// MachineLimits are the egress limits the host's firewall holds its Machines to, which GET /v1/host
	// reports (ADR 0105); nil on a host that writes no table inet naru.
	MachineLimits *hostapi.MachineLimits
	// EgressStops are the stops the host made of its Machines for their egress tries (ADR 0107), which
	// a microVM reports as hostStop while it does not run; nil on a host that writes no table inet naru.
	EgressStops *egresslimit.Stops
	// Networks holds the host's virtual networks and the tunnel's peers. Nil means the host was
	// started without them: the calls that need them are 501, and a microVM is created on none.
	Networks Networks
	// Exposures holds the host's leases on LAN addresses (naru ADR 0085). Nil means the host was started
	// without a LAN interface: the calls that need it are 501.
	Exposures Exposures
	// LANInterface is the interface the host announces exposed addresses on, as /v1/host reports it.
	LANInterface string
	// ProxyHealthy asks the host's mvm-proxy whether it answers its health check, which /v1/host
	// reports for a proxy exposure's candidacy (naru ADR 0112 item 8). Nil means the host runs no proxy.
	ProxyHealthy func(ctx context.Context) bool
	// Egress is the host's egress gateway (naru ADR 0081), made with --machine-gateway: an image-form
	// microVM on no network leaves through it alone. Nil means the host has none, and a create or a
	// resume of such a microVM is 501.
	Egress *hostegress.Gateway
	// HostRoots is the file of the host's trusted roots, which the bundle a Machine's CA is given in
	// also holds (naru ADR 0081 item 13). Empty puts the CA alone in the bundle.
	HostRoots string
	// Routes is where the host hands orch's routing table to its mvm-proxy. Nil means the host
	// runs no proxy: PUT /v1/routes is 501.
	Routes *Routes
	// Virtualization is the value of hostapi.LabelVirtualization /v1/host reports, read once at
	// start; empty reports no such label.
	Virtualization string
	Log            *slog.Logger
	// Metrics is the registry the host API's metrics are registered on, made once by the composition site.
	Metrics prometheus.Registerer
	// Revocations is the list the listener checks clients against; its age and last fetch error are
	// exposed as metrics. Nil means no revocation is checked.
	Revocations *identity.RevocationList
	// LeaderTokenFile keeps the highest leader token orch has sent (naru ADR 0071). Empty keeps it in
	// memory only.
	LeaderTokenFile string
	// Identity is the pair the host reports to orch with. Nil means the host has no orch to enroll
	// with, and PUT /v1/identity answers 409.
	Identity Identity
	// Serving is the pair the API presents; PUT /v1/identity replaces it with the same pair. Nil leaves it alone.
	Serving *Serving
	// HostID is what a reset must confirm; ResetMarker is the file a reset leaves for init and
	// Reboot restarts the host so that init carries it out (naru ADR 0082). Any unset means the host
	// was started without a reset: the call is 501.
	HostID      string
	ResetMarker string
	Reboot      func() error
	// CheckPair returns identity.ErrRevoked, or another error when it cannot tell, if the pair that
	// serves once a reset of scope all has blanked the data disk is revoked: the pair of the
	// configuration, as the stored pair is on the disk it blanks. Nil means no check is made.
	CheckPair func(context.Context) error
	// Signer is what a reset knows of the signer the host runs (naru ADR 0129). Nil is a host that runs
	// none.
	Signer *SignerNode
	// Importer fetches a disk from another host's export. Nil means the host cannot: POST
	// /v1/disks/import is 501.
	Importer *Importer
	// Now is the clock a grant's life is read on; nil is time.Now.
	Now func() time.Time
	// StreamIdle is how long a disk's stream between hosts may not move before it is ended; 0 is
	// 2 minutes.
	StreamIdle time.Duration
	// MinStreamRate is the slowest, in bytes a second, a disk's stream may go on average; 0 is 1 MiB.
	MinStreamRate uint64
	// Transfers bounds each of the exports reading a disk, the fetches served and the imports the host
	// runs at once; 0 is 2.
	Transfers int
	// SingleHost is a host that serves the Machine API itself and has no orch (naru ADR 0146 item 2):
	// a certificate of orch's role is refused.
	SingleHost bool
}

// Server is the host API.
type Server struct {
	deps     Deps
	requests *prometheus.CounterVec
	tokens   leaderTokens
	grants   grants
	// reading, fetching and importing bound the disk transfers the host runs at once.
	reading, fetching, importing slots
	// secretsTaken is the revision of the last set of secrets the egress gateway took, held in
	// memory as the values are; secretsMu orders the sets.
	secretsMu    sync.Mutex
	secretsTaken int64
}

// New returns a Server, whose metrics are registered on deps.Metrics.
func New(deps Deps) *Server {
	return &Server{deps: deps, requests: newMetrics(deps.Metrics, deps.Runtime, deps.Revocations, deps.Log), tokens: leaderTokens{path: deps.LeaderTokenFile}}
}

// Handler returns the routes behind the middleware: a panic is answered with 500, each request is
// logged once, and the client's role is checked before any route runs. A request that is not a GET
// needs the provisioner role, and a GET the reader's, which a provisioner has too, but for the read
// of a guest's file, which needs the provisioner's. A change that
// carries a leader token is refused when the token is lower than the highest seen.
func (s *Server) Handler() http.Handler {
	return s.recovering(s.logged(s.authorised(s.leaderToken(s.routes()))))
}

// routes are the host API's operations, with no middleware.
func (s *Server) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/host", s.getHost)
	mux.HandleFunc("POST /v1/microvms", s.createMicroVM)
	mux.HandleFunc("GET /v1/microvms", s.listMicroVMs)
	mux.HandleFunc("GET /v1/microvms/{name}", s.getMicroVM)
	mux.HandleFunc("DELETE /v1/microvms/{name}", s.deleteMicroVM)
	mux.HandleFunc("POST /v1/microvms/{name}/stop", s.stopMicroVM)
	mux.HandleFunc("POST /v1/microvms/{name}/start", s.startMicroVM)
	mux.HandleFunc("POST /v1/microvms/{name}/fence", s.renewFence)
	mux.HandleFunc("GET /v1/microvms/{name}/fence", s.getFence)
	mux.HandleFunc("POST /v1/microvms/{name}/snapshot", s.snapshotMicroVM)
	mux.HandleFunc("POST /v1/microvms/{name}/exec", s.execMicroVM)
	mux.HandleFunc("PUT /v1/microvms/{name}/execs/{id}", s.putExecSession)
	mux.HandleFunc("GET /v1/microvms/{name}/execs/{id}/output", s.getExecOutput)
	mux.HandleFunc("POST /v1/microvms/{name}/execs/{id}/input", s.postExecInput)
	mux.HandleFunc("POST /v1/microvms/{name}/execs/{id}/signal", s.postExecSignal)
	mux.HandleFunc("GET /v1/microvms/{name}/files", s.readFile)
	mux.HandleFunc("PUT /v1/microvms/{name}/files", s.writeFile)
	mux.HandleFunc("GET /v1/snapshots", s.listSnapshots)
	mux.HandleFunc("GET /v1/snapshots/{name}", s.getSnapshot)
	mux.HandleFunc("DELETE /v1/snapshots/{name}", s.deleteSnapshot)
	mux.HandleFunc("POST /v1/snapshots/{name}/resume", s.resumeSnapshot)
	mux.HandleFunc("POST /v1/microvms/{name}/disks/{disk}/snapshot", s.snapshotDisk)
	mux.HandleFunc("GET /v1/disk-snapshots", s.listDiskSnapshots)
	mux.HandleFunc("DELETE /v1/disk-snapshots/{name}", s.deleteDiskSnapshot)
	mux.HandleFunc("POST /v1/disks/{name}/export", s.exportDisk)
	mux.HandleFunc("GET "+hostapi.ExportPathPrefix+"{grant}", s.fetchExport)
	mux.HandleFunc("POST /v1/disks/import", s.importDisk)
	mux.HandleFunc("PUT /v1/networks/{name}", s.putNetwork)
	mux.HandleFunc("GET /v1/networks", s.listNetworks)
	mux.HandleFunc("GET /v1/networks/{name}", s.getNetwork)
	mux.HandleFunc("DELETE /v1/networks/{name}", s.deleteNetwork)
	mux.HandleFunc("PUT /v1/routes", s.putRoutes)
	mux.HandleFunc("PUT /v1/egress/secrets", s.putGatewaySecrets)
	mux.HandleFunc("GET /v1/egress/records", s.getEgressRecords)
	mux.HandleFunc("PUT /v1/peers", s.putPeers)
	mux.HandleFunc("GET /v1/peers", s.getPeers)
	mux.HandleFunc("GET /v1/tunnel", s.getTunnel)
	mux.HandleFunc("PUT /v1/identity", s.putIdentity)
	s.routeBootSets(mux)
	s.routeExposures(mux)
	s.routeReset(mux)
	return mux
}

// authorised answers 403 to a client whose role does not cover the method, or the read of a guest's
// file. The fetch of an export is the handler's to check: a host's certificate, which has no role
// here, is the one that reaches it.
func (s *Server) authorised(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		need := Reader
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, hostapi.ExportPathPrefix):
			need = None
		case r.Method != http.MethodGet && r.Method != http.MethodHead || guestRead(r):
			need = Provisioner
		}
		cert := clientCertificate(r)
		if s.deps.SingleHost && isOrch(cert) {
			writeJSON(w, http.StatusForbidden, hostapi.ErrorBody{Error: "this host serves the Machine API itself in single-host mode and takes no orch"})
			return
		}
		if roleOf(cert) < need {
			writeJSON(w, http.StatusForbidden, hostapi.ErrorBody{Error: "the client certificate's role does not allow this request"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) recovering(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				s.deps.Log.Error("host API handler panicked", "method", r.Method, "path", loggedPath(r), "panic", v)
				writeJSON(w, http.StatusInternalServerError, hostapi.ErrorBody{Error: "internal error"})
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// logged logs each request when it ends: method, path, status, the client's subject and a trace_id
// made for it, and counts it by route and status. Bodies are never logged.
func (s *Server) logged(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		start := time.Now()
		defer func() {
			s.observe(r.Pattern, rec.status)
			s.deps.Log.Info("host API request", "trace_id", traceID(), "method", r.Method, "path", loggedPath(r),
				"status", rec.status, "subject", clientCertificate(r).Subject.String(), "duration", time.Since(start).String())
		}()
		next.ServeHTTP(rec, r)
	})
}

// loggedPath is the request's path as a log may hold it: an export's fetch names its grant, which
// the log names by the first 8 hex digits of its SHA-256 only.
func loggedPath(r *http.Request) string {
	if g, ok := strings.CutPrefix(r.URL.Path, hostapi.ExportPathPrefix); ok {
		return hostapi.ExportPathPrefix + grantTag(g)
	}
	return r.URL.Path
}

func traceID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// DrainTimeout is how long Serve waits for the requests in flight after its context ends, before
// it closes their connections. A create or a delete may take up to callTimeout, so a stop signal
// that is followed by a kill leaves one that the drain could not finish.
const DrainTimeout = 30 * time.Second

// Serve serves the API on ln until ctx ends, and then drains: it closes ln, so a new connection is
// refused, lets the requests in flight finish for up to DrainTimeout and returns nil. An error of
// the listener before that is returned. A refused handshake is not logged: it would fill the
// console for anyone who can reach the port.
func (s *Server) Serve(ctx context.Context, ln net.Listener, conf *tls.Config) error {
	return s.ServeHandler(ctx, ln, conf, s.Handler())
}

// ServeHandler is Serve for the routes h, such as MaintenanceHandler's.
func (s *Server) ServeHandler(ctx context.Context, ln net.Listener, conf *tls.Config, h http.Handler) error {
	srv := &http.Server{
		Handler: h, ReadHeaderTimeout: 10 * time.Second, TLSConfig: conf,
		ErrorLog: log.New(io.Discard, "", 0),
	}
	done := make(chan error, 1)
	go func() {
		<-ctx.Done()
		drain, cancel := context.WithTimeout(context.Background(), DrainTimeout)
		defer cancel()
		err := srv.Shutdown(drain)
		if err != nil {
			_ = srv.Close()
		}
		done <- err
	}()
	if err := srv.ServeTLS(ln, "", ""); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return <-done
}
