package ociregistry_test

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/image"
	"github.com/garamsh/mica/daemon/internal/ociregistry"
)

// mirrorOf is a second fake registry holding what the first one does, with
// every request's ns query and Authorization header kept.
type mirrorOf struct {
	*fakeRegistry
	url string

	mu         sync.Mutex
	ns         []string
	authorized int
}

// newMirror serves a mirror over TLS, or over plain HTTP.
func newMirror(t *testing.T, plain bool) *mirrorOf {
	t.Helper()
	m := &mirrorOf{fakeRegistry: &fakeRegistry{manifests: map[string]served{}, blobs: map[string]http.HandlerFunc{}}}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.ns = append(m.ns, r.URL.Query().Get("ns"))
		if r.Header.Get("Authorization") != "" {
			m.authorized++
		}
		m.mu.Unlock()
		m.serve(w, r)
	})
	if plain {
		m.srv = httptest.NewServer(h)
	} else {
		m.srv = httptest.NewTLSServer(h)
	}
	t.Cleanup(m.srv.Close)
	m.url = m.srv.URL
	return m
}

// through is a Registry that asks the mirrors before the origin.
func through(t *testing.T, origin *fakeRegistry, creds func(string) ociregistry.Credential, urls ...string) *ociregistry.Registry {
	t.Helper()
	var mirrors []ociregistry.Mirror
	for _, u := range urls {
		m, err := ociregistry.ParseMirror(u)
		require.NoError(t, err)
		mirrors = append(mirrors, m)
	}
	// Every httptest TLS server presents one certificate, so the origin's
	// client trusts a TLS mirror too.
	opts := ociregistry.Options{HTTPClient: origin.srv.Client(), Mirrors: map[string][]ociregistry.Mirror{origin.host(): mirrors}}
	if creds != nil {
		opts.Credentials = func(_ context.Context, registry string) (ociregistry.Credential, error) {
			return creds(registry), nil
		}
	}
	return ociregistry.New(opts)
}

// blobRequests counts the blobs read from f.
func blobRequests(f *fakeRegistry) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.blobsRead
}

func readThrough(ctx context.Context, r *ociregistry.Registry, ref image.Reference, layer image.Descriptor) ([]byte, error) {
	body, err := r.Layer(ctx, ref, layer)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	return io.ReadAll(body)
}

func TestMirror_ServesTheBlobsOfAnImage(t *testing.T) {
	for name, plain := range map[string]bool{"over TLS": false, "over plain HTTP": true} {
		t.Run(name, func(t *testing.T) {
			origin, mirror := newFakeRegistry(t), newMirror(t, plain)
			content := []byte("layer")
			d, manifest := origin.imageOf(`{}`, content)
			mirror.imageOf(`{}`, content)
			r := through(t, origin, nil, mirror.url)
			ref := origin.reference(d)
			layer := image.Descriptor{Digest: manifest.Layers[0].Digest.String(), Size: manifest.Layers[0].Size}

			got, err := r.Manifest(context.Background(), ref, amd64)
			require.NoError(t, err)
			_, err = r.Config(context.Background(), ref, got.Config)
			require.NoError(t, err)
			read, err := readThrough(context.Background(), r, ref, layer)
			require.NoError(t, err)

			assert.Equal(t, content, read)
			assert.Zero(t, blobRequests(origin), "a blob was read from the registry")
			assert.NotEmpty(t, origin.seen(), "the registry says whether the pull may read the image")
			require.NotEmpty(t, mirror.ns)
			for _, ns := range mirror.ns {
				assert.Equal(t, origin.host(), ns)
			}
		})
	}
}

func TestMirror_AFailingOneLeavesTheRegistry(t *testing.T) {
	origin := newFakeRegistry(t)
	content := []byte("layer")
	d, manifest := origin.imageOf(`{}`, content)
	empty := newMirror(t, true)
	closed := newMirror(t, true)
	closed.srv.Close()
	r := through(t, origin, nil, closed.url, empty.url)
	ref := origin.reference(d)

	got, err := r.Manifest(context.Background(), ref, amd64)
	require.NoError(t, err)
	_, err = r.Config(context.Background(), ref, got.Config)
	require.NoError(t, err)
	read, err := readThrough(context.Background(), r, ref, image.Descriptor{Digest: manifest.Layers[0].Digest.String(), Size: manifest.Layers[0].Size})
	require.NoError(t, err)

	assert.Equal(t, content, read)
	assert.NotEmpty(t, empty.seen(), "control: the mirror was asked")
}

