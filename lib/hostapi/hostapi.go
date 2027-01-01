// Package hostapi is the contract of mica-host's administration socket,
// version v1alpha1: the paths it serves, what each call takes and answers, and
// its RFC 9457 problems (ADR 0264 item 9). The contract is HTTP with JSON.
package hostapi

import "encoding/json"

// Version is the version of the contract, the first part of every path.
const Version = "v1alpha1"

// MaxBodyBytes is the size of the largest body a call takes, which is the
// largest object Kubernetes keeps.
const MaxBodyBytes = 1536 << 10

// Call is one call the administration socket serves: an HTTP method and a
// path in net/http's pattern form.
type Call struct {
	Method  string
	Pattern string
}

// The calls on Sandboxes. A Sandbox travels as agents.x-k8s.io/v1beta1 has it
// in JSON.
//
//   - CallPutSandbox makes the Sandbox of the path, or changes the
//     operatingMode, labels and annotations of the one that is there. It
//     answers the Sandbox as it is kept: 201 for one made, 200 otherwise. A
//     metadata.uid or metadata.resourceVersion in the body must be the kept
//     object's.
//   - CallGetSandbox answers the Sandbox.
//   - CallListSandboxes answers the Sandboxes of every namespace, and
//     CallListNamespace those of one, as a List.
//   - CallDeleteSandbox begins the Sandbox's delete and answers 202 with the
//     Sandbox, which holds a deletionTimestamp from then on. It is gone once
//     CallGetSandbox answers sandbox-not-found.
var (
	CallPutSandbox    = Call{Method: "PUT", Pattern: pathSandbox}
	CallGetSandbox    = Call{Method: "GET", Pattern: pathSandbox}
	CallDeleteSandbox = Call{Method: "DELETE", Pattern: pathSandbox}
	CallListNamespace = Call{Method: "GET", Pattern: "/" + Version + "/namespaces/{namespace}/sandboxes"}
	CallListSandboxes = Call{Method: "GET", Pattern: "/" + Version + "/sandboxes"}
)

const pathSandbox = "/" + Version + "/namespaces/{namespace}/sandboxes/{name}"

// The calls on client sockets, each a Socket in JSON.
//
//   - CallPutSocket makes the Socket of the path, or changes the one that is
//     there to what the body says. It answers the Socket as it is kept: 201
//     for one made, 200 otherwise. A change of its user or group ends the
//     connections it has.
//   - CallGetSocket answers the Socket, and CallListSockets every one, as a
//     List.
//   - CallDeleteSocket takes the socket off the host, ends its connections and
//     answers 204.
var (
	CallPutSocket    = Call{Method: "PUT", Pattern: pathSocket}
	CallGetSocket    = Call{Method: "GET", Pattern: pathSocket}
	CallDeleteSocket = Call{Method: "DELETE", Pattern: pathSocket}
	CallListSockets  = Call{Method: "GET", Pattern: "/" + Version + "/sockets"}
)

const pathSocket = "/" + Version + "/sockets/{name}"

// Calls answers every call this version serves.
func Calls() []Call {
	return []Call{
		CallPutSandbox, CallGetSandbox, CallDeleteSandbox, CallListNamespace, CallListSandboxes,
		CallPutSocket, CallGetSocket, CallDeleteSocket, CallListSockets,
	}
}

// Socket is a client socket: a Unix socket on which the computers it names
// serve the Computer contract. Every connection on it is one caller, the
// socket, which may take every action on those computers and no other (ADR 0264
// item 10).
type Socket struct {
	// Name is the path's, a DNS label.
	Name string `json:"name,omitempty"`
	// Computers are those it opens, at least one. One may be named before it is
	// made.
	Computers []Computer `json:"computers"`
	// Roles are those its sessions may take, of computerapi.RoleAgent and
	// RolePerson.
	Roles []string `json:"roles,omitempty"`
	// User is who may open it, mica-host's own user when nil.
	User *uint32 `json:"user,omitempty"`
	// Group is a group whose members may open it too.
	Group *uint32 `json:"group,omitempty"`
	// Path is where it is served. The host answers it, and does not read it in
	// a put.
	Path string `json:"path,omitempty"`
}

// Computer names a computer by its Sandbox.
type Computer struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// List answers a listing: its objects by their namespace and name.
type List struct {
	Items []json.RawMessage `json:"items"`
}
