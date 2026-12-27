package image

import (
	"context"
	"errors"
)

// ErrMirrored is the failure of a blob that does not verify and holds bytes a
// mirror served. A Registry asked again with WithoutMirrors takes every byte
// from the registry itself.
var ErrMirrored = errors.New("a registry mirror served bytes of the blob")

type withoutMirrorsKey struct{}

// WithoutMirrors returns a context under which a Registry asks no mirror.
func WithoutMirrors(ctx context.Context) context.Context {
	return context.WithValue(ctx, withoutMirrorsKey{}, true)
}

// MirrorsAllowed reports whether a Registry may ask a mirror under the context.
func MirrorsAllowed(ctx context.Context) bool {
	without, _ := ctx.Value(withoutMirrorsKey{}).(bool)
	return !without
}