func TestMirror_TheRegistryStillRefusesAPullItWouldRefuse(t *testing.T) {
	origin, mirror := newFakeRegistry(t), newMirror(t, true)
	d, _ := origin.imageOf(`{}`, []byte("x"))
	mirror.imageOf(`{}`, []byte("x"))
	origin.withAuth(basicAuth, "org", pullSecret)

	_, err := through(t, origin, nil, mirror.url).Manifest(context.Background(), origin.reference(d), amd64)

	require.Error(t, err)
	assert.Empty(t, mirror.seen(), "the mirror was asked for an image the pull may not read")
}

func TestMirror_GetsNoCredentialACallBrings(t *testing.T) {
	for name, plain := range map[string]bool{"over TLS": false, "over plain HTTP": true} {
		t.Run(name, func(t *testing.T) {
			origin, mirror := newFakeRegistry(t), newMirror(t, plain)
			d, _ := origin.imageOf(`{}`, []byte("x"))
			mirror.imageOf(`{}`, []byte("x"))
			origin.withAuth(basicAuth, "org", pullSecret)
			mirror.withAuth(basicAuth, "org", pullSecret)
			right := image.RegistryCredential{Username: "org", Password: pullSecret}
			// The call names the mirror's host too, which changes nothing.
			ctx := image.WithRegistryCredentials(context.Background(), image.RegistryCredentials{origin.host(): right, mirror.host(): right})

			_, err := through(t, origin, nil, mirror.url).Manifest(ctx, origin.reference(d), amd64)

			require.NoError(t, err, "the registry serves what the mirror refuses")
			assert.NotEmpty(t, mirror.seen(), "control: the mirror was asked")
			assert.Zero(t, mirror.authorized, "the mirror was given a credential")
		})
	}
}

func TestMirror_GetsTheNodesCredentialForItsHostOverTLSAlone(t *testing.T) {
	for name, c := range map[string]struct {
		plain bool
		want  bool
	}{"over TLS": {false, true}, "over plain HTTP": {true, false}} {
		t.Run(name, func(t *testing.T) {
			origin, mirror := newFakeRegistry(t), newMirror(t, c.plain)
			d, _ := origin.imageOf(`{}`, []byte("x"))
			mirror.imageOf(`{}`, []byte("x"))
			mirror.withAuth(basicAuth, "node", pullSecret)
			node := func(host string) ociregistry.Credential {
				if host == mirror.host() {
					return ociregistry.Credential{Username: "node", Password: pullSecret}
				}
				return ociregistry.Credential{}
			}

			_, err := through(t, origin, node, mirror.url).Manifest(context.Background(), origin.reference(d), amd64)

			require.NoError(t, err)
			assert.Equal(t, c.want, mirror.authorized > 0)
		})
	}
}

// breaking serves content so that each response ends after at most step bytes
// of what it was asked for, short of the Content-Length it states. It takes a
// range when ranged is set. It counts the requests and keeps their ranges.
func breaking(f *fakeRegistry, digest string, content []byte, step int, ranged bool, ranges *[]string) {
	var mu sync.Mutex
	f.serveBlob(digest, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		*ranges = append(*ranges, r.Header.Get("Range"))
		mu.Unlock()
		from := 0
		if h := r.Header.Get("Range"); ranged && h != "" {
			first, _, _ := strings.Cut(strings.TrimPrefix(h, "bytes="), "-")
			from, _ = strconv.Atoi(first)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, len(content)-1, len(content)))
		}
		if ranged {
			w.Header().Set("Accept-Ranges", "bytes")
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(content)-from))
		if from > 0 {
			w.WriteHeader(http.StatusPartialContent)
		}
		end := min(from+step, len(content))
		w.Write(content[from:end])
		if end < len(content) {
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
	})
}

