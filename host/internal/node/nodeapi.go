package node

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/garamsh/mvmd/lib/nodeapi"
	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// Caller is who a node API request comes from, whatever credential it carried
// (ADR 0125 item 2). Authorization reads only this.
type Caller struct {
	Name string
	// Source is "oidc", "x509" or "spiffe".
	Source     string
	Issuer     string
	Groups     []string
	Attributes map[string][]string
}

// AuthenticationError is a request that carried no credential, two, or one
// that does not verify. TokenGiven says a bearer token was among them.
type AuthenticationError struct {
	TokenGiven bool
	Reason     string
}

func (e *AuthenticationError) Error() string { return "unauthenticated: " + e.Reason }

// Authenticator turns a request's one credential into its caller, or fails
// with an *AuthenticationError.
type Authenticator interface {
	Authenticate(r *http.Request) (Caller, error)
}

// Resource is the Sandbox a call acts on, as the node knows it. PodUID is
// empty for a Sandbox the node does not run. Labels are the Sandbox's own,
// which the node API does not know: an Authorizer that decides by them reads
// them, and leaves them empty for a Sandbox the node does not run.
type Resource struct {
	nodeapi.Sandbox
	PodUID string
	Labels map[string]string
}

// Access is one question put to an Authorizer: may Caller take Action on
// Resource. RequestID and RemoteAddress are the call's, for a decision
// server's context (ADR 0125 item 6).
type Access struct {
	Caller        Caller
	Action        nodeapi.Action
	Resource      Resource
	RequestID     string
	RemoteAddress string
}

// Authorizer decides an Access. An error is no decision, which refuses the
// call (ADR 0125 item 8).
type Authorizer interface {
	Authorize(ctx context.Context, access Access) (bool, error)
}

// NodeAPI serves the node API's calls (lib/nodeapi) on the VMs a Shim holds:
// every call is authenticated, then authorized as its one action, then
// answered, every error as an RFC 9457 problem.
type NodeAPI struct {
	shim  *Shim
	authn Authenticator
	authz Authorizer
	log   *slog.Logger
	mux   *http.ServeMux
}

// maxBodyBytes bounds a request body.
const maxBodyBytes = 1 << 20

// NewNodeAPI answers the node API's handler over shim's VMs.
func NewNodeAPI(shim *Shim, authn Authenticator, authz Authorizer, log *slog.Logger) *NodeAPI {
	a := &NodeAPI{shim: shim, authn: authn, authz: authz, log: log, mux: http.NewServeMux()}
	handlers := map[nodeapi.Action]func(http.ResponseWriter, *http.Request, *vm, string){
		nodeapi.ActionWake:  a.wake,
		nodeapi.ActionPause: a.pause,
		nodeapi.ActionExec:  a.exec,
	}
	for _, call := range nodeapi.Calls() {
		a.mux.Handle(call.Method+" "+call.Pattern, a.guard(call.Action, handlers[call.Action]))
	}
	a.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemInvalidRequest, "no node API call is served at "+r.Method+" "+r.URL.Path, newID()), false)
	})
	return a
}

// ServeHTTP serves the node API.
func (a *NodeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) { a.mux.ServeHTTP(w, r) }

// vm is the Sandbox's VM a call acts on.
type vm struct {
	runtime   v1alpha2.RuntimeServiceClient
	machineID string
}

