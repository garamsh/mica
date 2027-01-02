package node

import (
	"context"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/garamsh/mica/host/internal/devices"
	"github.com/garamsh/mica/host/internal/devices/computer"
	"github.com/garamsh/mica/host/internal/devices/devicestest"
	"github.com/garamsh/mica/lib/computerapi"
	computerv1beta1 "github.com/garamsh/mica/lib/computerapi/computer/v1beta1"
	"github.com/garamsh/mica/lib/computerapi/computer/v1beta1/computertest"
	"github.com/garamsh/mica/lib/computerapi/dpop"
	"github.com/garamsh/mica/lib/computerapi/wire"
	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2/runtimeapifake"
)

// computerRuntime is the fake runtime with a guest behind its machines: the
// file calls act on a machine of the runtime API's own fake, and the commands
// that run on no terminal are processes of the machine the test runs on.
type computerRuntime struct {
	*fakeRuntime
	host  *hostExecs
	guest *runtimeapifake.Server
}

const guestMachine = "guest"

func newComputerRuntime(t *testing.T) *computerRuntime {
	t.Helper()
	fake, client := serveFencedRuntime(t)
	fencer, err := NewFencer(Runtimes{"mica-light": client}, time.Hour, nil, quietLog())
	require.NoError(t, err)
	require.NoError(t, fencer.Arm(t.Context()))
	createFenced(t, t.Context(), client, guestMachine)
	require.NoError(t, startFenced(t.Context(), client, guestMachine))
	r := &computerRuntime{fakeRuntime: newFakeRuntime(), guest: fake.Server}
	r.host = newHostExecs(t, r.runs)
	return r
}

func (r *computerRuntime) runs(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running(id)
}

// onHost answers whether an exec is one of the machine the test runs on.
func (r *computerRuntime) onHost(id string) bool {
	_, err := r.host.find(id)
	return err == nil
}

func (r *computerRuntime) Exec(ctx context.Context, req *v1alpha2.ExecRequest) (*v1alpha2.ExecResponse, error) {
	if req.GetTerminal() != nil {
		return r.fakeRuntime.Exec(ctx, req)
	}
	return r.host.Exec(req)
}

func (r *computerRuntime) ReadExecOutput(req *v1alpha2.ReadExecOutputRequest, stream grpc.ServerStreamingServer[v1alpha2.ReadExecOutputResponse]) error {
	if r.onHost(req.GetExecId()) {
		return r.host.ReadExecOutput(req, stream)
	}
	return r.fakeRuntime.ReadExecOutput(req, stream)
}

func (r *computerRuntime) SignalExec(ctx context.Context, req *v1alpha2.SignalExecRequest) (*v1alpha2.SignalExecResponse, error) {
	if r.onHost(req.GetExecId()) {
		return r.host.SignalExec(ctx, req)
	}
	return r.fakeRuntime.SignalExec(ctx, req)
}

func (r *computerRuntime) WriteExecInput(ctx context.Context, req *v1alpha2.WriteExecInputRequest) (*v1alpha2.WriteExecInputResponse, error) {
	if r.onHost(req.GetExecId()) {
		return r.host.WriteExecInput(ctx, req)
	}
	return r.fakeRuntime.WriteExecInput(ctx, req)
}

func (r *computerRuntime) InspectMachine(ctx context.Context, req *v1alpha2.InspectMachineRequest) (*v1alpha2.InspectMachineResponse, error) {
	resp, err := r.fakeRuntime.InspectMachine(ctx, req)
	if err == nil {
		agent := resp.GetMachine().GetGuestAgent()
		agent.Features = append(agent.GetFeatures(), "process-group/v1")
	}
	return resp, err
}

func (r *computerRuntime) ReadFile(req *v1alpha2.ReadFileRequest, stream grpc.ServerStreamingServer[v1alpha2.ReadFileResponse]) error {
	if err := r.runs(req.GetMachineId()); err != nil {
		return err
	}
	req.MachineId, req.Container = guestMachine, ""
	return r.guest.ReadFile(req, stream)
}

// guestWrite names the guest's machine in the write's first message.
type guestWrite struct {
	grpc.ClientStreamingServer[v1alpha2.WriteFileRequest, v1alpha2.WriteFileResponse]
	runs func(string) error
}

