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
	"strconv"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// Caller is who a node API request comes from, whatever credential it carried
// (ADR 0125 item 2). Authorization reads only this.
type Caller struct {
	Name string
	// Source is "oidc", "x509", "spiffe" or SourceSocket.
	Source     string
	Issuer     string
	Groups     []string
	Attributes map[string][]string
	// Actor is who acts for the caller, from the token's outermost act claim
	// (RFC 8693 section 4.1); the zero value is none.
	Actor Actor
	// Expires is when the credential stops being accepted; zero is never.
	Expires time.Time
}

// SourceSocket is the Source of a caller whose credential is the Unix socket
// it came on, and whose Name is the socket's (ADR 0265 item 10.3).
const SourceSocket = "socket"

// Actor is the party that acts for a Caller: the issuer and subject of a
// token's outermost act claim, opaque to the node API. Nothing in the
// authorization decides by it yet.
type Actor struct {
	Issuer  string
	Subject string
}

// IsZero answers whether there is no actor.
func (a Actor) IsZero() bool { return a == Actor{} }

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
	// Role, when set, makes the resource a role on the Sandbox, computerapi.RolePerson or RoleAgent,
	// and not the Sandbox itself.
	Role string
}

// Access is one question put to an Authorizer: may Caller take Action, with
// its ActionProperties, on Resource. ActionProperties hold the guest path of
// a file call (nodeapi.PropertyPath) and are empty otherwise. RequestID and
// RemoteAddress are the call's, for a decision server's context (ADR 0125
// item 6).
type Access struct {
	Caller           Caller
	Action           nodeapi.Action
	ActionProperties map[string]string
	Resource         Resource
	RequestID        string
	RemoteAddress    string
	// Fresh asks for a decision made now, not one kept from before.
	Fresh bool
}

// Authorizer decides an Access. An error is no decision, which refuses the
// call (ADR 0125 item 8).
type Authorizer interface {
	Authorize(ctx context.Context, access Access) (bool, error)
}

// NodeAPI serves the node API's calls (lib/nodeapi) on the VMs a Shim holds:
// every call is authenticated, then authorized as its one action, then
// answered, every error as an RFC 9457 problem. A call that runs in the guest
// (exec, a file call, a terminal) is refused while the Sandbox's Pod refers
// to a secret.
type NodeAPI struct {
	shim   *Shim
	authn  Authenticator
	authz  Authorizer
	policy *podPolicy
	ports  PortOptions
	guest  *http.Transport
	log    *slog.Logger
	mux    *http.ServeMux
	// removes holds each handler's runtime found to serve Remove file.
	removes removeServed
}

// maxBodyBytes bounds a request body other than a file's.
const maxBodyBytes = 1 << 20

// served is how the node API serves one call: the rule its guest path
// follows (nil for a call that takes none), whether it names a guest port in
// its path, whether it runs in the guest and so checks the Pod's spec first,
// and its handler.
type served struct {
	path    func(string) (nodeapi.GuestPath, error)
	port    bool
	inGuest bool
	serve   func(http.ResponseWriter, *http.Request, *callTarget)
}

// callTarget is what a call acts on once it is allowed: the VM, the Sandbox
// and its Pod's uid, the container a call that runs in the guest acts in (its
// name in the Machine; empty for a call that takes none), the guest path or
// port the call names, the request id and who called.
type callTarget struct {
	*vm
	sandbox   nodeapi.Sandbox
	podUID    string
	container string
	path      nodeapi.GuestPath
	port      int
	id        string
	caller    Caller
}