// newID answers a request id, the problem's instance and the runtime exec
// id's suffix.
func newID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// guard authenticates, authorizes the call's action on the path's Sandbox,
// finds its VM and hands over to h. A Sandbox the node does not run is
// answered not found only to a caller allowed the action (ADR 0125 item 6).
func (a *NodeAPI) guard(action nodeapi.Action, h func(http.ResponseWriter, *http.Request, *vm, string)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := newID()
		problem := func(name nodeapi.ProblemName, detail string) {
			nodeapi.WriteProblem(w, nodeapi.NewProblem(name, detail, id), false)
		}
		caller, err := a.authn.Authenticate(r)
		if err != nil {
			var authErr *AuthenticationError
			tokenGiven := errors.As(err, &authErr) && authErr.TokenGiven
			a.log.Info("node API request unauthenticated", "request_id", id, "error", err)
			nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemUnauthenticated, "the request carries no credential that verifies", id), tokenGiven)
			return
		}
		sandbox := nodeapi.Sandbox{Namespace: r.PathValue("namespace"), Name: r.PathValue("name")}
		if err := sandbox.Validate(); err != nil {
			problem(nodeapi.ProblemInvalidRequest, err.Error())
			return
		}
		target, podUID := a.shim.vmOf(sandbox)
		allowed, err := a.authz.Authorize(r.Context(), Access{
			Caller:        caller,
			Action:        action,
			Resource:      Resource{Sandbox: sandbox, PodUID: podUID},
			RequestID:     id,
			RemoteAddress: r.RemoteAddr,
		})
		switch {
		case err != nil:
			a.log.Warn("node API authorization failed", "request_id", id, "action", action, "error", err)
			problem(nodeapi.ProblemAuthorizationUnavailable, "no decision could be had; the call was refused")
			return
		case !allowed:
			a.log.Info("node API request forbidden", "request_id", id, "caller", caller.Name, "action", action)
			problem(nodeapi.ProblemForbidden, fmt.Sprintf("%s is not allowed on %s/%s", action, sandbox.Namespace, sandbox.Name))
			return
		case target == nil:
			problem(nodeapi.ProblemSandboxNotFound, fmt.Sprintf("this node runs no VM for %s/%s", sandbox.Namespace, sandbox.Name))
			return
		}
		h(w, r, target, id)
	})
}

// vmOf answers the VM of the Pod a Sandbox runs as, which has the Sandbox's
// namespace and name, and the Pod's uid.
func (s *Shim) vmOf(sandbox nodeapi.Sandbox) (*vm, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.recs.byPod(sandbox.Namespace, sandbox.Name)
	if c == nil || c.Proc.Status != statusRunning {
		return nil, ""
	}
	return &vm{runtime: s.runtimes[c.Handler], machineID: c.MachineID}, s.recs.Containers[c.SandboxID].Pod.UID
}

// runtimeProblem writes the problem a runtime API failure answers.
func runtimeProblem(w http.ResponseWriter, id, op string, err error) {
	name := nodeapi.ProblemRuntimeFailed
	switch {
	case status.Code(err) == codes.Unavailable || status.Code(err) == codes.DeadlineExceeded:
		name = nodeapi.ProblemRuntimeUnavailable
	case v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND:
		name = nodeapi.ProblemSandboxNotFound
	case v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED:
		name = nodeapi.ProblemSandboxNotRunning
	}
	nodeapi.WriteProblem(w, nodeapi.NewProblem(name, op+": "+status.Convert(err).Message(), id), false)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// ensureRunning resumes a paused VM and answers whether it now runs; a VM
// stopped or faulted is answered sandbox-not-running.
func ensureRunning(ctx context.Context, w http.ResponseWriter, target *vm, id string) bool {
	m, err := target.runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: target.machineID})
	if err != nil {
		runtimeProblem(w, id, "inspect", err)
		return false
	}
	switch m.GetMachine().GetState() {
	case v1alpha2.MachineState_MACHINE_STATE_RUNNING:
		return true
	case v1alpha2.MachineState_MACHINE_STATE_PAUSED:
		if _, err := target.runtime.ResumeMachine(ctx, &v1alpha2.ResumeMachineRequest{MachineId: target.machineID}); err != nil {
			runtimeProblem(w, id, "resume", err)
			return false
		}
		return true
	}
	nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemSandboxNotRunning, "the VM is "+m.GetMachine().GetState().String(), id), false)
	return false
}

