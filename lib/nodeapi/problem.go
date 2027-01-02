package nodeapi

import (
	"encoding/json"
	"net/http"
	"strconv"
)

// ProblemContentType is the media type of every node API error (RFC 9457).
const ProblemContentType = "application/problem+json"

// typePrefix is the tag URI every problem type starts with (ADR 0125 item 9).
const typePrefix = "tag:sandbox.garam.sh,2026:node-api/"

// ProblemName is the last part of a problem's type URI.
type ProblemName string

// The node API's problems. The first three are ADR 0125 item 9's; the rest are
// the node API's own.
const (
	// ProblemUnauthenticated: no credential, two, or one that does not verify.
	ProblemUnauthenticated ProblemName = "unauthenticated"
	// ProblemForbidden: the decision or the built-in rule refuses.
	ProblemForbidden ProblemName = "forbidden"
	// ProblemAuthorizationUnavailable: no decision could be had.
	ProblemAuthorizationUnavailable ProblemName = "authorization-unavailable"
	// ProblemInvalidRequest: a path or body that breaks the call's rules.
	ProblemInvalidRequest ProblemName = "invalid-request"
	// ProblemSandboxNotFound: the node runs no VM for the Sandbox.
	ProblemSandboxNotFound ProblemName = "sandbox-not-found"
	// ProblemSandboxNotRunning: the Sandbox's VM is in a state the call does
	// not act on, such as stopped.
	ProblemSandboxNotRunning ProblemName = "sandbox-not-running"
	// ProblemContainerNotFound: the container a call names is neither a
	// regular container nor a sidecar of the Sandbox's Pod.
	ProblemContainerNotFound ProblemName = "container-not-found"
	// ProblemRuntimeUnavailable: the node's runtime did not answer.
	ProblemRuntimeUnavailable ProblemName = "runtime-unavailable"
	// ProblemRuntimeFailed: the node's runtime refused or failed the call.
	ProblemRuntimeFailed ProblemName = "runtime-failed"
	// ProblemFileNotFound: the guest path a file call names does not exist.
	ProblemFileNotFound ProblemName = "file-not-found"
	// ProblemFileConflict: a file patch whose file is at neither its base nor
	// its expected digest, or whose patch does not apply or gives another
	// digest; nothing was changed.
	ProblemFileConflict ProblemName = "file-conflict"
	// ProblemFileChanged: a file whose content changed while it was read,
	// known before the answer began; the same read may find it whole.
	ProblemFileChanged ProblemName = "file-changed"
	// ProblemFileTooLarge: a file write's body is above MaxFileBytes, or a
	// patch's above MaxPatchBytes.
	ProblemFileTooLarge ProblemName = "file-too-large"
	// ProblemFileNotRemovable: a file removal names a directory that holds
	// anything, or the Sandbox's guest agent does not serve the removal; the
	// detail says which, and nothing was removed.
	ProblemFileNotRemovable ProblemName = "file-not-removable"
	// ProblemSecretReference: the Sandbox's Pod refers to a secret, which a
	// guest's run configuration may not (ADR 0118 item 9, ADR 0119 item 4),
	// so the node runs no exec, file call or terminal in it.
	ProblemSecretReference ProblemName = "secret-reference"
	// ProblemPodPolicyUnavailable: the Sandbox's Pod could not be read to
	// check it for secret references; the call was refused.
	ProblemPodPolicyUnavailable ProblemName = "pod-policy-unavailable"
	// ProblemPortNotExposed: the guest port a proxied request names is not
	// exposed.
	ProblemPortNotExposed ProblemName = "port-not-exposed"
	// ProblemPortUnreachable: the guest port did not take the request, or the
	// VM has no address to reach it at.
	ProblemPortUnreachable ProblemName = "port-unreachable"
	// ProblemPortsUnavailable: the Sandbox's exposed ports could not be read
	// or written at the API server.
	ProblemPortsUnavailable ProblemName = "ports-unavailable"
)