func TestLayer_ABrokenStreamGoesOnWhereItStopped(t *testing.T) {
	content := []byte(strings.Repeat("0123456789", 2000))
	for name, c := range map[string]struct {
		step   int
		ranged bool
		want   []string
	}{
		"by range":                          {8000, true, []string{"bytes=8000-19999", "bytes=16000-19999"}},
		"by reading again without a range":  {12000, false, []string{}},
		"more often than a source may stop": {4000, true, []string{"bytes=4000-19999", "bytes=8000-19999", "bytes=12000-19999", "bytes=16000-19999"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRegistry(t)
			layer := f.addBlob(content)
			var ranges []string
			breaking(f, layer.Digest, content, c.step, c.ranged, &ranges)
			if !c.ranged {
				// The first response breaks and the next is whole.
				broken := f.blobs[layer.Digest]
				f.serveBlob(layer.Digest, func(w http.ResponseWriter, r *http.Request) {
					if len(ranges) == 0 {
						broken(w, r)
						return
					}
					ranges = append(ranges, r.Header.Get("Range"))
					w.Write(content)
				})
			}

			got, err := readThrough(context.Background(), f.registry(nil), f.reference(layer.Digest), layer)

			require.NoError(t, err)
			assert.Equal(t, content, got)
			// A blob is opened before a range of it is asked for.
			assert.Equal(t, c.want, slices.DeleteFunc(ranges, func(r string) bool { return r == "" }))
		})
	}
}

func TestLayer_AStreamThatNeverGoesOnFails(t *testing.T) {
	content := []byte(strings.Repeat("x", 100))
	f := newFakeRegistry(t)
	layer := f.addBlob(content)
	var requests int
	f.serveBlob(layer.Digest, func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.Header().Set("Content-Length", "100")
		w.Write(content[:10])
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	})

	_, err := readThrough(context.Background(), f.registry(nil), f.reference(layer.Digest), layer)

	require.Error(t, err)
	// The first response advances; three that add nothing end the layer.
	assert.Equal(t, 4, requests)
}

func TestLayer_ABrokenMirrorStreamGoesOnFromTheRegistry(t *testing.T) {
	content := []byte(strings.Repeat("0123456789", 2000))
	origin, mirror := newFakeRegistry(t), newMirror(t, true)
	layer := origin.addBlob(content)
	var ranges []string
	mirror.serveBlob(layer.Digest, func(w http.ResponseWriter, r *http.Request) {
		ranges = append(ranges, r.Header.Get("Range"))
		w.Header().Set("Content-Length", strconv.Itoa(len(content)))
		w.Write(content[:5000])
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	})

	got, err := readThrough(context.Background(), through(t, origin, nil, mirror.url), origin.reference(layer.Digest), layer)

	require.NoError(t, err)
	assert.Equal(t, content, got)
	assert.NotEmpty(t, ranges, "control: the mirror was asked first")
	assert.Equal(t, 1, blobRequests(origin))
}

func TestMirror_BytesThatDoNotVerifyAreBlamedOnIt(t *testing.T) {
	content, other := []byte("the layer"), []byte("not it...")
	origin, mirror := newFakeRegistry(t), newMirror(t, true)
	layer := origin.addBlob(content)
	mirror.serveBlob(layer.Digest, func(w http.ResponseWriter, _ *http.Request) { w.Write(other) })
	r := through(t, origin, nil, mirror.url)
	ref := origin.reference(layer.Digest)

	_, err := readThrough(context.Background(), r, ref, layer)
	require.ErrorIs(t, err, image.ErrNotFromRegistry)

	got, err := readThrough(image.FromRegistryAlone(context.Background()), r, ref, layer)
	require.NoError(t, err)
	assert.Equal(t, content, got)
}

func TestParseMirror_Refuses(t *testing.T) {
	_, err := ociregistry.ParseMirror("http://mirror.example:5000/")
	require.NoError(t, err, "control")
	for _, raw := range []string{"", "mirror.example:5000", "ftp://mirror.example", "https://", "https://user:secret@mirror.example", "https://mirror.example/v2", "https://mirror.example?ns=x", "https://mirror.example#x"} {
		_, err := ociregistry.ParseMirror(raw)
		if assert.Error(t, err, raw) {
			assert.NotContains(t, err.Error(), "secret")
		}
	}
}