// wake brings a sleeping VM back to running; a running one is left as it is.
func (a *NodeAPI) wake(w http.ResponseWriter, r *http.Request, target *vm, id string) {
	if ensureRunning(r.Context(), w, target, id) {
		writeJSON(w, nodeapi.StateResponse{State: nodeapi.StateRunning})
	}
}

// pause holds a running VM in memory; a paused one is left as it is.
func (a *NodeAPI) pause(w http.ResponseWriter, r *http.Request, target *vm, id string) {
	m, err := target.runtime.InspectMachine(r.Context(), &v1alpha2.InspectMachineRequest{MachineId: target.machineID})
	if err != nil {
		runtimeProblem(w, id, "inspect", err)
		return
	}
	switch m.GetMachine().GetState() {
	case v1alpha2.MachineState_MACHINE_STATE_PAUSED:
	case v1alpha2.MachineState_MACHINE_STATE_RUNNING:
		if _, err := target.runtime.PauseMachine(r.Context(), &v1alpha2.PauseMachineRequest{MachineId: target.machineID}); err != nil {
			runtimeProblem(w, id, "pause", err)
			return
		}
	default:
		nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemSandboxNotRunning, "the VM is "+m.GetMachine().GetState().String(), id), false)
		return
	}
	writeJSON(w, nodeapi.StateResponse{State: nodeapi.StatePaused})
}

// exec runs a command in the VM, waking it first, and streams its output as
// one ExecEvent per line until the line that carries its exit. Once the
// stream has begun an error ends it without an exit line.
func (a *NodeAPI) exec(w http.ResponseWriter, r *http.Request, target *vm, id string) {
	var req nodeapi.ExecRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemInvalidRequest, "the body is not an exec request: "+err.Error(), id), false)
		return
	}
	if err := req.Validate(); err != nil {
		nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemInvalidRequest, err.Error(), id), false)
		return
	}
	if !ensureRunning(r.Context(), w, target, id) {
		return
	}
	execID := "nodeapi-" + id
	_, err := target.runtime.Exec(r.Context(), &v1alpha2.ExecRequest{
		ExecId:         execID,
		RequestId:      execID,
		MachineId:      target.machineID,
		Command:        req.Command,
		Env:            req.Env,
		WorkingDir:     req.WorkingDir,
		User:           req.User,
		TimeoutSeconds: req.TimeoutSeconds,
	})
	if err != nil {
		runtimeProblem(w, id, "exec", err)
		return
	}
	w.Header().Set("Content-Type", nodeapi.ExecContentType)
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	enc := json.NewEncoder(w)
	send := func(e nodeapi.ExecEvent) error {
		if err := enc.Encode(e); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}
	record, err := v1alpha2.ReadExecOutput(r.Context(), target.runtime, target.machineID, execID, 0, func(chunk *v1alpha2.OutputChunk) error {
		stream := nodeapi.StreamStdout
		if chunk.GetStream() == v1alpha2.OutputStream_OUTPUT_STREAM_STDERR {
			stream = nodeapi.StreamStderr
		}
		return send(nodeapi.ExecEvent{Stream: stream, Data: chunk.GetData()})
	})
	if err != nil {
		a.log.Warn("node API exec output", "request_id", id, "error", err)
		return
	}
	_ = send(nodeapi.ExecEvent{Exit: execExit(record)})
}

// execExit answers how an exec ended, as the node API states it.
func execExit(r *v1alpha2.ExecRecord) *nodeapi.ExecExit {
	e := &nodeapi.ExecExit{Code: int32(execExitStatus(r)), Signal: r.GetTermSignal()}
	switch r.GetStatus() {
	case v1alpha2.ExecStatus_EXEC_STATUS_NOT_STARTED:
		e.Reason = "not started: " + r.GetReason()
	case v1alpha2.ExecStatus_EXEC_STATUS_CUT_SHORT:
		e.Reason = "the VM stopped while the command ran"
	}
	return e
}