// NewNodeAPI answers the node API's handler over shim's VMs. pods reads a
// Sandbox's Pod for the secret check; nil refuses every call that runs in
// the guest as pod-policy-unavailable. ports serves the port calls.
func NewNodeAPI(shim *Shim, authn Authenticator, authz Authorizer, pods PodReader, ports PortOptions, log *slog.Logger) *NodeAPI {
	a := &NodeAPI{shim: shim, authn: authn, authz: authz, policy: newPodPolicy(pods), ports: ports, guest: newGuestTransport(log), log: log, mux: http.NewServeMux()}
	handlers := map[nodeapi.Call]served{
		nodeapi.CallWake:       {serve: a.wake},
		nodeapi.CallPause:      {serve: a.pause},
		nodeapi.CallExec:       {inGuest: true, serve: a.exec},
		nodeapi.CallFileRead:   {path: nodeapi.ParseFilePath, inGuest: true, serve: a.readFile},
		nodeapi.CallFileWrite:  {path: nodeapi.ParseFilePath, inGuest: true, serve: a.writeFile},
		nodeapi.CallFilePatch:  {path: nodeapi.ParseFilePath, inGuest: true, serve: a.patchFile},
		nodeapi.CallFileRemove: {path: nodeapi.ParseFilePath, inGuest: true, serve: a.removeFile},
		nodeapi.CallFileList:   {path: nodeapi.ParseGuestPath, inGuest: true, serve: a.listFiles},
		nodeapi.CallFileSearch: {path: nodeapi.ParseGuestPath, inGuest: true, serve: a.searchFiles},
		nodeapi.CallTerminal:   {inGuest: true, serve: a.terminal},
		nodeapi.CallPortExpose: {port: true, serve: a.exposePort},
		nodeapi.CallPortList:   {serve: a.listPorts},
		nodeapi.CallPortClose:  {port: true, serve: a.closePort},
		nodeapi.CallPortProxy:  {port: true, serve: a.proxyPort},
		nodeapi.CallPrepare:    {serve: a.prepare},
	}
	for _, call := range nodeapi.Calls() {
		pattern := call.Pattern
		if call.Method != "" {
			pattern = call.Method + " " + pattern
		}
		a.mux.Handle(pattern, a.guard(call.Action, handlers[call]))
	}
	if shim.sessions != nil {
		a.serveComputers(shim.sessions)
	}
	a.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemInvalidRequest, "no node API call is served at "+r.Method+" "+r.URL.Path, newID()), false)
	})
	return a
}

// ServeHTTP serves the node API.
func (a *NodeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) { a.mux.ServeHTTP(w, r) }

// vm is the Sandbox's VM a call acts on, and the book of its use and sleep.
// key is its container's id, which the book and the records know it by;
// machineID is its Machine's, which a wake from the node's disk changes.
// shim, when set, is the Shim whose records hold it, which a wake from the
// node's disk reads and writes.
type vm struct {
	runtime   v1alpha2.RuntimeServiceClient
	key       string
	machineID string
	sleep     *sleepBook
	shim      *Shim
}

// devices are the node's Computers, nil where none are.
func (v *vm) devices() *Computers {
	if v.shim == nil {
		return nil
	}
	return v.shim.computers
}

// sessions are the node's Sessions, nil where none are served.
func (v *vm) sessions() *Sessions {
	if v.shim == nil {
		return nil
	}
	v.shim.mu.Lock()
	defer v.shim.mu.Unlock()
	return v.shim.sessions
}

// newID answers a request id, the problem's instance and the runtime exec
// id's suffix.
func newID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// authenticate answers who sent r, or answers r as unauthenticated and false.
func (a *NodeAPI) authenticate(w http.ResponseWriter, r *http.Request, id string) (Caller, bool) {
	caller, err := a.authn.Authenticate(r)
	if err != nil {
		var authErr *AuthenticationError
		a.refuseUnauthenticated(w, id, err, errors.As(err, &authErr) && authErr.TokenGiven)
		return Caller{}, false
	}
	return caller, true
}

func (a *NodeAPI) refuseUnauthenticated(w http.ResponseWriter, id string, err error, tokenGiven bool) {
	a.log.Info("node API request unauthenticated", "request_id", id, "error", err)
	nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemUnauthenticated, "the request carries no credential that verifies", id), tokenGiven)
}

