package ociregistry

import (
	"io"
	"net/http"
	"time"
)

// The failures are unexported, since nothing outside the package branches on
// them; the external tests tell them apart through these.
var (
	ErrSize   = errSize
	ErrDigest = errDigest
)

// NamespaceOf is the name a mirror is told for a configured registry.
var NamespaceOf = namespaceOf

// SetPatience sets how long a mirror may be silent and the first wait before a
// broken stream is asked for again, which a test cannot sit out.
func (r *Registry) SetPatience(mirrorIdle, resumePause time.Duration) {
	r.mirrorIdle, r.resumePause = mirrorIdle, resumePause
}

// MirrorTransport is the transport of a mirror's requests.
func MirrorTransport(m Mirror, base http.RoundTripper) http.RoundTripper {
	return &mirrorTransport{mirror: m, base: base, registryClient: New(Options{})}
}

// FromNode is what a layer read from the layer directory is read through.
func FromNode(r io.ReadCloser) io.ReadCloser { return fromNode{r} }
