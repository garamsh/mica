package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"

	hostegress "github.com/garamsh/mvmd/host/internal/egress"
	"github.com/garamsh/mvmd/host/internal/mvmd"
	"github.com/garamsh/mvmd/lib/egressapi"
	"github.com/garamsh/mvmd/lib/hostapi"
	"github.com/garamsh/mvmd/lib/wire"
)

// The guest paths of the gateway's CA (naru ADR 0081 item 13): the CA alone, and the bundle of the CA
// and the host's trusted roots. Both are under a directory no request's file may name.
const (
	caDir      = "/etc/mvm-egress"
	caPath     = caDir + "/ca.pem"
	bundlePath = caDir + "/ca-bundle.pem"
	caFileMode = 0o644
)

// proxyVars name the gateway as a Machine's HTTP proxy (naru ADR 0081 item 5), and noProxyVars
// the gateway's address as one a client reaches without it, so that a request to the LLM listener
// goes there directly (ADR 0111); bundleVars point the common TLS clients at the bundle, and caVar
// Node.js at the CA alone, whose roots it adds to its own (item 13). hostd sets each one the
// request does not.
var (
	proxyVars   = []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"}
	noProxyVars = []string{"NO_PROXY", "no_proxy"}
	bundleVars  = []string{"SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "GIT_SSL_CAINFO"}
	caVar       = "NODE_EXTRA_CA_CERTS"
)

// addressTries bounds how many addresses a create with bindings asks mvmd for, each refused as
// another Machine's, before it fails.
const addressTries = 8

// errAddressIgnored is an mvmd that gave a Machine another address than the one it was asked for.
var errAddressIgnored = errors.New("the mvmd of this host does not take a requested address")

// errPrefixFull is a Machine prefix with no address left for a Machine with bindings.
var errPrefixFull = errors.New("the Machine prefix has no free address")

// gated reports whether the request's microVM leaves through the host's egress gateway: an
// image-form one on no network (naru ADR 0081 item 10). A network's member and an OS-form Node do
// not.
func gated(osForm bool, network string) bool { return !osForm && network == "" }

// checkGateway returns the fields of the request's gateway and files that the gateway or the guest
// would refuse: a gateway with a network or the OS form, which do not leave through it; one the
// gateway's own checks refuse; and a file under the directory the CA's files are written to.
func checkGateway(g *hostapi.Gateway, files []hostapi.File, osForm bool, network string) []string {
	var bad []string
	if g != nil && (!gated(osForm, network) || gatewayCheck(g) != nil) {
		bad = append(bad, "gateway")
	}
	if gated(osForm, network) {
		for i, f := range files {
			if f.Path == caDir || strings.HasPrefix(f.Path, caDir+"/") {
				bad = append(bad, fmt.Sprintf("files[%d]", i))
			}
		}
	}
	return bad
}

// gatewayCheck runs the gateway's checks of a table on one that holds the request's workspace
// alone, each secret it binds standing in with a host of its own, so that a malformed gateway is
// refused before anything is made.
func gatewayCheck(g *hostapi.Gateway) error {
	t := egressapi.Table{
		Listen:     netip.AddrFrom4([4]byte{192, 0, 2, 1}),
		Workspaces: []egressapi.Workspace{{ID: g.ID, Source: netip.AddrFrom4([4]byte{192, 0, 2, 2}), Hosts: g.Hosts, Bindings: bindings(g)}},
	}
	seen := map[egressapi.SecretRef]bool{}
	for _, b := range bindings(g) {
		if !seen[b.Secret] {
			seen[b.Secret] = true
			t.Secrets = append(t.Secrets, egressapi.Secret{SecretRef: b.Secret, Hosts: []string{"secret.invalid"}})
		}
	}
	_, err := t.Check()
	return err
}

// bindings are the gateway's bindings as the gateway's table holds them.
func bindings(g *hostapi.Gateway) []egressapi.Binding {
	var out []egressapi.Binding
	for _, b := range g.Bindings {
		out = append(out, egressapi.Binding{Placeholder: b.Placeholder, Secret: egressapi.SecretRef{Caller: b.Caller, Name: b.Secret}})
	}
	return out
}

// workspace is the request's gateway as hostd gives it to the gateway, from source.
func workspace(g *hostapi.Gateway, source netip.Addr) hostegress.Workspace {
	return hostegress.Workspace{ID: g.ID, Source: source, Hosts: g.Hosts, Bindings: bindings(g)}
}

// noEgress answers 501 to a request whose microVM would leave through a gateway the host has not.
func (s *Server) noEgress(w http.ResponseWriter) bool {
	if s.deps.Egress != nil {
		return false
	}
	writeJSON(w, http.StatusNotImplemented, hostapi.ErrorBody{Error: "this host was started with no --machine-gateway, so it has no egress gateway for a microVM on no network"})
	return true
}

// gatewayRule is the egress rule that admits a Machine to the gateway's ports, the proxy's and the
// LLM listener's, and no further port of the host (naru ADR 0081 item 1, ADR 0111 item 2).
func (s *Server) gatewayRule() mvmd.Rule {
	port := uint32(gatewayPort())
	llm, _ := strconv.ParseUint(wire.LLMPort, 10, 16)
	return mvmd.Rule{Prefix: netip.PrefixFrom(s.deps.Egress.Listen(), 32).String(), Protocol: "tcp",
		Ports: []hostapi.PortRange{{First: port, Last: port}, {First: uint32(llm), Last: uint32(llm)}}}
}

// withGatewayRule returns the policy with the gateway's rule added after the request's own, which
// stay direct exceptions (item 2).
func (s *Server) withGatewayRule(p mvmd.Policy) mvmd.Policy {
	p.Egress = append(slices.Clone(p.Egress), s.gatewayRule())
	return p
}

// gateThrough adds to the plan what routes its Machine through the gateway: the rule to its port
// and the proxy variables the request does not set.
func (s *Server) gateThrough(p *plan) {
	p.create.Policy = s.withGatewayRule(p.create.Policy)
	proxy := "http://" + netip.AddrPortFrom(s.deps.Egress.Listen(), gatewayPort()).String()
	p.create.Env = withDefaults(p.create.Env, proxyVars, proxy)
	p.create.Env = withDefaults(p.create.Env, noProxyVars, s.deps.Egress.Listen().String())
}

// gatewayPort is the port the gateway takes Machines' proxy connections on.
func gatewayPort() uint16 {
	port, _ := strconv.ParseUint(wire.EgressPort, 10, 16)
	return uint16(port)
}

// withDefaults returns env with each name of names that it does not set set to value.
func withDefaults(env map[string]string, names []string, value string) map[string]string {
	out := maps.Clone(env)
	if out == nil {
		out = map[string]string{}
	}
	for _, n := range names {
		if _, ok := out[n]; !ok {
			out[n] = value
		}
	}
	return out
}

// addAuthority adds to the create the CA the gateway made for the workspace id, as files and the
// variables that point at them, when it made one. The files must leave the request's own within
// mvmd's bounds, or the request is invalid.
func (s *Server) addAuthority(ctx context.Context, c *mvmd.Create, id string) error {
	ca, ok, err := s.deps.Egress.Authority(ctx, id)
	if err != nil || !ok {
		return err
	}
	bundle, err := s.bundle(ca)
	if err != nil {
		return err
	}
	files := append(slices.Clone(c.Files),
		hostapi.File{Path: caPath, Mode: caFileMode, Content: []byte(ca)},
		hostapi.File{Path: bundlePath, Mode: caFileMode, Content: []byte(bundle)})
	if len(checkFiles(files)) > 0 {
		return fmt.Errorf("%w: the files and the gateway's CA are more than %d files or %d bytes", mvmd.ErrInvalid, maxFiles, maxFilesContent)
	}
	c.Files = files
	c.Env = withAuthorityEnv(c.Env)
	return nil
}

// bundle returns the bundle of the CA ca and the host's trusted roots, the CA alone when the host
// names none.
func (s *Server) bundle(ca string) (string, error) {
	if s.deps.HostRoots == "" {
		return ca, nil
	}
	roots, err := os.ReadFile(s.deps.HostRoots)
	if err != nil {
		return "", fmt.Errorf("the host's trusted roots: %w", err)
	}
	return ca + "\n" + string(roots), nil
}

// refreshAuthority gives a Machine resumed from a snapshot the CA the gateway holds for its
// workspace id, in place of the one the snapshot's files hold: a gateway that did not hold the
// workspace made a new CA when the resume put it (#1005). A Machine whose snapshot has no CA file was
// never given one, and one whose workspace has no CA has no secret to intercept for; each is left as
// it is. The Machine's variables name the same two paths as before, so the files alone change.
func (s *Server) refreshAuthority(ctx context.Context, name, id string) error {
	ca, ok, err := s.deps.Egress.Authority(ctx, id)
	if err != nil {
		return gatewayError{err}
	}
	if !ok {
		return nil
	}
	var held bytes.Buffer
	err = s.deps.Runtime.ReadFile(ctx, name, caPath, func(b []byte) error {
		if held.Len()+len(b) > hostapi.MaxGuestBytes {
			return errTooLarge
		}
		held.Write(b)
		return nil
	})
	switch {
	case errors.Is(err, mvmd.ErrNotFound):
		return nil
	case err != nil && !errors.Is(err, errTooLarge):
		return err
	case err == nil && held.String() == ca:
		return nil
	}
	bundle, err := s.bundle(ca)
	if err != nil {
		return err
	}
	for path, content := range map[string]string{caPath: ca, bundlePath: bundle} {
		if err := s.deps.Runtime.WriteFile(ctx, name, path, strings.NewReader(content)); err != nil {
			return fmt.Errorf("give the resumed Machine its gateway's CA at %s: %w", path, err)
		}
	}
	return nil
}

// withAuthorityEnv returns env with the variables that point at the CA's files that it does not set.
func withAuthorityEnv(env map[string]string) map[string]string {
	return withDefaults(withDefaults(env, bundleVars, bundlePath), []string{caVar}, caPath)
}

// hasAuthority reports whether a Machine was given a CA of the gateway at its create.
func hasAuthority(m mvmd.Machine) bool {
	return slices.ContainsFunc(m.Files, func(f mvmd.FileInfo) bool { return f.Path == caPath })
}

// withoutAuthority returns mvmd's report of a Machine's files without the CA's, which a repeat does
// not compare: the bundle holds the host's roots as they were at the create.
func withoutAuthority(files []mvmd.FileInfo) []mvmd.FileInfo {
	return slices.DeleteFunc(slices.Clone(files), func(f mvmd.FileInfo) bool { return strings.HasPrefix(f.Path, caDir+"/") })
}

// sameGateway reports whether the workspace the gateway holds for a Machine, if any, is the
// request's gateway: a Machine's gateway is fixed at its create, as its network policy is.
func sameGateway(held hostegress.Workspace, ok bool, g *hostapi.Gateway) bool {
	if !ok || g == nil {
		return !ok && g == nil
	}
	want := workspace(g, held.Source)
	return held.ID == want.ID && slices.Equal(held.Hosts, want.Hosts) && slices.Equal(held.Bindings, want.Bindings)
}

// gatewayFail answers an error of the gateway: a secret the host was not given and a table the
// gateway refused are 409 gateway-refused, the rest 503, since the gateway does not answer.
func (s *Server) gatewayFail(w http.ResponseWriter, err error) {
	var e *egressapi.Error
	switch {
	case errors.Is(err, hostegress.ErrUnknownSecret), errors.As(err, &e) && e.Status == http.StatusBadRequest:
		writeJSON(w, http.StatusConflict, hostapi.ErrorBody{Error: err.Error(), Code: hostapi.CodeGatewayRefused})
	case errors.Is(err, mvmd.ErrInvalid):
		writeJSON(w, http.StatusUnprocessableEntity, hostapi.ErrorBody{Error: err.Error(), Fields: []string{"files"}})
	default:
		s.deps.Log.Error("the egress gateway failed a call", "err", err.Error())
		writeJSON(w, http.StatusServiceUnavailable, hostapi.ErrorBody{Error: "the host's egress gateway: " + err.Error()})
	}
}

// gatewayError marks an error of the gateway, so that createMicroVM answers it as one.
type gatewayError struct{ err error }

func (e gatewayError) Error() string { return e.err.Error() }
func (e gatewayError) Unwrap() error { return e.err }

// createLocked returns the CreateMachine of a request on no network, whose address mvmd chooses or
// hostd does, run alone among such creates and resumes on the host, so that no Machine is given an
// address whose workspace another create has put on the gateway (ADR 0098). A Machine of the same
// name made meanwhile by a concurrent request is a conflict, which the caller repeats. For a gated
// Machine whose gateway binds secrets, hostd chooses the address, puts the workspace there and adds
// the CA to the create before mvmd makes it; an address mvmd refuses as another Machine's is
// replaced by the next free one, addressTries times at most. Any other gated Machine's workspace is
// put at the address mvmd gave it, and a Machine with none vacates it. put is set once this request
// has put a workspace.
func (s *Server) createLocked(g *hostapi.Gateway, gate bool, put *bool) func(context.Context, mvmd.Create) (mvmd.Machine, error) {
	eg, rt := s.deps.Egress, s.deps.Runtime
	return func(ctx context.Context, c mvmd.Create) (m mvmd.Machine, err error) {
		err = eg.Serialise(func() error {
			if _, err := rt.InspectMachine(ctx, c.ID); err == nil {
				return fmt.Errorf("%w: a concurrent request made the microVM %s", mvmd.ErrConflict, c.ID)
			} else if !errors.Is(err, mvmd.ErrNotFound) {
				return err
			}
			if gate && g != nil && len(g.Bindings) > 0 {
				m, err = s.createBound(ctx, c, g, put)
				return err
			}
			// mvmd chooses the address, which may have been a Machine's whose workspace the gateway
			// still holds, if it refused the table without it.
			if err := eg.Settle(ctx); err != nil {
				return gatewayError{err}
			}
			if m, err = rt.CreateMachine(ctx, c); err != nil {
				return err
			}
			return s.claim(ctx, c.ID, gate, g, m, put)
		})
		return m, err
	}
}

// claim gives the gateway the workspace of the Machine m that mvmd chose the address of, or, for one
// with none, drops any other's workspace at that address. The caller holds Serialise.
func (s *Server) claim(ctx context.Context, name string, gate bool, g *hostapi.Gateway, m mvmd.Machine, put *bool) error {
	addr, ok := firstIPv4(m)
	if !ok {
		return errors.New("mvmd gave the Machine no IPv4 address")
	}
	if gate && g != nil {
		if err := s.deps.Egress.Put(ctx, name, workspace(g, addr)); err != nil {
			return gatewayError{err}
		}
		*put = true
		return nil
	}
	if err := s.deps.Egress.Vacate(ctx, name, addr); err != nil {
		return gatewayError{err}
	}
	return nil
}

// createBound makes a Machine whose gateway binds secrets at an address hostd chose, so that the
// gateway has made the workspace's CA, which the guest is given at its create, before the Machine
// boots (ADR 0098). The caller holds Serialise.
func (s *Server) createBound(ctx context.Context, c mvmd.Create, g *hostapi.Gateway, put *bool) (mvmd.Machine, error) {
	tried := map[netip.Addr]bool{}
	withCA := false
	for range addressTries {
		addr, err := s.freeAddress(ctx, tried)
		if err != nil {
			return mvmd.Machine{}, err
		}
		tried[addr] = true
		if err := s.deps.Egress.Put(ctx, c.ID, workspace(g, addr)); err != nil {
			return mvmd.Machine{}, gatewayError{err}
		}
		*put = true
		if !withCA {
			if err := s.addAuthority(ctx, &c, g.ID); err != nil {
				return mvmd.Machine{}, gatewayError{err}
			}
			withCA = true
		}
		c.RequestedIPv4 = addr.String()
		m, err := s.deps.Runtime.CreateMachine(ctx, c)
		if err == nil && !slices.Contains(m.Addresses, c.RequestedIPv4) {
			return m, fmt.Errorf("%w: mvmd gave the Machine %v and not the requested %s; %w", mvmd.ErrConflict, m.Addresses, c.RequestedIPv4, errAddressIgnored)
		}
		if !errors.Is(err, mvmd.ErrConflict) {
			return m, err
		}
	}
	return mvmd.Machine{}, fmt.Errorf("%w: mvmd refused %d addresses as other Machines'", mvmd.ErrUnavailable, addressTries)
}

// firstIPv4 is the first IPv4 address mvmd gave the Machine.
func firstIPv4(m mvmd.Machine) (netip.Addr, bool) {
	for _, a := range m.Addresses {
		if addr, err := netip.ParseAddr(a); err == nil && addr.Is4() {
			return addr, true
		}
	}
	return netip.Addr{}, false
}

// freeAddress returns the first IPv4 address of mvmd's Machine prefix that is no Machine's, no
// workspace's, not the gateway and not tried, the prefix's own and broadcast addresses aside.
func (s *Server) freeAddress(ctx context.Context, tried map[netip.Addr]bool) (netip.Addr, error) {
	info, err := s.deps.Runtime.Info(ctx)
	if err != nil {
		return netip.Addr{}, err
	}
	var prefix netip.Prefix
	for _, c := range info.MachinePrefixes {
		if pf, err := netip.ParsePrefix(c); err == nil && pf.Addr().Is4() {
			prefix = pf.Masked()
			break
		}
	}
	if !prefix.IsValid() {
		return netip.Addr{}, fmt.Errorf("%w: mvmd reports no IPv4 Machine prefix", mvmd.ErrUnavailable)
	}
	ms, err := s.deps.Runtime.ListMachines(ctx)
	if err != nil {
		return netip.Addr{}, err
	}
	taken := map[netip.Addr]bool{s.deps.Egress.Listen(): true}
	for _, a := range s.deps.Egress.Sources() {
		taken[a] = true
	}
	for _, m := range ms {
		for _, a := range m.Addresses {
			if addr, err := netip.ParseAddr(a); err == nil {
				taken[addr] = true
			}
		}
	}
	for a := prefix.Addr().Next(); prefix.Contains(a); a = a.Next() {
		if !prefix.Contains(a.Next()) {
			break // the broadcast address
		}
		if !taken[a] && !tried[a] {
			return a, nil
		}
	}
	return netip.Addr{}, fmt.Errorf("%w: %w %s", mvmd.ErrUnavailable, errPrefixFull, prefix)
}

// removeWorkspace takes the workspace of the microVM name off the gateway, in a context of its own,
// since the request's may be what ended. A failure is logged: hostd no longer holds the workspace,
// and its next health check of the gateway sets the table again.
func (s *Server) removeWorkspace(name string) {
	ctx, cancel := cleanupContext(context.Background())
	defer cancel()
	if err := s.releaseWorkspace(ctx, name); err != nil {
		s.deps.Log.Error("cannot take a workspace off the egress gateway", "machine", name, "err", err.Error())
	}
}

// dropWorkspace takes the workspace of the deleted microVM name off the gateway, and answers the
// gateway's failure, so that the caller retries the delete. A host with no gateway has none.
func (s *Server) dropWorkspace(ctx context.Context, w http.ResponseWriter, name string) bool {
	if s.deps.Egress == nil {
		return true
	}
	var gerr gatewayError
	switch err := s.releaseWorkspace(ctx, name); {
	case errors.As(err, &gerr):
		s.gatewayFail(w, gerr.err)
		return false
	case err != nil:
		s.fail(w, err)
		return false
	}
	return true
}

// releaseWorkspace takes the workspace of the microVM name off the gateway unless mvmd holds a
// microVM of that name, under the gateway's lock (ADR 0098 item 3). A create of the same name that
// took the lock once this request's Machine was gone has put its own workspace and made its Machine
// before it releases the lock, so the workspace it put stays. The gateway's failure is a gatewayError.
// The caller does not hold the lock.
func (s *Server) releaseWorkspace(ctx context.Context, name string) error {
	return s.deps.Egress.Serialise(func() error {
		if _, err := s.deps.Runtime.InspectMachine(ctx, name); err == nil {
			return nil
		} else if !errors.Is(err, mvmd.ErrNotFound) {
			return err
		}
		if err := s.deps.Egress.Remove(ctx, name); err != nil {
			return gatewayError{err}
		}
		return nil
	})
}