// guard authenticates, authorizes the call's action, with its guest path or
// port, on the path's Sandbox, finds its VM, checks the Pod's spec for a call
// that runs in the guest and hands over to h, the call being a use of the VM
// until h returns. A Sandbox the node does not run is answered not found only
// to a caller allowed the action (ADR 0125 item 6).
func (a *NodeAPI) guard(action nodeapi.Action, h served) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := newID()
		problem := func(name nodeapi.ProblemName, detail string) {
			nodeapi.WriteProblem(w, nodeapi.NewProblem(name, detail, id), false)
		}
		caller, ok := a.authenticate(w, r, id)
		if !ok {
			return
		}
		sandbox := nodeapi.Sandbox{Namespace: r.PathValue("namespace"), Name: r.PathValue("name")}
		if err := sandbox.Validate(); err != nil {
			problem(nodeapi.ProblemInvalidRequest, err.Error())
			return
		}
		var err error
		var guestPath nodeapi.GuestPath
		var properties map[string]string
		if h.path != nil {
			if guestPath, err = h.path(r.URL.Query().Get(nodeapi.QueryPath)); err != nil {
				problem(nodeapi.ProblemInvalidRequest, err.Error())
				return
			}
			properties = map[string]string{nodeapi.PropertyPath: string(guestPath)}
		}
		var port int
		if h.port {
			if port, err = nodeapi.ParsePort(r.PathValue("port")); err != nil {
				problem(nodeapi.ProblemInvalidRequest, err.Error())
				return
			}
			properties = map[string]string{nodeapi.PropertyPort: strconv.Itoa(port)}
		}
		target, podUID := a.shim.vmOf(sandbox)
		allowed, err := a.authz.Authorize(r.Context(), Access{
			Caller:           caller,
			Action:           action,
			ActionProperties: properties,
			Resource:         Resource{Sandbox: sandbox, PodUID: podUID},
			RequestID:        id,
			RemoteAddress:    r.RemoteAddr,
		})
		if err == nil && allowed {
			a.log.Info("node API call allowed", "request_id", id, "caller", caller.Name, "actor_issuer", caller.Actor.Issuer, "actor", caller.Actor.Subject, "action", action)
		}
		switch {
		case err != nil:
			a.log.Warn("node API authorization failed", "request_id", id, "caller", caller.Name, "actor_issuer", caller.Actor.Issuer, "actor", caller.Actor.Subject, "action", action, "error", err)
			problem(nodeapi.ProblemAuthorizationUnavailable, "no decision could be had; the call was refused")
			return
		case !allowed:
			a.log.Info("node API request forbidden", "request_id", id, "caller", caller.Name, "actor_issuer", caller.Actor.Issuer, "actor", caller.Actor.Subject, "action", action)
			problem(nodeapi.ProblemForbidden, fmt.Sprintf("%s is not allowed on %s/%s", action, sandbox.Namespace, sandbox.Name))
			return
		case target == nil && a.shim.holdsPod(sandbox):
			problem(nodeapi.ProblemSandboxNotRunning, fmt.Sprintf("the VM of %s/%s is not running on this node", sandbox.Namespace, sandbox.Name))
			return
		case target == nil:
			problem(nodeapi.ProblemSandboxNotFound, fmt.Sprintf("this node runs no VM for %s/%s", sandbox.Namespace, sandbox.Name))
			return
		}
		var container string
		if h.inGuest {
			var name nodeapi.ProblemName
			var detail string
			if container, name, detail = a.shim.containerFor(sandbox, r.URL.Query().Get(nodeapi.QueryContainer)); name != "" {
				problem(name, detail)
				return
			}
			if name, detail := a.policy.check(r.Context(), sandbox, podUID); name != "" {
				if name == nodeapi.ProblemPodPolicyUnavailable {
					a.log.Warn("node API pod policy check", "request_id", id, "detail", detail)
				}
				problem(name, detail)
				return
			}
		}
		defer target.sleep.use(target.key)()
		h.serve(w, r, &callTarget{vm: target, sandbox: sandbox, podUID: podUID, container: container, path: guestPath, port: port, id: id, caller: caller})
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
	return s.vmLocked(c), c.Pod.UID
}

