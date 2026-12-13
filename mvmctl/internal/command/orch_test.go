package command_test

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/identity"
	"github.com/garamsh/mvmd/lib/machineapi"
	"github.com/garamsh/mvmd/lib/orchapi"
	"github.com/garamsh/mvmd/lib/sealed"
)

// fakeOrch records what mvmctl sends and answers the endpoints it calls.
type fakeOrch struct {
	srv     *httptest.Server
	mu      sync.Mutex
	pending []orchapi.Pending
	hosts   []orchapi.Host
	admits  []orchapi.AdmitRequest
	revoked []string
	groups  []orchapi.GroupSpec
	deleted []string
	// removed are the hosts DELETE /v1/hosts/{id} was called for, and profile the last host profile put.
	removed []string
	profile []byte
	// drains are the calls "drain <id>" and "undrain <id>", in order, and grants "grant <id>" and
	// "revoke <id>".
	drains, grants []string
	// callers are the grants PUT /v1/callers/{name} carried, in order.
	callers []orchapi.Caller
	// postedKeys are the PEMs every POST /v1/gateway-keys carried, a refused one included,
	// gatewayKeys those it took, and deletedKeys the IDs deleted.
	postedKeys, gatewayKeys, deletedKeys []string
	// machines are what the Machine reads answer, and moves each move sent: "move <caller>/<name>"
	// with its request, or "cancel <caller>/<name>".
	machines []orchapi.Machine
	moves    []sentMove
	// abandons are the hosts and requests POST /v1/hosts/{id}/abandon carried, abandoned what GET
	// /v1/machines/abandoned-volumes answers, and deletedVolumes each delete's path after /v1/machines/.
	abandons       []sentAbandon
	abandoned      []orchapi.AbandonedVolumes
	deletedVolumes []string
	// networks and deletedNetworks are what the network commands sent.
	networks []sentNetwork
	// pools and deletedPools are what the address-pool commands sent, and releasedExposures the "<network>/<id>" of
	// each exposure delete.
	pools             []sentPool
	deletedPools      []string
	releasedExposures []string
	deletedNetworks   []string
	// declared is each "<network>/<id>" an exposure apply sent, with its spec.
	declared map[string]orchapi.ExposureSpec
	// proxies is each id a proxy exposure apply sent, with its spec, and releasedProxies the id of
	// each proxy exposure delete.
	proxies         map[string]orchapi.ProxyExposureSpec
	releasedProxies []string
	// restored is the body and the hash header of the last PUT /v1/restore, and restoreStatus the
	// status it is answered with (zero is 204). latest is what GET /v1/snapshots/latest returns.
	restored      []byte
	restoredSHA   string
	restoreStatus int
	latest        []byte
	// renewals are the bodies of the people renewals passed on, as sent.
	renewals [][]byte
}

// sentMove is a move as mvmctl sent it.
type sentMove struct {
	call string
	req  orchapi.MoveRequest
}

// sentAbandon is an abandonment as mvmctl sent it.
type sentAbandon struct {
	host string
	req  orchapi.AbandonRequest
}

// sentPool is an address pool as a PUT carried it.
type sentPool struct {
	name string
	spec orchapi.AddressPoolSpec
}

// sentNetwork is a network as a PUT carried it.
type sentNetwork struct {
	name string
	spec orchapi.NetworkSpec
}

func (f *fakeOrch) lastAdmit(t *testing.T) orchapi.AdmitRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Len(t, f.admits, 1)
	return f.admits[0]
}

