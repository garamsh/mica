package nodeauth

import (
	"context"
	"fmt"
	"net/http"

	"github.com/garamsh/mica/host/internal/node"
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
	rule, ok := rbacRules[a.Action]
	if !ok {
		return false, fmt.Errorf("the action %s has no RBAC verb", a.Action)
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