// An index or a manifest a repository holds can name another repository's
// content, which a mirror that serves by digest alone would hand over.
func TestMirror_ServesNothingTheRegistryDoesNotHold(t *testing.T) {
	origin, mirror := newFakeRegistry(t), newMirror(t, true)
	// The mirror holds another repository's image whole.
	d, manifest := mirror.imageOf(`{"config":{"Env":["SECRET=1"]}}`, []byte("private layer"))
	body := mirror.manifests[d].body
	platform := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: digest.Digest(d), Size: int64(len(body)), Platform: &ocispec.Platform{OS: amd64.OS, Architecture: amd64.Architecture}}
	index, err := json.Marshal(ocispec.Index{MediaType: ocispec.MediaTypeImageIndex, Manifests: []ocispec.Descriptor{platform}})
	require.NoError(t, err)
	r := through(t, origin, nil, mirror.url)
	config := image.Descriptor{Digest: manifest.Config.Digest.String(), Size: manifest.Config.Size}
	layer := image.Descriptor{Digest: manifest.Layers[0].Digest.String(), Size: manifest.Layers[0].Size}

	_, err = r.Manifest(context.Background(), origin.reference(origin.addManifest(ocispec.MediaTypeImageIndex, index)), amd64)
	assert.ErrorContains(t, err, "platform manifest", "the platform manifest")
	_, err = r.Config(context.Background(), origin.reference(d), config)
	assert.Error(t, err, "the config")
	_, err = readThrough(context.Background(), r, origin.reference(d), layer)
	assert.Error(t, err, "the layer")
	for _, asked := range mirror.seen() {
		assert.NotContains(t, asked, "/blobs/")
		assert.NotContains(t, asked, d)
	}
}

func TestMirror_ASilentOneLeavesTheRegistry(t *testing.T) {
	content := []byte(strings.Repeat("0123456789", 2000))
	for name, sent := range map[string]int{"before it answers": -1, "in the middle of a layer": 5000} {
		t.Run(name, func(t *testing.T) {
			origin, mirror := newFakeRegistry(t), newMirror(t, true)
			layer := origin.addBlob(content)
			released := make(chan struct{})
			mirror.serveBlob(layer.Digest, func(w http.ResponseWriter, r *http.Request) {
				if sent >= 0 {
					w.Header().Set("Content-Length", strconv.Itoa(len(content)))
					w.Write(content[:sent])
					w.(http.Flusher).Flush()
				}
				select {
				case <-r.Context().Done():
				case <-released:
				}
			})
			t.Cleanup(func() { close(released) })
			r := through(t, origin, nil, mirror.url)
			r.SetPatience(100*time.Millisecond, time.Millisecond)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			got, err := readThrough(ctx, r, origin.reference(layer.Digest), layer)

			require.NoError(t, err)
			assert.Equal(t, content, got)
		})
	}
}

// A reader slower than the limit between its reads is not the mirror's silence.
func TestMirror_ASlowReaderDoesNotEndIt(t *testing.T) {
	content := []byte(strings.Repeat("0123456789", 1<<20))
	origin, mirror := newFakeRegistry(t), newMirror(t, true)
	layer := origin.addBlob(content)
	mirror.addBlob(content)
	r := through(t, origin, nil, mirror.url)
	r.SetPatience(100*time.Millisecond, time.Millisecond)

	body, err := r.Layer(context.Background(), origin.reference(layer.Digest), layer)
	require.NoError(t, err)
	defer body.Close()
	first := make([]byte, 10)
	_, err = io.ReadFull(body, first)
	require.NoError(t, err)
	time.Sleep(300 * time.Millisecond)
	rest, err := io.ReadAll(body)

	require.NoError(t, err)
	assert.Equal(t, content, append(first, rest...))
	assert.Equal(t, 1, blobRequests(mirror.fakeRegistry), "the stream was opened again")
	assert.Zero(t, blobRequests(origin))
}