// containerFor answers the name in the Pod's Machine of the container a call
// acts in: the one named by its Kubernetes name, or the Pod's main container
// when none is. It answers a problem when the Pod has no such container
// (container-not-found) or the container does not run (sandbox-not-running);
// an init container that is not a sidecar is not one a call acts in.
func (s *Shim) containerFor(sandbox nodeapi.Sandbox, name string) (string, nodeapi.ProblemName, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sb := s.recs.byPod(sandbox.Namespace, sandbox.Name)
	if sb == nil {
		return "", nodeapi.ProblemSandboxNotFound, fmt.Sprintf("this node runs no VM for %s/%s", sandbox.Namespace, sandbox.Name)
	}
	if name == "" {
		if name = s.mainLocked(sb); name == "" {
			return "", nodeapi.ProblemSandboxNotRunning, fmt.Sprintf("%s/%s has no container yet", sandbox.Namespace, sandbox.Name)
		}
	}
	c := s.recs.containerNamed(sb.ID, name)
	known := c != nil
	if sb.Layout != nil {
		known = sb.Layout.has(name)
	}
	switch {
	case !known:
		return "", nodeapi.ProblemContainerNotFound, fmt.Sprintf("%s/%s has no container %q", sandbox.Namespace, sandbox.Name, name)
	case c == nil || c.Proc.Status != statusRunning:
		return "", nodeapi.ProblemSandboxNotRunning, fmt.Sprintf("container %q of %s/%s is not running", name, sandbox.Namespace, sandbox.Name)
	}
	return c.Name, "", ""
}

// holdsPod answers whether the node holds a container for the Pod a Sandbox
// runs as, whatever its process's status: a VM created and not yet started,
// or one that ended, is the Sandbox's, not running, rather than not found.
func (s *Shim) holdsPod(sandbox nodeapi.Sandbox) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recs.byPod(sandbox.Namespace, sandbox.Name) != nil
}

// runtimeProblem writes the problem a runtime API failure answers.
func runtimeProblem(w http.ResponseWriter, id, op string, err error) {
	writeRuntimeProblem(w, id, op, err, nodeapi.ProblemSandboxNotFound)
}

// writeRuntimeProblem writes the problem a runtime API failure answers, a
// not found one as notFound: the Sandbox for a call on the VM, the file for
// a file call, whose VM was found just before.
func writeRuntimeProblem(w http.ResponseWriter, id, op string, err error, notFound nodeapi.ProblemName) {
	name := nodeapi.ProblemRuntimeFailed
	switch {
	case status.Code(err) == codes.Unavailable || status.Code(err) == codes.DeadlineExceeded:
		name = nodeapi.ProblemRuntimeUnavailable
	case v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND:
		name = notFound
	case v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED:
		name = nodeapi.ProblemInvalidRequest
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
	_, err := wakeVM(ctx, target)
	if err != nil {
		writeSleepProblem(w, id, err)
	}
	return err == nil
}

// writeSleepProblem writes the problem a failed wake or pause answers.
func writeSleepProblem(w http.ResponseWriter, id string, err error) {
	if call, ok := errors.AsType[*runtimeCallError](err); ok {
		runtimeProblem(w, id, call.op, call.err)
		return
	}
	nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemSandboxNotRunning, err.Error(), id), false)
}

// wake brings a sleeping VM back to running; a running one is left as it is.
func (a *NodeAPI) wake(w http.ResponseWriter, r *http.Request, t *callTarget) {
	if ensureRunning(r.Context(), w, t.vm, t.id) {
		writeJSON(w, nodeapi.StateResponse{State: nodeapi.StateRunning})
	}
}

