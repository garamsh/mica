package image

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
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

// Hash identifies the credential without revealing it: the SHA-256 of its
// fields, each length-prefixed, in hexadecimal. Two credentials of one
// registry that differ in any field differ in their hash.
func (c RegistryCredential) Hash() string {
	sum := sha256.New()
	for _, f := range []string{c.Username, c.Password, c.IdentityToken} {
		sum.Write([]byte(strconv.Itoa(len(f)) + ":" + f))
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// RegistryCredentials are the credentials one pull call brings, by registry
// host or host:port. They live in the pull's context and nowhere else.
type RegistryCredentials map[string]RegistryCredential

// hubNames are the names Docker Hub's registry goes by in a Kubernetes pull
// secret and in the host a pull reaches it at.
var hubNames = map[string]bool{"docker.io": true, "index.docker.io": true, "registry-1.docker.io": true}

// HostMatches reports whether a credential named name is for the registry at
// host:port, by host and port alone: a prefix, a path or another port is
// another registry. Case does not matter.
func HostMatches(name, registry string) bool {
	name, registry = strings.ToLower(name), strings.ToLower(registry)
	return name == registry || (hubNames[name] && hubNames[registry])
}

// For returns the credential for the registry the repository is on, which
// the repository names before its first "/".
func (c RegistryCredentials) For(repository string) (RegistryCredential, bool) {
	host, _, _ := strings.Cut(repository, "/")
	return c.ForHost(host)
}

// ForHost returns the credential for the registry at host or host:port. Of
// several names of it, Docker Hub's among them, the first in byte order wins,
// whichever of them is asked for: the credential a pull is recorded under is
// then the one presented to the host it reaches.
func (c RegistryCredentials) ForHost(registry string) (RegistryCredential, bool) {
	for _, name := range slices.Sorted(maps.Keys(c)) {
		if HostMatches(name, registry) {
			return c[name], true
		}
	}
	return RegistryCredential{}, false
}

// HashFor is the hash of the credential the repository's registry gets from
// the credentials, bound to the repository, and "" when it gets none: an entry
// for another registry is no credential for this pull. The same credential
// for another repository, or another registry, hashes differently, so what the
// registry accepted it for does not stand for another repository.
func (c RegistryCredentials) HashFor(repository string) string {
	cred, ok := c.For(repository)
	if !ok {
		return ""
	}
	sum := sha256.Sum256([]byte(strconv.Itoa(len(repository)) + ":" + repository + cred.Hash()))
	return hex.EncodeToString(sum[:])
}

// pullCredentials is what WithRegistryCredentials puts in a context: the
// credentials, and the one slot a Registry keeps what belongs to this pull
// alone in, such as its authentication client and token cache.
type pullCredentials struct {
	creds RegistryCredentials

	mu      sync.Mutex
	private any
}

type credentialsKey struct{}

// WithRegistryCredentials returns a context that carries the credentials of
// the pull it is given to. A pull's goroutine detaches the context from its
// cancellation and keeps its values, so they reach the Registry and end with
// the pull.
func WithRegistryCredentials(ctx context.Context, creds RegistryCredentials) context.Context {
	if len(creds) == 0 {
		return ctx
	}
	return context.WithValue(ctx, credentialsKey{}, &pullCredentials{creds: creds})
}

// RegistryCredentialsFrom returns the credentials the context carries, or nil.
func RegistryCredentialsFrom(ctx context.Context) RegistryCredentials {
	if p, ok := ctx.Value(credentialsKey{}).(*pullCredentials); ok {
		return p.creds
	}
	return nil
}

// PullPrivate returns what the context's pull keeps for itself alone, making
// it with make on the first call. A context that carries no credentials has
// none, and ok is false. What it holds goes with the context, so a Registry
// keeps there what no other pull may see.
func PullPrivate(ctx context.Context, make func() any) (v any, ok bool) {
	p, found := ctx.Value(credentialsKey{}).(*pullCredentials)
	if !found {
		return nil, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.private == nil {
		p.private = make()
	}
	return p.private, true
}
