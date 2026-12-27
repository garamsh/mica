package ociregistry_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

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

func blobRequests(f *fakeRegistry) int {
	n := 0
	for _, p := range f.seen() {
		if strings.Contains(p, "/blobs/") {
			n++
		}
	}
	return n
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