// pause holds a running VM in memory, recording the caller as what put it
// to sleep; a paused one is left as it is.
func (a *NodeAPI) pause(w http.ResponseWriter, r *http.Request, t *callTarget) {
	if _, err := pauseVM(r.Context(), t.vm, "paused through the node API by "+t.caller.Name); err != nil {
		writeSleepProblem(w, t.id, err)
		return
	}
	writeJSON(w, nodeapi.StateResponse{State: nodeapi.StatePaused})
}

// exec runs a command in the VM, waking it first, and streams its output as
// one ExecEvent per line until the line that carries its exit. Once the
// stream has begun an error ends it without an exit line, except that lost
// output is a line on stderr and an exit that is no success. A command whose
// output is no longer read is killed.
func (a *NodeAPI) exec(w http.ResponseWriter, r *http.Request, t *callTarget) {
	target, id := t.vm, t.id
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
	r, end, ok := a.beginCall(w, r, t)
	if !ok {
		return
	}
	defer end()
	if !ensureRunning(r.Context(), w, target, id) {
		return
	}
	hold, err := holdsOutput(r.Context(), target.runtime)
	if err != nil {
		runtimeProblem(w, id, "read runtime info", err)
		return
	}
	execID := "nodeapi-" + id
	a.shim.holdCallExec(execID, callExec{Sandbox: target.key, Container: t.container, Signal: int32(sigKill)})
	_, err = target.runtime.Exec(r.Context(), &v1alpha2.ExecRequest{
		ExecId:         execID,
		RequestId:      execID,
		MachineId:      target.machineID,
		Container:      t.container,
		Command:        req.Command,
		Env:            req.Env,
		WorkingDir:     req.WorkingDir,
		User:           req.User,
		TimeoutSeconds: req.TimeoutSeconds,
		HoldOutput:     hold,
	})
	if err != nil {
		a.endUnstarted(execID, err)
		a.writeStartProblem(w, r, t, "exec", err)
		return
	}
	w.Header().Set("Content-Type", nodeapi.ExecContentType)
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		// The caller learns that the command started before it prints anything.
		flusher.Flush()
	}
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
	var taken uint64
	record, err := v1alpha2.ReadContainerOutput(r.Context(), target.runtime, target.machineID, t.container, execID, 0, func(chunk *v1alpha2.OutputChunk) error {
		taken = chunk.GetOffset() + uint64(len(chunk.GetData()))
		stream := nodeapi.StreamStdout
		if chunk.GetStream() == v1alpha2.OutputStream_OUTPUT_STREAM_STDERR {
			stream = nodeapi.StreamStderr
		}
		return send(nodeapi.ExecEvent{Stream: stream, Data: chunk.GetData()})
	})
	if err != nil {
		// Nothing reads the command's output or exit any more: it is killed
		// rather than left to run, or to wait for a reader, in the VM.
		a.shim.endCallExec(execID)
		if r.Context().Err() != nil {
			return
		}
		a.log.Warn("node API exec output", "request_id", id, "error", err)
		if earliest, gone := v1alpha2.EarliestOffset(err); gone {
			missing := missingOutput(earliest - min(taken, earliest))
			_ = send(nodeapi.ExecEvent{Stream: nodeapi.StreamStderr, Data: []byte(missing + "\n")})
			_ = send(nodeapi.ExecEvent{Exit: &nodeapi.ExecExit{Code: exitCutShort, Reason: missing}})
		}
		return
	}
	a.shim.dropCallExec(execID)
	_ = send(nodeapi.ExecEvent{Exit: execExit(record)})
}

// endUnstarted forgets a command whose start failed with err, and ends it where
// micad may have started it all the same: it gave no outcome.
func (a *NodeAPI) endUnstarted(execID string, err error) {
	if v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_UNSPECIFIED {
		a.shim.endCallExec(execID)
		return
	}
	a.shim.dropCallExec(execID)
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