func newFakeOrch(t *testing.T, pending ...orchapi.Pending) *fakeOrch {
	t.Helper()
	f := &fakeOrch{pending: pending}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/hosts", func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(f.hosts) })
	mux.HandleFunc("GET /v1/pending", func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(f.pending) })
	mux.HandleFunc("POST /v1/people/renew", func(w http.ResponseWriter, r *http.Request) {
		signed, _ := io.ReadAll(r.Body)
		_, body, err := identity.ReadRequest(signed)
		cert, certErr := identity.RequestCertificate(signed)
		if err != nil || certErr != nil {
			http.Error(w, "not a signed request", http.StatusBadRequest)
			return
		}
		var req identity.PersonRenewal
		_ = json.Unmarshal(body, &req)
		csr, err := x509.ParseCertificateRequest(req.CSR)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.renewals = append(f.renewals, signed)
		f.mu.Unlock()
		role, _ := identity.RoleOf(cert)
		issued := issueFrom(t, caOf(t), cert.Subject.CommonName, role, csr.PublicKey)
		_ = json.NewEncoder(w).Encode(identity.Issued{Certificate: issued.Raw, Serial: identity.SerialOf(issued), NotAfter: issued.NotAfter})
	})
	mux.HandleFunc("POST /v1/admit", func(w http.ResponseWriter, r *http.Request) {
		var req orchapi.AdmitRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.admits = append(f.admits, req)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(orchapi.Host{ID: req.HostID, Region: req.Region, Labels: req.Labels})
	})
	mux.HandleFunc("POST /v1/enrollment-keys", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(orchapi.EnrollmentKey{ID: "0123456789abcdef", Secret: "naru-ek-shown-once", ExpiresAt: time.Now().Add(time.Hour)})
	})
	mux.HandleFunc("DELETE /v1/enrollment-keys/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.revoked = append(f.revoked, r.PathValue("id"))
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT /v1/groups/{name}", func(w http.ResponseWriter, r *http.Request) {
		var spec orchapi.GroupSpec
		if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.groups = append(f.groups, spec)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(orchapi.Group{Spec: spec, Hash: "h1", Observed: true, Members: []orchapi.GroupMember{}})
	})
	mux.HandleFunc("GET /v1/groups", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]orchapi.Group{{Spec: orchapi.GroupSpec{Name: "web", Region: "kr-seoul", Count: 2}, Members: []orchapi.GroupMember{{ID: "web-1", Phase: orchapi.PhaseRunning}, {ID: "web-2", Phase: orchapi.PhasePending}}},
			{Spec: orchapi.GroupSpec{Name: "stuck", Region: "kr-seoul", Count: 1}, Members: []orchapi.GroupMember{}, Hold: &orchapi.GroupHold{Time: time.Unix(1000, 0).UTC(), Message: "no host can take it"}}})
	})
	mux.HandleFunc("GET /v1/events", func(w http.ResponseWriter, _ *http.Request) {
		at := time.Unix(1000, 0).UTC()
		_ = json.NewEncoder(w).Encode([]orchapi.Event{
			{Time: at, Type: "group.applied", Subject: "stuck", Detail: map[string]string{"by": "alice"}},
			{Time: at.Add(time.Minute), Type: "host.admitted", Subject: "h-1"},
			{Time: at.Add(2 * time.Minute), Type: "group.hold", Subject: "stuck", Detail: map[string]string{"group": "stuck", "message": "no host can take it"}},
			{Time: at.Add(3 * time.Minute), Type: "group.create", Subject: "web-1", Detail: map[string]string{"group": "web", "host": "h-1"}},
		})
	})
	mux.HandleFunc("GET /v1/groups/{name}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("name") == "stuck" {
			_ = json.NewEncoder(w).Encode(orchapi.Group{Spec: orchapi.GroupSpec{Name: "stuck", Region: "kr-seoul", Count: 1}, Hash: "h1", Observed: true, Members: []orchapi.GroupMember{}, Hold: &orchapi.GroupHold{Time: time.Unix(1000, 0).UTC(), Message: "no host can take it"}})
			return
		}
		_ = json.NewEncoder(w).Encode(orchapi.Group{Spec: orchapi.GroupSpec{Name: r.PathValue("name"), Region: "kr-seoul", Count: 1}, Hash: "h1", Observed: true, Members: []orchapi.GroupMember{{ID: "web-1", Host: "host-a", TemplateHash: "h1", Phase: orchapi.PhaseRunning}}})
	})
	mux.HandleFunc("DELETE /v1/groups/{name}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.deleted = append(f.deleted, r.PathValue("name"))
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT /v1/networks/{name}", func(w http.ResponseWriter, r *http.Request) {
		var spec orchapi.NetworkSpec
		if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.networks = append(f.networks, sentNetwork{r.PathValue("name"), spec})
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(orchapi.Network{Name: r.PathValue("name"), Prefix: spec.Prefix, APIEndpoint: spec.APIEndpoint})
	})
	mux.HandleFunc("PUT /v1/address-pools/{name}", func(w http.ResponseWriter, r *http.Request) {
		var spec orchapi.AddressPoolSpec
		if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.pools = append(f.pools, sentPool{r.PathValue("name"), spec})
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(orchapi.AddressPool{Name: r.PathValue("name"), CIDRs: spec.CIDRs, Networks: spec.Networks})
	})
	mux.HandleFunc("GET /v1/address-pools", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]orchapi.AddressPool{{Name: "lan", CIDRs: []string{"192.168.0.80/29"}, Networks: []string{"lab"}}})
	})
	mux.HandleFunc("PUT /v1/proxy-exposures/{id}", func(w http.ResponseWriter, r *http.Request) {
		var spec orchapi.ProxyExposureSpec
		if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		if f.proxies == nil {
			f.proxies = map[string]orchapi.ProxyExposureSpec{}
		}
		f.proxies[r.PathValue("id")] = spec
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(orchapi.ProxyExposure{ID: r.PathValue("id"), Pool: spec.Pool, Address: spec.RequestedAddress, Ports: spec.Ports, Phase: orchapi.ExposurePending})
	})
	mux.HandleFunc("GET /v1/proxy-exposures/{id}", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(orchapi.ProxyExposure{ID: r.PathValue("id"), Pool: "edge", Address: "192.168.1.80", Ports: []int{443}, Host: "h1", Phase: orchapi.ExposureAnnounced})
	})
	mux.HandleFunc("GET /v1/proxy-exposures", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]orchapi.ProxyExposure{{ID: "web", Pool: "edge", Address: "192.168.1.80", Ports: []int{443, 80}, Host: "h1", Phase: orchapi.ExposureAnnounced}})
	})
	mux.HandleFunc("DELETE /v1/proxy-exposures/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.releasedProxies = append(f.releasedProxies, r.PathValue("id"))
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("DELETE /v1/address-pools/{name}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.deletedPools = append(f.deletedPools, r.PathValue("name"))
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /v1/exposures", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]orchapi.Exposure{{ID: "d.web.0a1b2c3d", Network: "lab", Owner: orchapi.OwnerOperator, Address: "192.168.0.80", Host: "h1", Phase: orchapi.ExposureAnnounced}})
	})
	mux.HandleFunc("PUT /v1/networks/{name}/exposures/{id}", func(w http.ResponseWriter, r *http.Request) {
		var spec orchapi.ExposureSpec
		if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		if f.declared == nil {
			f.declared = map[string]orchapi.ExposureSpec{}
		}
		f.declared[r.PathValue("name")+"/"+r.PathValue("id")] = spec
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(orchapi.Exposure{ID: r.PathValue("id"), Network: r.PathValue("name"), Owner: orchapi.OwnerOperator, Address: spec.RequestedAddress, Phase: orchapi.ExposurePending})
	})
	mux.HandleFunc("GET /v1/networks/{name}/exposures/{id}", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(orchapi.Exposure{ID: r.PathValue("id"), Network: r.PathValue("name"), Owner: orchapi.OwnerOperator, Address: "192.168.0.112", Phase: orchapi.ExposureAnnounced})
	})
	mux.HandleFunc("DELETE /v1/networks/{name}/exposures/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.releasedExposures = append(f.releasedExposures, r.PathValue("name")+"/"+r.PathValue("id"))
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /v1/networks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]orchapi.Network{{Name: "edge", Prefix: "10.8.0.0/24"}, {Name: "lab", Prefix: "10.9.0.0/24", APIEndpoint: "10.9.0.2"}})
	})
	mux.HandleFunc("GET /v1/networks/{name}", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(orchapi.Network{Name: r.PathValue("name"), Prefix: "10.9.0.0/24", APIEndpoint: "10.9.0.2"})
	})
	mux.HandleFunc("DELETE /v1/networks/{name}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.deletedNetworks = append(f.deletedNetworks, r.PathValue("name"))
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT /v1/restore", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.restored, f.restoredSHA = body, r.Header.Get(orchapi.HeaderSnapshotSHA256)
		status := f.restoreStatus
		f.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(orchapi.Error{Message: "this member is not waiting for a restore"})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /v1/snapshot", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(orchapi.SnapshotResult{File: "etcd-1.snap.sealed", Size: int64(len(f.latest))})
	})
	mux.HandleFunc("GET /v1/snapshots/latest", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(f.latest)
	})
	mux.HandleFunc("DELETE /v1/hosts/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.removed = append(f.removed, r.PathValue("id"))
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT /v1/profile", func(w http.ResponseWriter, r *http.Request) {
		var req orchapi.HostProfile
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.profile = req.Profile
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /v1/profile", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(orchapi.HostProfile{Profile: f.profile})
	})
	for _, verb := range []string{"drain", "undrain"} {
		mux.HandleFunc("POST /v1/hosts/{id}/"+verb, func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			f.drains = append(f.drains, verb+" "+r.PathValue("id"))
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(orchapi.Host{ID: r.PathValue("id"), Draining: verb == "drain"})
		})
	}
	mux.HandleFunc("POST /v1/hosts/{id}/abandon", func(w http.ResponseWriter, r *http.Request) {
		var req orchapi.AbandonRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.abandons = append(f.abandons, sentAbandon{host: r.PathValue("id"), req: req})
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(orchapi.Host{ID: r.PathValue("id"), Abandonment: &orchapi.HostAbandonment{
			By: "alice", Fenced: req.Fenced, Revocation: orchapi.HostRevocation{Error: "signer unreachable"},
		}})
	})
	mux.HandleFunc("GET /v1/machines/abandoned-volumes", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(f.abandoned)
	})
	mux.HandleFunc("DELETE /v1/machines/{caller}/{name}/abandoned-volumes/{host}/{epoch}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.deletedVolumes = append(f.deletedVolumes, r.PathValue("caller")+"/"+r.PathValue("name")+"/"+r.PathValue("host")+"/"+r.PathValue("epoch"))
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	for method, verb := range map[string]string{"POST": "grant", "DELETE": "revoke"} {
		mux.HandleFunc(method+" /v1/hosts/{id}/proxy", func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			f.grants = append(f.grants, verb+" "+r.PathValue("id"))
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(orchapi.Host{ID: r.PathValue("id"), Proxy: verb == "grant"})
		})
	}
	mux.HandleFunc("POST /v1/gateway-keys", func(w http.ResponseWriter, r *http.Request) {
		var spec orchapi.GatewayKeySpec
		if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.postedKeys = append(f.postedKeys, spec.PEM)
		f.mu.Unlock()
		pub, err := sealed.ParsePublicKey([]byte(spec.PEM))
		if err != nil {
			http.Error(w, `{"error":"publicKey: not a key"}`, http.StatusUnprocessableEntity)
			return
		}
		f.mu.Lock()
		f.gatewayKeys = append(f.gatewayKeys, spec.PEM)
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(machineapi.NewGatewayKey(pub))
	})
	mux.HandleFunc("GET /v1/gateway-keys", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		out := []machineapi.GatewayKey{}
		for _, p := range f.gatewayKeys {
			pub, _ := sealed.ParsePublicKey([]byte(p))
			out = append(out, machineapi.NewGatewayKey(pub))
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("DELETE /v1/gateway-keys/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") == "in-use" {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(orchapi.Error{Message: "a secret is sealed to the gateway key", Code: orchapi.CodeGatewayKeyInUse})
			return
		}
		f.mu.Lock()
		f.deletedKeys = append(f.deletedKeys, r.PathValue("id"))
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT /v1/callers/{name}", func(w http.ResponseWriter, r *http.Request) {
		var spec orchapi.CallerSpec
		if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		c := orchapi.Caller{Name: r.PathValue("name"), AliasDomains: spec.AliasDomains}
		f.mu.Lock()
		f.callers = append(f.callers, c)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(c)
	})
	mux.HandleFunc("GET /v1/machines", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(f.machines)
	})
	mux.HandleFunc("GET /v1/machines/{caller}/{name}", func(w http.ResponseWriter, r *http.Request) {
		if m, ok := f.machine(w, r); ok {
			_ = json.NewEncoder(w).Encode(m)
		}
	})
	mux.HandleFunc("POST /v1/machines/{caller}/{name}/move", func(w http.ResponseWriter, r *http.Request) {
		var req orchapi.MoveRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		m, ok := f.machine(w, r)
		if !ok {
			return
		}
		f.mu.Lock()
		f.moves = append(f.moves, sentMove{call: "move " + m.Caller + "/" + m.Name, req: req})
		f.mu.Unlock()
		m.Move = &orchapi.MachineMove{By: "alice", Step: orchapi.MoveRequested, Source: m.Binding.Host, Shape: req.Shape, AbandonVolumes: req.AbandonVolumes}
		_ = json.NewEncoder(w).Encode(m)
	})
	mux.HandleFunc("DELETE /v1/machines/{caller}/{name}/move", func(w http.ResponseWriter, r *http.Request) {
		m, ok := f.machine(w, r)
		if !ok {
			return
		}
		f.mu.Lock()
		f.moves = append(f.moves, sentMove{call: "cancel " + m.Caller + "/" + m.Name})
		f.mu.Unlock()
		m.Move = &orchapi.MachineMove{By: "alice", Step: orchapi.MoveStopped, Source: m.Binding.Host, Target: "h-b", Cancelled: true}
		_ = json.NewEncoder(w).Encode(m)
	})
	f.srv = httptest.NewTLSServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// machine is the Machine the request's path names, or a 404 written.
