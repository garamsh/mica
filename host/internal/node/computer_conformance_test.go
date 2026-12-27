package node

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/garamsh/mica/lib/computerapi/computer/v1alpha1/computertest"
	"github.com/garamsh/mica/lib/computerapi/wire"
	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2/runtimeapifake"
)

// computerRuntime is the fake runtime with a guest behind its machines: the
// file calls act on a machine of the runtime API's own fake, and the two
// shell scripts the suite's base part runs do what a shell would.
type computerRuntime struct {
	*fakeRuntime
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
	return &computerRuntime{fakeRuntime: newFakeRuntime(), guest: fake.Server}
}

func (r *computerRuntime) runs(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running(id)
}

func (r *computerRuntime) Exec(ctx context.Context, req *v1alpha2.ExecRequest) (*v1alpha2.ExecResponse, error) {
	resp, err := r.fakeRuntime.Exec(ctx, req)
	if err != nil || req.GetCommand()[0] != "sh" {
		return resp, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	end := &v1alpha2.ExecRecord{ExecId: req.GetExecId(), Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED}
	e := r.execs[req.GetExecId()]
	switch script := req.GetCommand()[2]; script {
	case "exit 3":
		end.ExitCode = 3
	case "echo oops >&2":
		e.output = []byte("oops\n")
	default:
		return nil, v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "no script "+script)
	}
	e.finish(end)
	return resp, nil
}

// stderrStream answers an exec's output as its standard error.
type stderrStream struct {
	grpc.ServerStreamingServer[v1alpha2.ReadExecOutputResponse]
}

func (s stderrStream) Send(m *v1alpha2.ReadExecOutputResponse) error {
	if c := m.GetChunk(); c != nil {
		c.Stream = v1alpha2.OutputStream_OUTPUT_STREAM_STDERR
	}
	return s.ServerStreamingServer.Send(m)
}

func (r *computerRuntime) ReadExecOutput(req *v1alpha2.ReadExecOutputRequest, stream grpc.ServerStreamingServer[v1alpha2.ReadExecOutputResponse]) error {
	r.mu.Lock()
	e := r.execs[req.GetExecId()]
	r.mu.Unlock()
	if e != nil && strings.HasSuffix(strings.Join(e.req.GetCommand(), " "), ">&2") {
		stream = stderrStream{stream}
	}
	return r.fakeRuntime.ReadExecOutput(req, stream)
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

// suiteAuthz allows every caller but the outsider, and fails while down.
type suiteAuthz struct{ down atomic.Bool }

func (a *suiteAuthz) Authorize(_ context.Context, access Access) (bool, error) {
	if a.down.Load() {
		return false, errors.New("no decision server")
	}
	return access.Caller.Name != "outsider", nil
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

// TestNodeAPIPassesTheComputerContractsBasePart runs the base part of the
// Computer contract's conformance suite against the node API as it is.
func TestNodeAPIPassesTheComputerContractsBasePart(t *testing.T) {
	rt := newComputerRuntime(t)
	path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt.fakeRuntime, serveRuntime(t, rt))
	startPod(t, shimClient(t, path), "pod-1", "ctr-1")
	rt.mu.Lock()
	rt.inspect["pod-1"] = &v1alpha2.Machine{Addresses: []string{"127.0.0.1/8"}}
	rt.mu.Unlock()
	sandboxes := &fakeSandboxes{objects: map[nodeapi.Sandbox]*SandboxObject{
		testSandbox: {UID: sandboxUID, ResourceVersion: "1", Annotations: map[string]string{}},
	}}
	authz := &suiteAuthz{}
	api := NewNodeAPI(shim, suiteAuthn{}, authz, cleanPods(), PortOptions{Book: NewPortBook(sandboxes)}, testLog())
	api.guest.DialContext = unmarkedGuestDial
	srv := httptest.NewUnstartedServer(api)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	computertest.RunBase(t, computertest.Config{
		Endpoint: wire.Endpoint{URL: srv.URL + sandboxPath, TLS: srv.Client().Transport.(*http.Transport).TLSClientConfig},
		Agent:    computertest.Credential{Token: "alice@bot-1"},
		Outsider: computertest.Credential{Token: "outsider"},
		PolicyDown: func() func() {
			authz.down.Store(true)
			return func() { authz.down.Store(false) }
		},
	})
}