func TestSignedAddressesStayOutOfLogsAndErrors(t *testing.T) {
	var logged syncBuffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	origin, mirror := newFakeRegistry(t), newMirror(t, true)
	layer := origin.addBlob([]byte("layer"))
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	t.Cleanup(storage.Close)
	signed := func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, storage.URL+"/blob?X-Amz-Signature=TOPSECRET", http.StatusTemporaryRedirect)
	}
	mirror.serveBlob(layer.Digest, signed)
	get := origin.blobs[layer.Digest]
	origin.serveBlob(layer.Digest, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			get(w, r)
			return
		}
		signed(w, r)
	})

	_, err := readThrough(context.Background(), through(t, origin, nil, mirror.url), origin.reference(layer.Digest), layer)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "/blob", "control: the error names the address")
	assert.NotContains(t, err.Error(), "TOPSECRET")
	assert.Contains(t, logged.String(), "/blob", "control: the mirror's failure is logged")
	assert.NotContains(t, logged.String(), "TOPSECRET")
}

type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestLayer_ASourceIsNotAskedAgainAtOnce(t *testing.T) {
	f := newFakeRegistry(t)
	layer := f.addBlob([]byte(strings.Repeat("x", 100)))
	var at []time.Time
	f.serveBlob(layer.Digest, func(w http.ResponseWriter, _ *http.Request) {
		at = append(at, time.Now())
		w.Header().Set("Content-Length", "100")
		w.Write(make([]byte, 10))
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	})
	r := f.registry(nil)
	r.SetPatience(time.Minute, 20*time.Millisecond)

	_, err := readThrough(context.Background(), r, f.reference(layer.Digest), layer)

	require.Error(t, err)
	require.Len(t, at, 4)
	// The waits double: 20, 40 and 80 milliseconds.
	assert.GreaterOrEqual(t, at[3].Sub(at[0]), 140*time.Millisecond)
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMirror_ATLSOneSendsNoCredentialOverHTTP(t *testing.T) {
	m, err := ociregistry.ParseMirror("https://mirror.example")
	require.NoError(t, err)
	var sent []string
	transport := ociregistry.MirrorTransport(m, roundTrip(func(r *http.Request) (*http.Response, error) {
		sent = append(sent, r.Header.Get("Authorization"))
		return &http.Response{Body: http.NoBody}, nil
	}))

	for _, url := range []string{"https://mirror.example/token", "http://mirror.example/token"} {
		req := httptest.NewRequest(http.MethodGet, url, nil)
		req.Header.Set("Authorization", "Basic c2VjcmV0")
		resp, err := transport.RoundTrip(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
	}

	assert.Equal(t, []string{"Basic c2VjcmV0", ""}, sent)
}

func TestMirror_IsToldDockerHubByOneName(t *testing.T) {
	for _, name := range []string{"docker.io", "index.docker.io", "registry-1.docker.io"} {
		assert.Equal(t, "docker.io", ociregistry.NamespaceOf(name), name)
	}
	assert.Equal(t, "registry.example:5000", ociregistry.NamespaceOf("registry.example:5000"))
}

// The mirrors the configuration names are the ones asked.
func TestNewFromSources_AsksTheConfiguredMirror(t *testing.T) {
	origin, mirror := newFakeRegistry(t), newMirror(t, true)
	d, manifest := origin.imageOf(`{}`, []byte("layer"))
	mirror.imageOf(`{}`, []byte("layer"))
	ca := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: origin.srv.Certificate().Raw}), 0o600))
	r, err := ociregistry.NewFromSources(ociregistry.Sources{CAFile: ca, Mirrors: map[string][]string{origin.host(): {mirror.url}}})
	require.NoError(t, err)

	got, err := r.Manifest(context.Background(), origin.reference(d), amd64)
	require.NoError(t, err)
	_, err = readThrough(context.Background(), r, origin.reference(d), image.Descriptor{Digest: manifest.Layers[0].Digest.String(), Size: got.Layers[0].Size})
	require.NoError(t, err)

	assert.NotEmpty(t, mirror.seen())
	assert.Zero(t, blobRequests(origin))
}