func (f *fakeOrch) machine(w http.ResponseWriter, r *http.Request) (orchapi.Machine, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.machines {
		if m.Caller == r.PathValue("caller") && m.Name == r.PathValue("name") {
			return m, true
		}
	}
	w.WriteHeader(http.StatusNotFound)
	_ = json.NewEncoder(w).Encode(orchapi.Error{Message: "not found: no Machine " + r.PathValue("caller") + "/" + r.PathValue("name")})
	return orchapi.Machine{}, false
}

// operator is a throwaway authority and an operator it issued a certificate to, with the person
// file and passphrase file mvmctl reads.
type operator struct {
	pool                         *x509.CertPool
	person, passphrase, orchAuth string
}

func newOperator(t *testing.T, f *fakeOrch, role string) operator {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	ca, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "alice", OrganizationalUnit: []string{role}},
		// A year, as the signer issues, so a command prints no warning that it is due to renew.
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(1, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	dir := t.TempDir()
	pass := filepath.Join(dir, "pass")
	require.NoError(t, os.WriteFile(pass, []byte("correct horse\n"), 0o600))
	enc, err := identity.EncryptPerson("correct horse", identity.Person{Key: key, Cert: cert})
	require.NoError(t, err)
	person := filepath.Join(dir, "alice.person")
	require.NoError(t, os.WriteFile(person, enc, 0o600))
	orchCA := filepath.Join(dir, "orch-ca.pem")
	require.NoError(t, os.WriteFile(orchCA, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.srv.Certificate().Raw}), 0o644))
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return operator{pool: pool, person: person, passphrase: pass, orchAuth: orchCA}
}

