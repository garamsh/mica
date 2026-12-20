package image

import (
	"context"
	"log/slog"
)

// RegistryCredential is what a pull may present to one registry: a username
// with a password, or an identity token. It prints as redacted, so a log line
// or an error that holds one leaks nothing.
type RegistryCredential struct {
	Username      string
	Password      string
	IdentityToken string
}

// String implements fmt.Stringer.
func (RegistryCredential) String() string { return "[redacted]" }

// GoString implements fmt.GoStringer, which %#v uses.
func (RegistryCredential) GoString() string { return "[redacted]" }

// LogValue implements slog.LogValuer.
func (RegistryCredential) LogValue() slog.Value { return slog.StringValue("[redacted]") }

// RegistryCredentials are the credentials one pull call brings, by registry
// host or host:port. They live in the pull's context and nowhere else.
type RegistryCredentials map[string]RegistryCredential

type credentialsKey struct{}

// WithRegistryCredentials returns a context that carries the credentials of
// the pull it is given to. A pull's goroutine detaches the context from its
// cancellation and keeps its values, so they reach the Registry and end with
// the pull.
func WithRegistryCredentials(ctx context.Context, creds RegistryCredentials) context.Context {
	if len(creds) == 0 {
		return ctx
	}
	return context.WithValue(ctx, credentialsKey{}, creds)
}

// RegistryCredentialsFrom returns the credentials the context carries, or nil.
func RegistryCredentialsFrom(ctx context.Context) RegistryCredentials {
	creds, _ := ctx.Value(credentialsKey{}).(RegistryCredentials)
	return creds
}
