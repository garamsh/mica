package nodeauth

import (
	"context"
	"fmt"
	"net/http"
	"slices"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/lib/computerapi"
	"github.com/garamsh/mica/lib/nodeapi"
)

// The Sandbox resource, whose labels are read for a decision server (ADR
// 0159), which the node agent reports its endpoint and GuestReady on, and
// whose virtual subresources RBAC grants node API calls by (ADR 0125 item 7).
const (
	sandboxGroup    = "agents.x-k8s.io"
	sandboxVersion  = "v1beta1"
	sandboxResource = "sandboxes"
)

// rbacRule is the verb and subresource an action is checked as.
type rbacRule struct{ verb, subresource string }

var rbacRules = map[nodeapi.Action]rbacRule{
	nodeapi.ActionWake:       {"create", "wake"},
	nodeapi.ActionPause:      {"create", "pause"},
	nodeapi.ActionRestart:    {"create", "restart"},
	nodeapi.ActionExec:       {"create", "exec"},
	nodeapi.ActionTerminal:   {"create", "terminal"},
	nodeapi.ActionFileRead:   {"get", "files"},
	nodeapi.ActionFileWrite:  {"update", "files"},
	nodeapi.ActionPortExpose: {"create", "ports"},
	nodeapi.ActionPortList:   {"get", "ports"},
	nodeapi.ActionPortClose:  {"delete", "ports"},
	nodeapi.ActionPortProxy:  {"create", "proxy"},
	nodeapi.ActionPrepare:    {"create", "prepare"},

	nodeapi.Action(computerapi.ActionDescribe): {"get", "describe"},
	nodeapi.Action(computerapi.ActionProcess):  {"create", "process"},
	nodeapi.Action(computerapi.ActionHalt):     {"create", "halt"},
	nodeapi.Action(computerapi.ActionResume):   {"delete", "halt"},
}

// ruleOf answers the rule access is checked as. A role is assumed by create on
// the subresource of its name, and a device is watched by get and controlled by
// update on its.
func ruleOf(access node.Access) (rbacRule, error) {
	assumed := access.Action == nodeapi.Action(computerapi.ActionRoleAssume)
	switch role := access.Resource.Role; {
	case assumed && (role == computerapi.RolePerson || role == computerapi.RoleAgent):
		return rbacRule{"create", role}, nil
	case assumed || role != "":
		return rbacRule{}, fmt.Errorf("the action %s on the role %q has no RBAC verb", access.Action, role)
	}
	device := access.ActionProperties[computerapi.PropertyDevice]
	switch access.Action {
	case nodeapi.Action(computerapi.ActionDeviceWatch):
		return deviceRule("get", device)
	case nodeapi.Action(computerapi.ActionDeviceControl):
		return deviceRule("update", device)
	}
	rule, ok := rbacRules[access.Action]
	if !ok {
		return rbacRule{}, fmt.Errorf("the action %s has no RBAC verb", access.Action)
	}
	return rule, nil
}

// deviceNames are the devices whose names are subresources of a Sandbox.
var deviceNames = []string{"monitor", "pointer", "keyboard", "speaker", "microphone", "elements"}

func deviceRule(verb, device string) (rbacRule, error) {
	if !slices.Contains(deviceNames, device) {
		return rbacRule{}, fmt.Errorf("the device %q has no RBAC subresource", device)
	}
	return rbacRule{verb, device}, nil
}

// subjectAccessReview decides by Kubernetes RBAC, the built-in rule when no
// decision server is set.
type subjectAccessReview struct {
	api *APIServer
}

// sarBody is a SubjectAccessReview (authorization.k8s.io/v1), the parts
// sent and read.
type sarBody struct {
	APIVersion string     `json:"apiVersion"`
	Kind       string     `json:"kind"`
	Spec       sarSpec    `json:"spec"`
	Status     *sarStatus `json:"status,omitempty"`
}

type sarSpec struct {
	User               string              `json:"user"`
	Groups             []string            `json:"groups,omitempty"`
	Extra              map[string][]string `json:"extra,omitempty"`
	ResourceAttributes *sarResource        `json:"resourceAttributes,omitempty"`
}

type sarResource struct {
	Namespace   string `json:"namespace"`
	Verb        string `json:"verb"`
	Group       string `json:"group"`
	Resource    string `json:"resource"`
	Subresource string `json:"subresource"`
	Name        string `json:"name"`
}

type sarStatus struct {
	Allowed bool `json:"allowed"`
	Denied  bool `json:"denied,omitempty"`
}

func (s *subjectAccessReview) decide(ctx context.Context, a node.Access) (bool, error) {
	rule, err := ruleOf(a)
	if err != nil {
		return false, err
	}
	review := sarBody{
		APIVersion: "authorization.k8s.io/v1",
		Kind:       "SubjectAccessReview",
		Spec: sarSpec{
			User:   a.Caller.Name,
			Groups: a.Caller.Groups,
			Extra:  a.Caller.Attributes,
			ResourceAttributes: &sarResource{
				Namespace:   a.Resource.Namespace,
				Verb:        rule.verb,
				Group:       sandboxGroup,
				Resource:    sandboxResource,
				Subresource: rule.subresource,
				Name:        a.Resource.Name,
			},
		},
	}
	var out sarBody
	if err := s.api.do(ctx, http.MethodPost, "/apis/authorization.k8s.io/v1/subjectaccessreviews", review, &out); err != nil {
		return false, fmt.Errorf("SubjectAccessReview: %w", err)
	}
	if out.Status == nil {
		return false, fmt.Errorf("SubjectAccessReview: the answer has no status")
	}
	return out.Status.Allowed && !out.Status.Denied, nil
}