func (o operator) args(f *fakeOrch, cmd ...string) []string {
	return append(cmd, "--orch-url", f.srv.URL, "--orch-ca", o.orchAuth, "--identity", o.person, "--passphrase-file", o.passphrase)
}

func hostKey(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	require.NoError(t, err)
	return der
}

func pendingHost(id string, pub []byte) orchapi.Pending {
	return orchapi.Pending{HostID: id, Code: identity.PairingCode(pub), PublicKey: pub, Address: "10.0.0.5:7443", FirstSeen: time.Now()}
}

func TestHostAdmit_SignsTheAdmissionOverTheKeyOrchHoldsAndPassesIt(t *testing.T) {
	pub := hostKey(t)
	f := newFakeOrch(t, pendingHost("host-a", pub))
	op := newOperator(t, f, "operator")

	out, err := run(t, op.args(f, "host", "admit", "host-a", "--code", identity.PairingCode(pub), "--region", "kr-seoul", "--label", "disk=nvme")...)
	require.NoError(t, err, out)

	req := f.lastAdmit(t)
	assert.Equal(t, "host-a", req.HostID)
	assert.Equal(t, identity.PairingCode(pub), req.Code)
	by, adm, err := identity.VerifyAdmission(req.Statement, op.pool, nil, time.Now())
	require.NoError(t, err, "the statement verifies under lib/identity")
	sum := sha256.Sum256(pub)
	assert.Equal(t, identity.RoleOperator, by.Role)
	assert.Equal(t, hex.EncodeToString(sum[:]), adm.HostKeySHA256)
	assert.Equal(t, "kr-seoul", adm.Region)
	assert.Equal(t, map[string]string{"disk": "nvme"}, adm.Labels)
}

