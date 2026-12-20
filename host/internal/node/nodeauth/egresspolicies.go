package nodeauth

import (
	"context"
	"fmt"
	"net/http"
	"net/url"

	"github.com/garamsh/mvmd/host/internal/node"
	"github.com/garamsh/mvmd/lib/workspaceapi"
)

var _ node.EgressPolicyReader = (*APIServer)(nil)

// egressPolicyPageSize is how many EgressPolicies one list call asks for.
const egressPolicyPageSize = 500

func egressPoliciesPath() string {
	return "/apis/" + workspaceapi.GroupVersion.Group + "/" + workspaceapi.GroupVersion.Version + "/egresspolicies"
}

// EgressPolicies lists the EgressPolicies of every namespace, page by page.
func (a *APIServer) EgressPolicies(ctx context.Context) ([]workspaceapi.EgressPolicy, error) {
	var all []workspaceapi.EgressPolicy
	next := ""
	for {
		q := url.Values{"limit": {fmt.Sprint(egressPolicyPageSize)}}
		if next != "" {
			q.Set("continue", next)
		}
		var page workspaceapi.EgressPolicyList
		if err := a.call(ctx, http.MethodGet, egressPoliciesPath()+"?"+q.Encode(), "", nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if page.Continue == "" {
			return all, nil
		}
		next = page.Continue
	}
}
