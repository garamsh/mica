package imagecheck

import "context"

// Registry reads an image's artifact from its registry with the credentials of the Pod's pull
// secrets.
type Registry interface {
	Inspect(ctx context.Context, ref Reference, creds Credentials) (Artifact, error)
}