func TestHostAdmit_AWrongCodeSignsNothing(t *testing.T) {
	pub := hostKey(t)
	f := newFakeOrch(t, pendingHost("host-a", pub))
	op := newOperator(t, f, "operator")

	other := identity.PairingCode(hostKey(t))
	out, err := run(t, op.args(f, "host", "admit", "host-a", "--code", other, "--region", "kr-seoul")...)
	require.Error(t, err)
	assert.Contains(t, out, "does not belong")
	assert.Empty(t, f.admits, "orch was never asked")

	// Control: the same command with the right code admits, in any case and without the hyphen.
	right := identity.PairingCode(pub)
	loose := right[:4] + right[5:]
	out, err = run(t, op.args(f, "host", "admit", "host-a", "--code", loose, "--region", "kr-seoul")...)
	require.NoError(t, err, out)
	assert.Len(t, f.admits, 1)
}

func TestHostAdmit_AHostThatIsNotPendingIsRefused(t *testing.T) {
	f := newFakeOrch(t, pendingHost("host-a", hostKey(t)))
	op := newOperator(t, f, "operator")
	out, err := run(t, op.args(f, "host", "admit", "host-z", "--code", "AAAA-AAAA", "--region", "kr-seoul")...)
	require.Error(t, err)
	assert.Contains(t, out, "not pending")
	assert.Empty(t, f.admits)
}

