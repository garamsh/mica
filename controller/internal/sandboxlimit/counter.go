package sandboxlimit

import "context"

// Counter counts the Sandboxes the cluster holds, in every namespace.
type Counter interface {
	CountSandboxes(ctx context.Context) (int, error)
}
