package hostapi

import (
	"encoding/json"
	"net/http"
	"strings"
)

// ProblemContentType is the media type of every error (RFC 9457).
const ProblemContentType = "application/problem+json"

// typePrefix is the tag URI every problem type starts with.
const typePrefix = "tag:sandbox.garam.sh,2026:host-api/"

// ProblemName is the last part of a problem's type URI.
type ProblemName string

// The problems of the administration socket.
const (
	// ProblemInvalidRequest: a path or body that breaks the call's rules.
	ProblemInvalidRequest ProblemName = "invalid-request"
	// ProblemBodyTooLarge: a body above MaxBodyBytes.
	ProblemBodyTooLarge ProblemName = "body-too-large"
	// ProblemCallNotFound: a path or method no call of this version has.
	ProblemCallNotFound ProblemName = "call-not-found"
	// ProblemSandboxRefused: the Sandbox has fields that one host does not
	// serve. The problem names each, and nothing was made or changed.
	ProblemSandboxRefused ProblemName = "sandbox-refused"
	// ProblemSandboxNotFound: no Sandbox has the path's name.
	ProblemSandboxNotFound ProblemName = "sandbox-not-found"
	// ProblemSandboxConflict: the kept Sandbox has another uid or resource
	// version than the put states.
	ProblemSandboxConflict ProblemName = "sandbox-conflict"
	// ProblemSandboxDeleting: a put of a Sandbox whose delete has begun. It
	// can be put again once it is gone.
	ProblemSandboxDeleting ProblemName = "sandbox-deleting"
	// ProblemSocketNotFound: no client socket has the path's name.
	ProblemSocketNotFound ProblemName = "socket-not-found"
	// ProblemSignaturesUnavailable: the host's trust policy requires a
	// signature, and a registry did not say whether an image has one. Nothing
	// was made.
	ProblemSignaturesUnavailable ProblemName = "signatures-unavailable"
	// ProblemStateUnavailable: the host could not read or write its state
	// directory, or serve a client socket.
	ProblemStateUnavailable ProblemName = "state-unavailable"
)

// known is the status and the title of each problem.
var known = map[ProblemName]struct {
	status int
	title  string
}{
	ProblemSignaturesUnavailable: {http.StatusServiceUnavailable, "The signatures of an image could not be read"},
	ProblemInvalidRequest:        {http.StatusBadRequest, "The request breaks the call's rules"},
	ProblemBodyTooLarge:          {http.StatusRequestEntityTooLarge, "The body is above the largest a call takes"},
	ProblemCallNotFound:          {http.StatusNotFound, "This version has no such call"},
	ProblemSandboxRefused:        {http.StatusUnprocessableEntity, "The Sandbox has fields this host does not serve"},
	ProblemSandboxNotFound:       {http.StatusNotFound, "The host keeps no Sandbox of this name"},
	ProblemSandboxConflict:       {http.StatusConflict, "The kept Sandbox is another than the put states"},
	ProblemSandboxDeleting:       {http.StatusConflict, "The Sandbox is being deleted"},
	ProblemSocketNotFound:        {http.StatusNotFound, "The host keeps no client socket of this name"},
	ProblemStateUnavailable:      {http.StatusServiceUnavailable, "The host's state could not be read or written"},
}

// Problem is an RFC 9457 problem document.
type Problem struct {
	Type   string `json:"type"`
	Title  string `json:"title"`
	Status int    `json:"status"`
	Detail string `json:"detail,omitempty"`
	// Refusals name the fields of a sandbox-refused problem.
	Refusals []Refusal `json:"refusals,omitempty"`
}

// Refusal is one field of a Sandbox that the host does not serve.
type Refusal struct {
	// Field is the field's path, such as
	// spec.podTemplate.spec.containers[0].livenessProbe.
	Field string `json:"field"`
	// Reason says why, and what to write in its place where there is one.
	Reason string `json:"reason"`
}

// Problems answers the name of every problem of this version.
func Problems() []ProblemName {
	names := make([]ProblemName, 0, len(known))
	for name := range known {
		names = append(names, name)
	}
	return names
}

// TypeURI answers the type URI of the problem name.
func (n ProblemName) TypeURI() string { return typePrefix + string(n) }

// Status answers the HTTP status the problem is served with.
func (n ProblemName) Status() int { return known[n].status }

// NewProblem answers the problem name with detail.
func NewProblem(name ProblemName, detail string) Problem {
	return Problem{Type: name.TypeURI(), Title: known[name].title, Status: name.Status(), Detail: detail}
}

// Name answers the name of the problem, empty for one of another contract.
func (p Problem) Name() ProblemName {
	for name := range known {
		if name.TypeURI() == p.Type {
			return name
		}
	}
	return ""
}

// Error says the problem as an error, for a client that returns it as one.
func (p Problem) Error() string {
	var said strings.Builder
	said.WriteString(p.Title)
	if p.Detail != "" {
		said.WriteString(": " + p.Detail)
	}
	for _, r := range p.Refusals {
		said.WriteString("; " + r.Field + ": " + r.Reason)
	}
	return said.String()
}

// WriteProblem answers the problem with its status, and with Retry-After where
// the same call may pass later.
func WriteProblem(w http.ResponseWriter, p Problem) {
	h := w.Header()
	if p.Status == http.StatusServiceUnavailable {
		h.Set("Retry-After", "1")
	}
	h.Set("Content-Type", ProblemContentType)
	w.WriteHeader(p.Status)
	_ = json.NewEncoder(w).Encode(p)
}