func (w guestWrite) Recv() (*v1alpha2.WriteFileRequest, error) {
	m, err := w.ClientStreamingServer.Recv()
	if start := m.GetStart(); start != nil {
		if err := w.runs(start.GetMachineId()); err != nil {
			return nil, err
		}
		start.MachineId, start.Container = guestMachine, ""
	}
	return m, err
}

func (r *computerRuntime) WriteFile(stream grpc.ClientStreamingServer[v1alpha2.WriteFileRequest, v1alpha2.WriteFileResponse]) error {
	return r.guest.WriteFile(guestWrite{stream, r.runs})
}

func (r *computerRuntime) PatchFile(ctx context.Context, req *v1alpha2.PatchFileRequest) (*v1alpha2.PatchFileResponse, error) {
	if err := r.runs(req.GetMachineId()); err != nil {
		return nil, err
	}
	req.MachineId, req.Container = guestMachine, ""
	return r.guest.PatchFile(ctx, req)
}

func (r *computerRuntime) RemoveFile(ctx context.Context, req *v1alpha2.RemoveFileRequest) (*v1alpha2.RemoveFileResponse, error) {
	if err := r.runs(req.GetMachineId()); err != nil {
		return nil, err
	}
	req.MachineId, req.Container = guestMachine, ""
	return r.guest.RemoveFile(ctx, req)
}

func (r *computerRuntime) ListFiles(req *v1alpha2.ListFilesRequest, stream grpc.ServerStreamingServer[v1alpha2.ListFilesResponse]) error {
	if err := r.runs(req.GetMachineId()); err != nil {
		return err
	}
	req.MachineId, req.Container = guestMachine, ""
	return r.guest.ListFiles(req, stream)
}

func (r *computerRuntime) SearchFiles(req *v1alpha2.SearchFilesRequest, stream grpc.ServerStreamingServer[v1alpha2.SearchFilesResponse]) error {
	if err := r.runs(req.GetMachineId()); err != nil {
		return err
	}
	req.MachineId, req.Container = guestMachine, ""
	return r.guest.SearchFiles(req, stream)
}

// suitePolicy is what the suite's callers may do, of the node API's calls and of the sessions: an
// outsider nothing, and one with an actor all but take the role person.
type suitePolicy struct {
	// expires is when the token of the agent stops holding, where it does.
	expires time.Time

	mu sync.Mutex
	// fresh says that the agent has a token since that holds.
	fresh bool
	down  bool
	// revoked and undecided are the rights of the agent, or of the person, that are refused and that
	// get no decision.
	revoked, undecided []computertest.Right
	// delayed is what the answer about a right waits for.
	delayed map[computertest.Right]chan struct{}
}

const suiteAgent, suiteOther, suitePerson = "alice@bot-1", "alice@bot-2", "alice"

func (p *suitePolicy) Authorize(_ context.Context, access Access) (bool, error) {
	actor := access.Caller.Actor.Subject
	asked := computertest.Right{Action: computerapi.Action(access.Action), Person: actor == ""}
	if name := access.Resource.Role; name != "" {
		asked.Role = map[string]computerv1beta1.Role{
			computerapi.RolePerson: computerv1beta1.Role_ROLE_PERSON, computerapi.RoleAgent: computerv1beta1.Role_ROLE_AGENT,
		}[name]
	}
	asked.Device = access.ActionProperties[computerapi.PropertyDevice]
	theirs := actor == "" || actor == "bot-1"
	p.mu.Lock()
	wait := p.delayed[asked]
	p.mu.Unlock()
	if wait != nil && theirs {
		<-wait
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case p.down:
		return false, errors.New("no decision server")
	case access.Caller.Name == "outsider", asked.Role == computerv1beta1.Role_ROLE_PERSON && !asked.Person, theirs && slices.Contains(p.revoked, asked):
		return false, nil
	case theirs && slices.Contains(p.undecided, asked):
		return false, errors.New("no decision")
	}
	return true, nil
}

// Authenticate knows the suite's callers.
func (p *suitePolicy) Authenticate(r *http.Request) (Caller, error) {
	caller, err := suiteAuthn{}.Authenticate(r)
	if caller.Actor.Subject == "bot-1" {
		caller.Expires = p.expires
	}
	return caller, err
}