var problemStatus = map[ProblemName]int{
	ProblemUnauthenticated:          http.StatusUnauthorized,
	ProblemForbidden:                http.StatusForbidden,
	ProblemAuthorizationUnavailable: http.StatusServiceUnavailable,
	ProblemInvalidRequest:           http.StatusBadRequest,
	ProblemSandboxNotFound:          http.StatusNotFound,
	ProblemSandboxNotRunning:        http.StatusConflict,
	ProblemContainerNotFound:        http.StatusNotFound,
	ProblemRuntimeUnavailable:       http.StatusServiceUnavailable,
	ProblemRuntimeFailed:            http.StatusBadGateway,
	ProblemFileNotFound:             http.StatusNotFound,
	ProblemFileTooLarge:             http.StatusRequestEntityTooLarge,
	ProblemFileConflict:             http.StatusConflict,
	ProblemFileChanged:              http.StatusConflict,
	ProblemFileNotRemovable:         http.StatusConflict,
	ProblemSecretReference:          http.StatusForbidden,
	ProblemPodPolicyUnavailable:     http.StatusServiceUnavailable,
	ProblemPortNotExposed:           http.StatusNotFound,
	ProblemPortUnreachable:          http.StatusBadGateway,
	ProblemPortsUnavailable:         http.StatusServiceUnavailable,
}

var problemTitle = map[ProblemName]string{
	ProblemUnauthenticated:          "The request carries no credential that verifies",
	ProblemForbidden:                "The caller is not allowed this action on this Sandbox",
	ProblemAuthorizationUnavailable: "No authorization decision could be had",
	ProblemInvalidRequest:           "The request breaks the call's rules",
	ProblemSandboxNotFound:          "The node runs no VM for this Sandbox",
	ProblemSandboxNotRunning:        "The Sandbox's VM is not in a state this call acts on",
	ProblemContainerNotFound:        "The Pod has no regular container or sidecar of this name",
	ProblemRuntimeUnavailable:       "The node's runtime did not answer",
	ProblemRuntimeFailed:            "The node's runtime refused or failed the call",
	ProblemFileNotFound:             "The guest path names nothing",
	ProblemFileTooLarge:             "The file is above the largest a write takes",
	ProblemFileConflict:             "The file is at neither the base nor the expected digest, or the patch does not apply",
	ProblemFileChanged:              "The file's content changed while it was read",
	ProblemFileNotRemovable:         "The guest path names a directory that is not empty, or the guest cannot remove it",
	ProblemSecretReference:          "The Sandbox's Pod refers to a secret, which a guest's run configuration may not",
	ProblemPodPolicyUnavailable:     "The Sandbox's Pod could not be checked for secret references",
	ProblemPortNotExposed:           "The guest port is not exposed",
	ProblemPortUnreachable:          "The guest port could not be reached",
	ProblemPortsUnavailable:         "The Sandbox's exposed ports could not be read or written",
}

// Problem is an RFC 9457 problem document.
type Problem struct {
	Type     string `json:"type"`
	Title    string `json:"title"`
	Status   int    `json:"status"`
	Detail   string `json:"detail,omitempty"`
	Instance string `json:"instance,omitempty"`
}

// TypeURI answers the type URI of the problem name.
func (n ProblemName) TypeURI() string { return typePrefix + string(n) }

// Status answers the HTTP status the problem is served with.
func (n ProblemName) Status() int { return problemStatus[n] }

// NewProblem answers the problem name with detail and the request id as its
// instance. detail never carries a credential, a claim's value or a decision
// server's context.
func NewProblem(name ProblemName, detail, requestID string) Problem {
	return Problem{Type: name.TypeURI(), Title: problemTitle[name], Status: name.Status(), Detail: detail, Instance: requestID}
}

// WriteProblem answers the problem with its status and the headers its name
// carries: WWW-Authenticate on unauthenticated (with error="invalid_token"
// when tokenGiven), for a token and for one bound to a key, Retry-After on authorization-unavailable,
// runtime-unavailable, pod-policy-unavailable and ports-unavailable.
func WriteProblem(w http.ResponseWriter, p Problem, tokenGiven bool) {
	h := w.Header()
	switch p.Type {
	case ProblemUnauthenticated.TypeURI():
		challenge := ` realm="mica-node"`
		if tokenGiven {
			challenge += `, error="invalid_token"`
		}
		h["Www-Authenticate"] = []string{"Bearer" + challenge, "DPoP" + challenge + `, algs="ES256"`}
	case ProblemAuthorizationUnavailable.TypeURI(), ProblemRuntimeUnavailable.TypeURI(), ProblemPodPolicyUnavailable.TypeURI(), ProblemPortsUnavailable.TypeURI():
		h.Set("Retry-After", strconv.Itoa(1))
	}
	h.Set("Content-Type", ProblemContentType)
	w.WriteHeader(p.Status)
	_ = json.NewEncoder(w).Encode(p)
}
