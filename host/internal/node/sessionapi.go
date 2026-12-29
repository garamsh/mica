package node

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/garamsh/mica/host/internal/node/session"
	"github.com/garamsh/mica/lib/computerapi"
	"github.com/garamsh/mica/lib/nodeapi"
)

// baseCapabilities are the capabilities of the Computer contract whose calls the node API serves.
var baseCapabilities = []string{
	computerapi.CapabilityExec, computerapi.CapabilityTerminal, computerapi.CapabilityFiles, computerapi.CapabilityPorts,
	computerapi.CapabilitySleep,
}

// computerCall is a call on a computer's description or sessions, once it is known whose it is.
type computerCall struct {
	*vm
	computer  *session.Computer
	principal session.Principal
	resource  Resource
	id        string
}

// serveComputers serves the paths of the Computer contract below each Sandbox's.
func (a *NodeAPI) serveComputers(sessions *Sessions) {
	below := strings.TrimSuffix(nodeapi.CallWake.Pattern, "wake")
	for path, serve := range map[string]func(http.ResponseWriter, *http.Request, *computerCall) error{
		computerapi.PathDescribe: a.describe,
		computerapi.PathControl: func(w http.ResponseWriter, r *http.Request, c *computerCall) error {
			return c.computer.ServeControl(w, r, c.principal, sessions.opts.Origins)
		},
		computerapi.PathMedia: func(w http.ResponseWriter, r *http.Request, c *computerCall) error {
			return c.computer.ServeMedia(w, r, c.principal, sessions.opts.Origins)
		},
	} {
		a.mux.HandleFunc("GET "+below+path, func(w http.ResponseWriter, r *http.Request) { a.onComputer(w, r, sessions, serve) })
	}
}

// onComputer authenticates r and hands it to serve with its Sandbox's computer. serve asks the policy.
// A Sandbox the node does not run is answered only to a caller who may describe it. An open session is
// no use of the VM (CC-13), so none is counted.
func (a *NodeAPI) onComputer(w http.ResponseWriter, r *http.Request, sessions *Sessions, serve func(http.ResponseWriter, *http.Request, *computerCall) error) {
	id := newID()
	caller, ok := a.authenticate(w, r, id)
	if !ok {
		return
	}
	principal, err := sessions.opts.Policy.Principal(r, caller)
	if err != nil {
		a.refuseUnauthenticated(w, id, err, true)
		return
	}
	sandbox := nodeapi.Sandbox{Namespace: r.PathValue("namespace"), Name: r.PathValue("name")}
	if err := sandbox.Validate(); err != nil {
		nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemInvalidRequest, err.Error(), id), false)
		return
	}
	target, podUID := a.shim.vmOf(sandbox)
	call := &computerCall{vm: target, principal: principal, resource: Resource{Sandbox: sandbox, PodUID: podUID}, id: id}
	if target == nil {
		if err := a.mayDescribe(r.Context(), sessions, call); err != nil {
			a.writeSessionProblem(w, call, err)
			return
		}
		name := nodeapi.ProblemSandboxNotFound
		if a.shim.holdsPod(sandbox) {
			name = nodeapi.ProblemSandboxNotRunning
		}
		nodeapi.WriteProblem(w, nodeapi.NewProblem(name, fmt.Sprintf("this node runs no VM for %s/%s", sandbox.Namespace, sandbox.Name), id), false)
		return
	}
	if call.computer, err = sessions.computer(target.key, call.resource); err == nil {
		err = serve(w, r, call)
	}
	a.writeSessionProblem(w, call, err)
}

func (a *NodeAPI) mayDescribe(ctx context.Context, sessions *Sessions, c *computerCall) error {
	switch sessions.opts.Policy.Authority(c.resource).Decide(ctx, c.principal, session.Ask{Action: computerapi.ActionDescribe}) {
	case session.Allow:
		return nil
	case session.Unavailable:
		return session.ErrPolicyUnavailable
	}
	return session.ErrForbidden
}