// VerifyToken takes a token of the suite's, which holds from then on. The agent's needs to be fresh once
// the one before it expired.
func (p *suitePolicy) VerifyToken(_ context.Context, _ string, r dpop.Request) (Caller, error) {
	caller, err := suiteAuthn{}.Authenticate(&http.Request{Header: http.Header{"Authorization": {"Bearer " + r.Token}}})
	p.mu.Lock()
	defer p.mu.Unlock()
	if caller.Actor.Subject == "bot-1" && !p.expires.IsZero() && !p.fresh && time.Now().After(p.expires) {
		return Caller{}, errors.New("the token expired")
	}
	return caller, err
}

// VerifyCertificate is not asked: the suite's callers have tokens.
func (p *suitePolicy) VerifyCertificate([]*x509.Certificate) (Caller, error) {
	return Caller{}, errors.New("no caller of the suite has a certificate")
}

// change changes the policy, and answers what puts it back.
func (p *suitePolicy) change(to func()) func() {
	p.mu.Lock()
	defer p.mu.Unlock()
	down, revoked, undecided, delayed := p.down, p.revoked, p.undecided, p.delayed
	to()
	return func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.down, p.revoked, p.undecided, p.delayed = down, revoked, undecided, delayed
	}
}

// config is the suite's, of a computer at endpoint.
func (p *suitePolicy) config(endpoint wire.Endpoint) computertest.Config {
	return computertest.Config{
		Endpoint: endpoint,
		Agent:    computertest.Credential{Token: suiteAgent}, OtherAgent: computertest.Credential{Token: suiteOther},
		Person: computertest.Credential{Token: suitePerson}, Outsider: computertest.Credential{Token: "outsider"},
		Revoke: func(r computertest.Right) func() {
			return p.change(func() { p.revoked = append(slices.Clone(p.revoked), r) })
		},
		Undecided: func(r computertest.Right) func() {
			return p.change(func() { p.undecided = append(slices.Clone(p.undecided), r) })
		},
		PolicyDown: func() func() { return p.change(func() { p.down = true }) },
		Delayed: func(r computertest.Right) func() {
			wait := make(chan struct{})
			restore := p.change(func() { p.delayed = map[computertest.Right]chan struct{}{r: wait} })
			return sync.OnceFunc(func() { restore(); close(wait) })
		},
		// The credential of a session that is open expires by itself.
		Expire: func() func() computertest.Credential {
			time.Sleep(time.Until(p.expires))
			return func() computertest.Credential {
				p.mu.Lock()
				defer p.mu.Unlock()
				p.fresh = true
				return computertest.Credential{Token: suiteAgent}
			}
		},
	}
}

// suiteAuthn is bearerAuthn with no caller it does not know.
type suiteAuthn struct{ bearerAuthn }

func (a suiteAuthn) Authenticate(r *http.Request) (Caller, error) {
	caller, err := a.bearerAuthn.Authenticate(r)
	if err == nil && caller.Name != "alice" && caller.Name != "outsider" {
		return Caller{}, &AuthenticationError{TokenGiven: true, Reason: "does not verify"}
	}
	return caller, err
}

// socketGuard knows the callers whose credential is the socket they come on.
type socketGuard interface {
	Authenticator
	Authorizer
}

// servedComputer is a node API and its one Sandbox.
type servedComputer struct {
	api    *NodeAPI
	shim   *Shim
	rt     *computerRuntime
	policy *suitePolicy
	// guard knows the callers in place of policy, where each one's credential is the socket it comes on.
	guard  socketGuard
	state  string
	client v1alpha2.RuntimeServiceClient
	// desk is the guest of its devices, or nil for one that has none.
	desk *devicestest.Guest
	// give sets what the suite does to its devices, nil for a computer with none.
	give func(*computertest.Config)
}

func newServedComputer(t *testing.T, sessions bool) *servedComputer {
	t.Helper()
	s, shim := newComputer(t)
	s.serve(t, shim, sessions)
	return s
}

