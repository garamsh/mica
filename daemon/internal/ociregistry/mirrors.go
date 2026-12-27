package ociregistry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"

	"github.com/garamsh/mica/daemon/internal/image"
)

// Mirror is a server asked for a registry's content by digest before the
// registry itself (ADR 0235).
type Mirror struct {
	// plain is a mirror configured with http://, which gets no credential.
	plain bool
	host  string
}

// String is the mirror's base URL.
func (m Mirror) String() string {
	if m.plain {
		return "http://" + m.host
	}
	return "https://" + m.host
}

// ParseMirror reads a mirror's base URL: http:// or https:// and a host, with
// a port or none, and nothing more.
func ParseMirror(raw string) (Mirror, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		// The URL is left out: it can hold a password.
		return Mirror{}, fmt.Errorf("a mirror is http://host[:port] or https://host[:port], with no user, path or query")
	}
	return Mirror{plain: u.Scheme == "http", host: u.Host}, nil
}

// defaultMirrorIdle is how long a mirror may send nothing before its request
// ends and the next source is asked.
const defaultMirrorIdle = 30 * time.Second

// mirrorClient is one mirror of one registry with the client its requests use.
type mirrorClient struct {
	mirror Mirror
	client *auth.Client
}

// newMirrorClient makes the client of a mirror of the registry. It never reads
// the credentials a pull brings: it presents the node's own credential for the
// mirror's host, over HTTPS alone.
func (r *Registry) newMirrorClient(registry string, m Mirror) mirrorClient {
	base := http.DefaultTransport
	if r.httpClient != nil && r.httpClient.Transport != nil {
		base = r.httpClient.Transport
	}
	client := &auth.Client{
		Client: &http.Client{Transport: &mirrorTransport{mirror: m, registry: namespaceOf(registry), base: base, registryClient: r}},
		Header: http.Header{"User-Agent": {"micad"}},
		Cache:  auth.NewCache(),
	}
	client.Credential = func(ctx context.Context, host string) (auth.Credential, error) {
		if m.plain || r.node == nil {
			return auth.EmptyCredential, nil
		}
		c, err := r.node(ctx, host)
		if err != nil {
			return auth.EmptyCredential, err
		}
		return auth.Credential{Username: c.Username, Password: c.Password, RefreshToken: c.IdentityToken}, nil
	}
	return mirrorClient{mirror: m, client: client}
}

// namespaceOf is the name a mirror knows the registry by: Docker Hub's names
// are one, docker.io, as containerd sends it.
func namespaceOf(registry string) string {
	if image.HostMatches(registry, "docker.io") {
		return "docker.io"
	}
	return registry
}

// mirrorTransport names the registry a request to the mirror stands for, in
// the ns query containerd sends, so one mirror can serve several registries.
type mirrorTransport struct {
	mirror   Mirror
	registry string
	base     http.RoundTripper
	// registryClient holds how long the mirror may send nothing.
	registryClient *Registry
}

// RoundTrip implements http.RoundTripper.
func (t *mirrorTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	if req.URL.Host == t.mirror.host && strings.HasPrefix(req.URL.Path, "/v2/") {
		q := req.URL.Query()
		q.Set("ns", t.registry)
		req.URL.RawQuery = q.Encode()
	}
	// An HTTPS mirror that redirects, or names a token service, over HTTP
	// takes no credential there.
	if !t.mirror.plain && req.URL.Scheme == "http" {
		req.Header.Del("Authorization")
	}
	return roundTripWithin(t.base, req, t.registryClient.mirrorIdle)
}

// roundTripWithin is base's round trip, ended when the server sends nothing
// for idle: before it answers, or between two reads of its body. The time a
// reader takes between its reads does not count.
func roundTripWithin(base http.RoundTripper, req *http.Request, idle time.Duration) (*http.Response, error) {
	ctx, cancel := context.WithCancel(req.Context())
	body := &idleBody{idle: idle, cancel: cancel}
	body.timer = time.AfterFunc(idle, func() {
		body.expired.Store(true)
		cancel()
	})
	resp, err := base.RoundTrip(req.WithContext(ctx))
	body.timer.Stop()
	if err != nil {
		cancel()
		return nil, body.failure(err)
	}
	body.ReadCloser = resp.Body
	resp.Body = body
	return resp, nil
}

// idleBody is a response body whose every read is under the idle limit.
type idleBody struct {
	io.ReadCloser
	idle    time.Duration
	timer   *time.Timer
	cancel  context.CancelFunc
	expired atomic.Bool
}

// failure is err, or that the server went silent when that is what ended it.
func (b *idleBody) failure(err error) error {
	if b.expired.Load() {
		return fmt.Errorf("the mirror sent nothing for %s", b.idle)
	}
	return err
}

// Read implements io.Reader.
func (b *idleBody) Read(p []byte) (int, error) {
	b.timer.Reset(b.idle)
	n, err := b.ReadCloser.Read(p)
	b.timer.Stop()
	if err != nil && !errors.Is(err, io.EOF) {
		err = b.failure(err)
	}
	return n, err
}

// Close implements io.Closer.
func (b *idleBody) Close() error {
	defer b.cancel()
	return b.ReadCloser.Close()
}

// source is one server a blob can be read from.
type source struct {
	repo *remote.Repository
	// mirror is empty for the registry itself.
	mirror string
}

// sources are the reference's mirrors, in the configured order, and then its
// registry.
func (r *Registry) sources(ctx context.Context, ref image.Reference) ([]source, error) {
	origin, err := r.repository(ctx, ref)
	if err != nil {
		return nil, err
	}
	if !image.OtherSourcesAllowed(ctx) {
		return []source{{repo: origin}}, nil
	}
	registry, path, _ := strings.Cut(ref.Repository, "/")
	var out []source
	for _, name := range slices.Sorted(maps.Keys(r.mirrors)) {
		if !image.HostMatches(name, registry) {
			continue
		}
		for _, m := range r.mirrors[name] {
			repo, err := remote.NewRepository(m.mirror.host + "/" + path)
			if err != nil {
				return nil, fmt.Errorf("mirror %s of repository %q: %v", m.mirror, ref.Repository, err)
			}
			repo.PlainHTTP = m.mirror.plain
			repo.Client = m.client
			repo.ManifestMediaTypes = origin.ManifestMediaTypes
			out = append(out, source{repo: repo, mirror: m.mirror.String()})
		}
		break
	}
	return append(out, source{repo: origin}), nil
}

// fromFirst returns what fetch gets from the first source that serves it. A
// mirror's failure is logged and the next source asked; the registry's is
// returned.
func fromFirst[T any](ctx context.Context, sources []source, fetch func(*remote.Repository) (T, error)) (T, error) {
	var got T
	var err error
	for _, s := range sources {
		got, err = fetch(s.repo)
		if err == nil || ctx.Err() != nil {
			break
		}
		if s.mirror != "" {
			mirrorFailed(ctx, s.mirror, err)
		}
	}
	return got, err
}

func mirrorFailed(ctx context.Context, mirror string, err error) {
	slog.WarnContext(ctx, "a registry mirror failed; asking the next source", "mirror", mirror, "error", redacted(err))
}