func TestHostPending_ListsTheCodes(t *testing.T) {
	pub := hostKey(t)
	f := newFakeOrch(t, pendingHost("host-a", pub))
	op := newOperator(t, f, "operator")
	out, err := run(t, op.args(f, "host", "pending")...)
	require.NoError(t, err, out)
	assert.Contains(t, out, "host-a")
	assert.Contains(t, out, identity.PairingCode(pub))
}

func TestEnrollKey_CreatePrintsTheSecretAndRevokeSendsTheID(t *testing.T) {
	f := newFakeOrch(t)
	op := newOperator(t, f, "operator")
	out, err := run(t, op.args(f, "enroll-key", "create", "--ttl", "1h")...)
	require.NoError(t, err, out)
	assert.Contains(t, out, "naru-ek-shown-once")

	out, err = run(t, op.args(f, "enroll-key", "revoke", "0123456789abcdef")...)
	require.NoError(t, err, out)
	assert.Equal(t, []string{"0123456789abcdef"}, f.revoked)
}

func TestTheOtherHostCommandIsStillTheHostAPIs(t *testing.T) {
	out, err := run(t, "host")
	require.Error(t, err)
	assert.Contains(t, out, "config", "host without a subcommand still wants the host API's client file")
}

func TestOrchInit_WritesTheRecoveryKeyEncryptedAndRefusesToReplaceIt(t *testing.T) {
	dir := t.TempDir()
	pass := filepath.Join(dir, "pass")
	require.NoError(t, os.WriteFile(pass, []byte("a long passphrase\n"), 0o600))
	out := filepath.Join(dir, "out")
	mustRun(t, "orch", "init", "--out-dir", out, "--passphrase-file", pass)

	st, err := os.Stat(filepath.Join(out, "recovery.key"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), st.Mode().Perm())
	enc, err := os.ReadFile(filepath.Join(out, "recovery.key"))
	require.NoError(t, err)
	_, err = identity.DecryptRecovery("a long passphrase", enc)
	require.NoError(t, err, "the passphrase opens it")
	_, err = identity.DecryptRecovery("not the passphrase", enc)
	require.Error(t, err)
	pubData, err := os.ReadFile(filepath.Join(out, "recovery.pub"))
	require.NoError(t, err)
	_, err = identity.ParseRecoveryPublic(pubData)
	require.NoError(t, err)

	text, err := run(t, "orch", "init", "--out-dir", out, "--passphrase-file", pass)
	require.Error(t, err, "a second key would orphan the backups")
	assert.Contains(t, text, "orphan")
}