// newComputer answers a Shim with one Sandbox, testSandbox, which nothing serves yet.
func newComputer(t *testing.T) (*servedComputer, *Shim) {
	t.Helper()
	s := &servedComputer{rt: newComputerRuntime(t), policy: &suitePolicy{}, state: filepath.Join(t.TempDir(), "state.json")}
	s.client = serveRuntime(t, s.rt)
	path, shim := serveShim(t, s.state, s.rt.fakeRuntime, s.client)
	startPod(t, shimClient(t, path), "pod-1", "ctr-1")
	s.rt.mu.Lock()
	s.rt.inspect["pod-1"] = &v1alpha2.Machine{Addresses: []string{"127.0.0.1/8"}}
	s.rt.mu.Unlock()
	return s, shim
}

// serve makes the node API of shim, with sessions or without.
func (s *servedComputer) serve(t *testing.T, shim *Shim, sessions bool) {
	t.Helper()
	s.shim = shim
	if s.desk != nil {
		turnOnDesk(t, shim, s.desk)
	}
	opts := SessionOptions{Credentials: s.policy, Authz: s.policy}
	authn := Authenticator(s.policy)
	if s.guard != nil {
		opts, authn = SessionOptions{Authz: s.guard}, s.guard
	}
	if sessions {
		opts.Pods, opts.Dir = cleanPods(), filepath.Join(filepath.Dir(s.state), "sessions")
		served, err := NewSessions(shim, opts, testLog())
		require.NoError(t, err)
		t.Cleanup(served.Close)
	}
	sandboxes := &fakeSandboxes{objects: map[nodeapi.Sandbox]*SandboxObject{
		testSandbox: {UID: sandboxUID, ResourceVersion: "1", Annotations: map[string]string{}},
	}}
	s.api = NewNodeAPI(shim, authn, opts.Authz, cleanPods(), PortOptions{Book: NewPortBook(sandboxes)}, testLog())
	s.api.guest.DialContext = unmarkedGuestDial
}

// listen serves the node API over TLS, or on a Unix socket, and answers where the Sandbox is reached.
func (s *servedComputer) listen(t *testing.T, onSocket bool) wire.Endpoint {
	t.Helper()
	return serveComputer(t, s.api, testSandbox, onSocket)
}

func serveComputer(t *testing.T, api http.Handler, sandbox nodeapi.Sandbox, onSocket bool) wire.Endpoint {
	t.Helper()
	path := "/v1/namespaces/" + sandbox.Namespace + "/sandboxes/" + sandbox.Name
	srv := httptest.NewUnstartedServer(api)
	t.Cleanup(srv.Close)
	if !onSocket {
		srv.EnableHTTP2 = true
		srv.StartTLS()
		return wire.Endpoint{URL: srv.URL + path, TLS: srv.Client().Transport.(*http.Transport).TLSClientConfig}
	}
	require.NoError(t, srv.Listener.Close())
	// A socket's path is short.
	dir, err := os.MkdirTemp("", "api")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	srv.Listener, err = net.Listen("unix", socket)
	require.NoError(t, err)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	return wire.Endpoint{URL: "http://computer" + path, Socket: socket}
}

// TestNodeAPIPassesTheComputerContractsBasePart runs the base part of the
// Computer contract's conformance suite against the node API as it is.
func TestNodeAPIPassesTheComputerContractsBasePart(t *testing.T) {
	s := newServedComputer(t, false)
	computertest.RunBase(t, s.policy.config(s.listen(t, false)))
}

// expiry is how long the agent's token holds in the scenario that has it expire, which takes a lease
// and starts a process first.
const expiry = 3 * time.Second

// checkSessions runs the suite's scenarios for a computer with sessions, processes and the devices, each
// on a computer of its own, which is as like is. With devices it runs those that need one.
func checkSessions(t *testing.T, like computertest.Config, computer func(*testing.T, computertest.Scenario) computertest.Config, devices ...string) {
	has := append([]string{computerapi.CapabilitySession, computerapi.CapabilityProcess}, devices...)
	needsOne := func(s computertest.Scenario) bool {
		return slices.ContainsFunc(s.Needs, func(need string) bool { return slices.Contains(devices, need) })
	}
	for _, scenario := range computertest.Scenarios(computertest.PartSession) {
		// What verifies a token here is the test's own, which binds none to a key.
		if !scenario.Applies(like, has) || strings.HasPrefix(scenario.Name, "BoundToken") || len(devices) > 0 && !needsOne(scenario) {
			continue
		}
		t.Run(scenario.Name, func(t *testing.T) {
			t.Parallel()
			scenario.Check(t, computer(t, scenario))
		})
	}
}

