package imagecheck

import (
	"context"

	"github.com/garamsh/mvmd/lib/workspaceapi"
)

// PolicyReader reads the cluster's TrustPolicy; found is false when the cluster has none.
type PolicyReader interface {
	ReadTrustPolicy(ctx context.Context) (spec workspaceapi.TrustPolicySpec, found bool, err error)
}