func TestOrchRestore_OpensASealedSnapshotWithTheRecoveryKey(t *testing.T) {
	dir := t.TempDir()
	pass := filepath.Join(dir, "pass")
	require.NoError(t, os.WriteFile(pass, []byte("a long passphrase\n"), 0o600))
	mustRun(t, "orch", "init", "--out-dir", dir, "--passphrase-file", pass)
	pubData, err := os.ReadFile(filepath.Join(dir, "recovery.pub"))
	require.NoError(t, err)
	pub, err := identity.ParseRecoveryPublic(pubData)
	require.NoError(t, err)
	seal, err := pub.SealKey()
	require.NoError(t, err)
	sealed, err := identity.Seal(seal, []byte("the inventory"), []byte(orchapi.SnapshotInfo))
	require.NoError(t, err)
	snap := filepath.Join(dir, "etcd.snap.sealed")
	require.NoError(t, os.WriteFile(snap, sealed, 0o600))

	out := filepath.Join(dir, "etcd.db")
	mustRun(t, "orch", "restore", "--snapshot", snap, "--recovery-key", filepath.Join(dir, "recovery.key"), "--passphrase-file", pass, "--out", out)
	got, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.Equal(t, "the inventory", string(got))

	// A snapshot sealed under another purpose does not open, and nothing is written.
	other, err := identity.Seal(seal, []byte("x"), []byte("another purpose"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(snap, other, 0o600))
	out2 := filepath.Join(dir, "etcd2.db")
	_, err = run(t, "orch", "restore", "--snapshot", snap, "--recovery-key", filepath.Join(dir, "recovery.key"), "--passphrase-file", pass, "--out", out2)
	require.Error(t, err)
	_, err = os.Stat(out2)
	assert.True(t, os.IsNotExist(err))
}

// sealedSnapshot writes a recovery key in dir, encrypted under the passphrase in pass, and a sealed
// snapshot of plain, and returns the snapshot's path.
func sealedSnapshot(t *testing.T, dir, pass string, plain []byte) string {
	t.Helper()
	mustRun(t, "orch", "init", "--out-dir", dir, "--passphrase-file", pass)
	sealed, err := identity.Seal(sealKey(t, dir), plain, []byte(orchapi.SnapshotInfo))
	require.NoError(t, err)
	snap := filepath.Join(dir, "etcd.snap.sealed")
	require.NoError(t, os.WriteFile(snap, sealed, 0o600))
	return snap
}

func sealKey(t *testing.T, dir string) *ecdh.PublicKey {
	t.Helper()
	pubData, err := os.ReadFile(filepath.Join(dir, "recovery.pub"))
	require.NoError(t, err)
	pub, err := identity.ParseRecoveryPublic(pubData)
	require.NoError(t, err)
	seal, err := pub.SealKey()
	require.NoError(t, err)
	return seal
}

func TestOrchRestore_PushSendsThePlainSnapshotWithItsHashAndWritesNoFile(t *testing.T) {
	f := newFakeOrch(t)
	op := newOperator(t, f, "root")
	dir := t.TempDir()
	recPass := filepath.Join(dir, "recovery-pass")
	require.NoError(t, os.WriteFile(recPass, []byte("a long passphrase\n"), 0o600))
	plain := []byte("the etcd snapshot, plain")
	snap := sealedSnapshot(t, dir, recPass, plain)
	before, err := os.ReadDir(dir)
	require.NoError(t, err)

	out, err := run(t, "orch", "restore", "--snapshot", snap, "--recovery-key", filepath.Join(dir, "recovery.key"), "--passphrase-file", recPass,
		"--push", f.srv.URL, "--orch-ca", op.orchAuth, "--admin", op.person, "--admin-passphrase-file", op.passphrase)
	require.NoError(t, err, out)

	f.mu.Lock()
	defer f.mu.Unlock()
	assert.Equal(t, plain, f.restored, "orch got the plain snapshot, not the sealed one")
	sum := sha256.Sum256(plain)
	assert.Equal(t, hex.EncodeToString(sum[:]), f.restoredSHA)
	after, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, after, len(before), "the plain snapshot was written nowhere")
}

