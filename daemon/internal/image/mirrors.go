package image

import (
	"context"
	"errors"
)

// ErrNotFromRegistry is the failure of a blob that does not verify and holds
// bytes from somewhere other than its registry: a mirror, or a directory of the
// node's. A Registry asked again under FromRegistryAlone takes every byte from
// the registry itself.
var ErrNotFromRegistry = errors.New("bytes of the blob did not come from its registry")

type fromRegistryAloneKey struct{}

// FromRegistryAlone returns a context under which a Registry reads from no
// source but the registry itself.
func FromRegistryAlone(ctx context.Context) context.Context {
	return context.WithValue(ctx, fromRegistryAloneKey{}, true)
}

// OtherSourcesAllowed reports whether a Registry may read from another source
// under the context.
func OtherSourcesAllowed(ctx context.Context) bool {
	alone, _ := ctx.Value(fromRegistryAloneKey{}).(bool)
	return !alone
}
