package machineapi

import "fmt"

// Code names a refusal, so a caller branches on it and not on the message.
type Code string

// The codes, each with the status it comes with. A client keeps a code it does not know as the
// string it is.
const (
	// CodeInvalid: 400 for a body that is not the operation's JSON or names a field the version
	// does not, 413 for a body above the operation's limit, 422 for a field it refuses.
	CodeInvalid Code = "invalid"
	// CodeForbidden: 403, a certificate of a role other than caller.
	CodeForbidden Code = "forbidden"
	// CodeNotFound: 404, nothing of the caller's at the path. Another caller's Machine, snapshot,
	// alias or secret is answered so.
	CodeNotFound Code = "not-found"
	// CodeConflict: 409, the name holds another spec, a snapshot of another Machine, or an alias of
	// another Machine, service or certificate, or the Machine's capabilities exclude the call.
	CodeConflict Code = "conflict"
	// CodeDeleting: 409, the name is held by a Machine being deleted until its volumes are gone.
	CodeDeleting Code = "deleting"
	// CodeFileNotFound: 404, a file call to a running Machine whose guest has no file at the path.
	CodeFileNotFound Code = "file-not-found"
	// CodeNotRunning: 409, an exec or a file call to a Machine that is not running.
	CodeNotRunning Code = "not-running"
	// CodeCursorExpired: 410, a cursor older than the event log keeps: list again.
	CodeCursorExpired Code = "cursor-expired"
	// CodeMachineNotFound: 422, a snapshot or an alias names a Machine the caller has not.
	CodeMachineNotFound Code = "machine-not-found"
	// CodeSnapshotNotFound: 422, a restore names a snapshot the caller has not.
	CodeSnapshotNotFound Code = "snapshot-not-found"
	// CodeSecretNotFound: 422, a create binds a secret the caller has not (spec release 4).
	CodeSecretNotFound Code = "secret-not-found"
	// CodeEgressForbidden: 422, an egress rule of the spec overlaps a prefix the server forbids
	// every Machine to reach directly, such as its hosts' LAN; the message names the rule and the
	// prefix (spec release 5).
	CodeEgressForbidden Code = "egress-forbidden"
	// CodeSnapshotMismatch: 422, a restore's volumes do not match the snapshot's by name and size.
	CodeSnapshotMismatch Code = "snapshot-mismatch"
	// CodeAliasTaken: 409, another caller holds the hostname.
	CodeAliasTaken Code = "alias-taken"
	// CodeAliasDomainNotGranted: 403, a hostname outside the zone in no domain the operator
	// granted the caller.
	CodeAliasDomainNotGranted Code = "alias-domain-not-granted"
	// CodeTokenRefused: 403, a registration token that is not valid, was spent or has expired: one
	// code for every cause.
	CodeTokenRefused Code = "token-refused"
	// CodeNotDue: 409, a renewal before the last 30 days of the certificate it is signed with.
	CodeNotDue Code = "not-due"
	// CodeRateLimited: 429, more registrations from one source address than the server takes.
	CodeRateLimited Code = "rate-limited"
	// CodeExecLimit: 429, a start of an exec session while the Machine runs the most sessions with an
	// input it allows (16): end one or wait for one to end, and start again (spec release 10).
	CodeExecLimit Code = "exec-limit"
	// CodeOutputGone: 410, a read of an exec session's output from an offset before the earliest the
	// guest still holds, which the refusal's Earliest names (spec release 10).
	CodeOutputGone Code = "output-gone"
	// CodeExecEnded: 409, input or a signal to a session whose command has ended or whose input is
	// closed or was never opened (spec release 10).
	CodeExecEnded Code = "exec-ended"
	// CodeInternal: 500, a failure of the server's own.
	CodeInternal Code = "internal"
	// CodeUnimplemented: 501, an operation this server does not serve yet.
	CodeUnimplemented Code = "unimplemented"
	// CodeUnavailable: 503, a server that cannot answer now, such as one without the revocation
	// list it checks a certificate against: ask again.
	CodeUnavailable Code = "unavailable"
)

// ErrorBody is the body of every refusal and failure.
type ErrorBody struct {
	Error string `json:"error"`
	Code  Code   `json:"code"`
	// Earliest is the earliest offset of an exec session's output the guest holds, on CodeOutputGone.
	Earliest uint64 `json:"earliest,omitempty"`
}

// Error is a refusal or failure the Machine API answered. Read it with errors.As.
type Error struct {
	Status  int
	Message string
	Code    Code
	// Earliest is the earliest offset of an exec session's output the guest holds, on CodeOutputGone.
	Earliest uint64
}

func (e *Error) Error() string {
	return fmt.Sprintf("machine API %d %s: %s", e.Status, e.Code, e.Message)
}