func TestOrchRestore_PushWithOutAlsoWritesThePlainSnapshot(t *testing.T) {
	f := newFakeOrch(t)
	op := newOperator(t, f, "root")
	dir := t.TempDir()
	// One passphrase file serves both keys: --admin-passphrase-file is left out.
	plain := []byte("the etcd snapshot, plain")
	snap := sealedSnapshot(t, dir, op.passphrase, plain)
	out := filepath.Join(dir, "etcd.db")

	_, err := run(t, "orch", "restore", "--snapshot", snap, "--recovery-key", filepath.Join(dir, "recovery.key"), "--passphrase-file", op.passphrase,
		"--out", out, "--push", f.srv.URL, "--orch-ca", op.orchAuth, "--admin", op.person)
	require.NoError(t, err)
	got, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.Equal(t, plain, got)
	f.mu.Lock()
	defer f.mu.Unlock()
	assert.Equal(t, plain, f.restored, "and the one passphrase file opened the person file too")
}

func TestOrchRestore_PushRefusals(t *testing.T) {
	f := newFakeOrch(t)
	op := newOperator(t, f, "root")
	dir := t.TempDir()
	snap := sealedSnapshot(t, dir, op.passphrase, []byte("the etcd snapshot, plain"))
	base := []string{"orch", "restore", "--snapshot", snap, "--recovery-key", filepath.Join(dir, "recovery.key"), "--passphrase-file", op.passphrase}
	push := []string{"--push", f.srv.URL, "--orch-ca", op.orchAuth, "--admin", op.person}

	_, err := run(t, base...)
	require.Error(t, err, "neither --out nor --push: the plain snapshot would go nowhere")
	_, err = run(t, append(append([]string{}, base...), "--push", f.srv.URL)...)
	require.ErrorContains(t, err, "orch-ca", "--push without the authority and the person file")

	f.mu.Lock()
	f.restoreStatus = http.StatusConflict
	f.mu.Unlock()
	_, err = run(t, append(append([]string{}, base...), push...)...)
	require.ErrorContains(t, err, "not waiting for a restore", "orch's refusal is the command's error")

	other, err := identity.Seal(sealKey(t, dir), []byte("x"), []byte("another purpose"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(snap, other, 0o600))
	f.mu.Lock()
	f.restored, f.restoreStatus = nil, 0
	f.mu.Unlock()
	_, err = run(t, append(append([]string{}, base...), push...)...)
	require.Error(t, err, "a snapshot that does not open is not sent")
	f.mu.Lock()
	defer f.mu.Unlock()
	assert.Nil(t, f.restored)
}

func TestOrchBackup_OutFetchesTheSealedSnapshot(t *testing.T) {
	f := newFakeOrch(t)
	op := newOperator(t, f, "root")
	f.latest = []byte("sealed bytes")
	out := filepath.Join(t.TempDir(), "latest.sealed")

	_, err := run(t, op.args(f, "orch", "backup")...)
	require.NoError(t, err)
	_, err = os.Stat(out)
	assert.True(t, os.IsNotExist(err), "without --out nothing is written")

	_, err = run(t, op.args(f, "orch", "backup", "--out", out)...)
	require.NoError(t, err)
	got, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.Equal(t, []byte("sealed bytes"), got)
}