// onSocket is like for a computer that is served on a Unix socket.
var onSocket = computertest.Config{Endpoint: wire.Endpoint{Socket: "one"}}

// suiteOf answers the configuration for a scenario of a computer whose callers are its policy's.
func suiteOf(onSocket bool, computer func(*testing.T) *servedComputer) func(*testing.T, computertest.Scenario) computertest.Config {
	return func(t *testing.T, scenario computertest.Scenario) computertest.Config {
		s := computer(t)
		if strings.HasPrefix(scenario.Name, "CredentialExpired") {
			s.policy.expires = time.Now().Add(expiry)
		}
		cfg := s.policy.config(s.listen(t, onSocket))
		if s.give != nil {
			s.give(&cfg)
		}
		return cfg
	}
}

// TestNodeAPIPassesTheComputerContractWithSessions runs the parts of the suite for the base calls,
// the sessions and the processes on both bindings.
func TestNodeAPIPassesTheComputerContractWithSessions(t *testing.T) {
	computer := func(t *testing.T) *servedComputer { return newServedComputer(t, true) }
	for name, like := range map[string]computertest.Config{"unix": onSocket, "websocket": {}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, socket := computer(t), like.Endpoint.Socket != ""
			computertest.RunBase(t, s.policy.config(s.listen(t, socket)))
			checkSessions(t, like, suiteOf(socket, computer))
		})
	}
}

// turnOnDesk has the one VM of shim have the devices of guest, as Plugins turns on those of a plugin.
func turnOnDesk(t *testing.T, shim *Shim, guest *devicestest.Guest) {
	t.Helper()
	computers := NewComputers(shim, ComputerOptions{}, testLog())
	t.Cleanup(guest.Close)
	t.Cleanup(computers.Close)
	for key := range shim.running() {
		made := &heldComputer{relay: &devices.Relay{}}
		cfg := computer.Config{Guest: guest, Start: devicestest.Start(t), Listener: made.relay, Log: testLog()}
		for _, name := range deskDevices {
			cfg.Devices = append(cfg.Devices, computer.Device{Capability: name, Settings: "{}"})
		}
		made.Computer = computer.New(cfg)
		computers.held[key] = made
		require.Eventually(t, func() bool {
			return !slices.ContainsFunc(deskDevices, func(name string) bool { return !made.States()[name].Up })
		}, 10*time.Second, time.Millisecond)
	}
}

// pluginDevices are the devices of each plugin that has some, and deskDevices one of each.
var (
	screenDevices = []string{computerapi.CapabilityMonitor, computerapi.CapabilityPointer, computerapi.CapabilityKeyboard}
	pluginDevices = map[string][]string{
		"display":  screenDevices,
		"wayland":  screenDevices,
		"sound":    {computerapi.CapabilitySpeaker, computerapi.CapabilityMicrophone},
		"elements": {computerapi.CapabilityElements},
	}
	deskDevices = slices.Concat(screenDevices, pluginDevices["sound"], pluginDevices["elements"])
)

// newDeskComputer serves a computer with sessions and a device of each kind.
func newDeskComputer(t *testing.T, guard socketGuard) *servedComputer {
	t.Helper()
	s, shim := newComputer(t)
	s.guard, s.desk = guard, devicestest.NewDesk(t)
	s.give = s.desk.Give
	s.serve(t, shim, true)
	return s
}

// TestNodeAPIPassesTheComputerContractWithDevices runs the parts of the suite for the devices.
func TestNodeAPIPassesTheComputerContractWithDevices(t *testing.T) {
	at := func(t *testing.T) *servedComputer { return newDeskComputer(t, nil) }
	t.Run("unix", func(t *testing.T) {
		t.Parallel()
		checkSessions(t, onSocket, suiteOf(true, at), deskDevices...)
	})
	t.Run("websocket", func(t *testing.T) {
		t.Parallel()
		checkSessions(t, computertest.Config{}, suiteOf(false, at), deskDevices...)
	})
}