// describe answers what the computer is and offers. It wakes it not (CC-8).
func (a *NodeAPI) describe(w http.ResponseWriter, r *http.Request, c *computerCall) error {
	if err := a.mayDescribe(r.Context(), c.shim.sessions, c); err != nil {
		return err
	}
	power, err := powerOf(r.Context(), c.vm)
	if err != nil {
		runtimeProblem(w, c.id, "inspect", err)
		return nil
	}
	data, err := protojson.Marshal(c.computer.Description(c.resource.Namespace+"/"+c.resource.Name, power, baseCapabilities))
	if err != nil {
		return fmt.Errorf("encode the description: %w", err)
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
	return nil
}

// writeSessionProblem answers a call on a computer that err refused, unless it was answered already.
func (a *NodeAPI) writeSessionProblem(w http.ResponseWriter, c *computerCall, err error) {
	var p nodeapi.Problem
	switch {
	case err == nil, errors.Is(err, session.ErrUpgrade):
		return
	case errors.Is(err, session.ErrForbidden):
		p = nodeapi.NewProblem(nodeapi.ProblemForbidden, err.Error(), c.id)
	case errors.Is(err, session.ErrPolicyUnavailable):
		p = nodeapi.NewProblem(nodeapi.ProblemAuthorizationUnavailable, "no decision could be had; the call was refused", c.id)
	case errors.Is(err, session.ErrRole):
		p = nodeapi.NewProblem(nodeapi.ProblemInvalidRequest, err.Error(), c.id)
	case errors.Is(err, session.ErrClosed):
		p = nodeapi.NewProblem(nodeapi.ProblemSandboxNotRunning, err.Error(), c.id)
	case errors.Is(err, session.ErrOrigin):
		p = computerProblem(computerapi.ProblemOrigin, http.StatusForbidden, err, c.id)
	case errors.Is(err, session.ErrLimit):
		p = computerProblem(computerapi.ProblemLimit, http.StatusTooManyRequests, err, c.id)
	case errors.Is(err, session.ErrHalted):
		p = computerProblem(computerapi.ProblemHalted, http.StatusConflict, err, c.id)
	default:
		a.log.Error("a computer's sessions cannot be served", "request_id", c.id, "error", err)
		p = nodeapi.NewProblem(nodeapi.ProblemRuntimeFailed, "the computer's sessions cannot be served", c.id)
	}
	nodeapi.WriteProblem(w, p, false)
}

// computerProblem is a problem the Computer contract adds to the node API's.
func computerProblem(name string, status int, err error, id string) nodeapi.Problem {
	return nodeapi.Problem{Type: nodeapi.ProblemName(name).TypeURI(), Title: err.Error(), Status: status, Instance: id}
}

// beginCall counts an exec or a terminal among its computer's, where sessions are served, so that a
// halt of the computer refuses it, or ends it by ending the context of the request it answers. end is
// called once the command is over. It answers false once it answered the call itself.
func (a *NodeAPI) beginCall(w http.ResponseWriter, r *http.Request, t *callTarget) (counted *http.Request, end func(), ok bool) {
	sessions := t.vm.sessions()
	if sessions == nil {
		return r, func() {}, true
	}
	principal, err := sessions.opts.Policy.Principal(r, t.caller)
	if err != nil {
		a.refuseUnauthenticated(w, t.id, err, true)
		return nil, nil, false
	}
	c := &computerCall{vm: t.vm, principal: principal, resource: Resource{Sandbox: t.sandbox, PodUID: t.podUID}, id: t.id}
	ctx, cancel := context.WithCancelCause(r.Context())
	var over func()
	if c.computer, err = sessions.computer(t.key, c.resource); err == nil {
		over, err = c.computer.BeginCall(r.Context(), principal, func() { cancel(session.ErrHalted) })
	}
	if err != nil {
		cancel(nil)
		a.writeSessionProblem(w, c, err)
		return nil, nil, false
	}
	return r.WithContext(ctx), func() { over(); cancel(nil) }, true
}

// halted answers whether a halt of the computer ended the call of r.
func halted(r *http.Request) bool { return errors.Is(context.Cause(r.Context()), session.ErrHalted) }

// writeStartProblem writes the problem of a call whose command micad did not start.
func (a *NodeAPI) writeStartProblem(w http.ResponseWriter, r *http.Request, t *callTarget, op string, err error) {
	if halted(r) {
		nodeapi.WriteProblem(w, computerProblem(computerapi.ProblemHalted, http.StatusConflict, session.ErrHalted, t.id), false)
		return
	}
	runtimeProblem(w, t.id, op, err)
}
