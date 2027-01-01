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

// Calls answers every call this version serves.
func Calls() []Call {
	return []Call{CallPutSandbox, CallGetSandbox, CallDeleteSandbox, CallListNamespace, CallListSandboxes}
}

// List answers a listing: its objects by their namespace and name.
type List struct {
	Items []json.RawMessage `json:"items"`
}
