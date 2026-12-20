package plugin_test

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	godigest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/retry"

	libplugin "github.com/garamsh/mvmd/lib/plugin"
	"github.com/garamsh/mvmd/mvmctl/internal/plugin"
)

const bodyLimit = 1 << 20

// fakeRegistry is an OCI distribution registry of one repository that refuses any request body
// over bodyLimit with 413, as Cloudflare's edge refuses one over 100 MB, and takes chunked uploads.
type fakeRegistry struct {
	mu        sync.Mutex
	blobs     map[string][]byte
	manifests map[string][]byte
	uploads   map[string][]byte
	// failPatch is the number of PATCH requests still to answer with 503 before taking them.
	failPatch int
	// dropPatch is the number of PATCH requests still to take and then answer with 503, as when
	// the answer to a chunk the registry took is lost.
	dropPatch int
	// base, when set, makes each Location absolute on it.
	base string
	// query is added to each Location's query, as a registry's signature for the upload.
	query   string
	posts   int
	patches int
	largest int64
}

func newFakeRegistry() *fakeRegistry {
	return &fakeRegistry{blobs: map[string][]byte{}, manifests: map[string][]byte{}, uploads: map[string][]byte{}}
}

func digestOf(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

func (f *fakeRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, err := io.ReadAll(io.LimitReader(r.Body, bodyLimit+1))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if len(body) > bodyLimit || r.ContentLength > bodyLimit {
		http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
		return
	}
	f.largest = max(f.largest, int64(len(body)))
	const repo = "/v2/plugins/node/"
	if !strings.HasPrefix(r.URL.Path, repo) {
		http.NotFound(w, r)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, repo)
	switch {
	case strings.HasPrefix(rest, "blobs/uploads/"):
		f.upload(w, r, strings.TrimPrefix(rest, "blobs/uploads/"), body)
	case strings.HasPrefix(rest, "blobs/"):
		b, ok := f.blobs[strings.TrimPrefix(rest, "blobs/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		w.Header().Set("Docker-Content-Digest", digestOf(b))
		if r.Method == http.MethodGet {
			_, _ = w.Write(b)
		}
	case strings.HasPrefix(rest, "manifests/"):
		ref := strings.TrimPrefix(rest, "manifests/")
		if r.Method == http.MethodPut {
			f.manifests[ref], f.manifests[digestOf(body)] = body, body
			w.Header().Set("Docker-Content-Digest", digestOf(body))
			w.WriteHeader(http.StatusCreated)
			return
		}
		m, ok := f.manifests[ref]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
		w.Header().Set("Content-Length", strconv.Itoa(len(m)))
		w.Header().Set("Docker-Content-Digest", digestOf(m))
		if r.Method == http.MethodGet {
			_, _ = w.Write(m)
		}
	default:
		http.NotFound(w, r)
	}
}

// upload serves the upload session id: POST opens one, PATCH appends a chunk whose Content-Range
// starts where the session ends, PUT appends its body and stores the blob under the digest asked.
func (f *fakeRegistry) upload(w http.ResponseWriter, r *http.Request, id string, body []byte) {
	next := func(id string, status int) {
		w.Header().Set("Location", f.base+"/v2/plugins/node/blobs/uploads/"+id+"?state="+strconv.Itoa(len(f.uploads[id]))+f.query)
		w.Header().Set("Range", fmt.Sprintf("0-%d", max(len(f.uploads[id])-1, 0)))
		w.WriteHeader(status)
	}
	switch r.Method {
	case http.MethodPost:
		f.posts++
		id = strconv.Itoa(f.posts)
		f.uploads[id] = []byte{}
		next(id, http.StatusAccepted)
	case http.MethodGet:
		if _, ok := f.uploads[id]; !ok {
			http.NotFound(w, r)
			return
		}
		next(id, http.StatusNoContent)
	case http.MethodPatch:
		if f.failPatch > 0 {
			f.failPatch--
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		f.patches++
		have, ok := f.uploads[id]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("state") != strconv.Itoa(len(have)) ||
			r.Header.Get("Content-Range") != fmt.Sprintf("%d-%d", len(have), len(have)+len(body)-1) {
			http.Error(w, "range", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		f.uploads[id] = append(have, body...)
		if f.dropPatch > 0 {
			f.dropPatch--
			http.Error(w, "lost", http.StatusServiceUnavailable)
			return
		}
		next(id, http.StatusAccepted)
	case http.MethodPut:
		have, ok := f.uploads[id]
		if !ok {
			http.NotFound(w, r)
			return
		}
		b := append(have, body...)
		if d := r.URL.Query().Get("digest"); d != digestOf(b) {
			http.Error(w, "digest", http.StatusBadRequest)
			return
		}
		delete(f.uploads, id)
		f.blobs[digestOf(b)] = b
		w.WriteHeader(http.StatusCreated)
	default:
		http.Error(w, "method", http.StatusMethodNotAllowed)
	}
}

// bigLayout is a layout whose usr layer is 3.5 MiB of random bytes, over three chunks of bodyLimit.
func bigLayout(t *testing.T) (string, []byte) {
	t.Helper()
	dir := t.TempDir()
	usr := make([]byte, 7<<19)
	_, _ = rand.Read(usr)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "usr.erofs"), usr, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "etc.erofs"), []byte("etc image"), 0o600))
	_, err := plugin.AddToLayout(t.Context(), filepath.Join(dir, "layout"), config(), []plugin.Layer{
		{MediaType: libplugin.MediaTypeUsrLayer, Path: filepath.Join(dir, "usr.erofs")},
		{MediaType: libplugin.MediaTypeEtcLayer, Path: filepath.Join(dir, "etc.erofs")},
	})
	require.NoError(t, err)
	return filepath.Join(dir, "layout"), usr
}

func repository(t *testing.T, srv *httptest.Server) *remote.Repository {
	t.Helper()
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	repo, err := remote.NewRepository(u.Host + "/plugins/node")
	require.NoError(t, err)
	repo.PlainHTTP = true
	repo.Client = &auth.Client{Client: retry.DefaultClient, Cache: auth.NewCache()}
	return repo
}

func TestChunked_PushesABlobOverTheBodyLimitInChunks(t *testing.T) {
	reg := newFakeRegistry()
	srv := httptest.NewServer(reg)
	t.Cleanup(srv.Close)
	dir, usr := bigLayout(t)
	target, err := plugin.NewChunked(repository(t, srv), bodyLimit)
	require.NoError(t, err)

	pushed, err := plugin.Push(t.Context(), dir, target, nil)
	require.NoError(t, err)
	require.Len(t, pushed, 1)
	assert.Equal(t, usr, reg.blobs[digestOf(usr)], "the blob stored under its digest is the layer")
	assert.Equal(t, 4, reg.patches, "3.5 MiB in chunks of 1 MiB")
	assert.Equal(t, int64(bodyLimit), reg.largest)
	assert.Contains(t, reg.manifests, "1.6.3-debian-12-amd64")

	posts := reg.posts
	_, err = plugin.Push(t.Context(), dir, target, nil)
	require.NoError(t, err)
	assert.Equal(t, posts, reg.posts, "a blob the registry holds is not uploaded again")
}

func TestChunked_RetriesAChunkTheRegistryFailed(t *testing.T) {
	reg := newFakeRegistry()
	reg.failPatch = 1
	srv := httptest.NewServer(reg)
	t.Cleanup(srv.Close)
	dir, usr := bigLayout(t)
	target, err := plugin.NewChunked(repository(t, srv), bodyLimit)
	require.NoError(t, err)

	_, err = plugin.Push(t.Context(), dir, target, nil)
	require.NoError(t, err)
	assert.Equal(t, usr, reg.blobs[digestOf(usr)])
}

func TestChunked_ARegistryThatRefusesTheRangeFailsNamingTheChunk(t *testing.T) {
	reg := newFakeRegistry()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch && r.Header.Get("Content-Range") != "0-1048575" {
			http.Error(w, "range", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	dir, _ := bigLayout(t)
	target, err := plugin.NewChunked(repository(t, srv), bodyLimit)
	require.NoError(t, err)

	_, err = plugin.Push(t.Context(), dir, target, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the chunk at 1048576 of 3670016 bytes")
	assert.Contains(t, err.Error(), "416")
}

// The single PUT the repository makes alone is what the registry refuses.
func TestPush_WithoutChunksIsRefusedOverTheBodyLimit(t *testing.T) {
	srv := httptest.NewServer(newFakeRegistry())
	t.Cleanup(srv.Close)
	dir, _ := bigLayout(t)

	_, err := plugin.Push(t.Context(), dir, repository(t, srv), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "413")
}

func TestNewChunked_RefusesAChunkThatIsNotPositiveOrOver100MB(t *testing.T) {
	_, err := plugin.NewChunked(&remote.Repository{}, 0)
	assert.Error(t, err)
	_, err = plugin.NewChunked(&remote.Repository{}, plugin.MaxChunkBytes+1)
	assert.ErrorContains(t, err, "100000000")
	_, err = plugin.NewChunked(&remote.Repository{}, plugin.MaxChunkBytes)
	assert.NoError(t, err, "100 MB itself is taken")
}

// A chunk the registry took whose answer was lost is sent again by the retry, refused with 416,
// and the upload goes on from where the registry's status says the session ends.
func TestChunked_ResumesFromTheUploadStatusAfterARefusedRange(t *testing.T) {
	reg := newFakeRegistry()
	reg.dropPatch = 1
	srv := httptest.NewServer(reg)
	t.Cleanup(srv.Close)
	dir, usr := bigLayout(t)
	target, err := plugin.NewChunked(repository(t, srv), bodyLimit)
	require.NoError(t, err)

	_, err = plugin.Push(t.Context(), dir, target, nil)
	require.NoError(t, err)
	assert.Equal(t, usr, reg.blobs[digestOf(usr)])
	assert.Zero(t, reg.dropPatch, "a chunk's answer was lost")
}

// A registry that asks for a token has every request of the upload, the chunks too, carry it, and
// is asked for one with the push scope.
func TestChunked_UploadsWithTheRegistrysToken(t *testing.T) {
	reg := newFakeRegistry()
	var mu sync.Mutex
	var scopes []string
	unauthorized := 0
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			mu.Lock()
			scopes = append(scopes, r.URL.Query()["scope"]...)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"token":"t1"}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer t1" {
			mu.Lock()
			unauthorized++
			mu.Unlock()
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+srv.URL+`/token",service="fake",scope="repository:plugins/node:pull,push"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	dir, usr := bigLayout(t)
	target, err := plugin.NewChunked(repository(t, srv), bodyLimit)
	require.NoError(t, err)

	_, err = plugin.Push(t.Context(), dir, target, nil)
	require.NoError(t, err)
	assert.Equal(t, usr, reg.blobs[digestOf(usr)])
	assert.Equal(t, 4, reg.patches)
	assert.Positive(t, unauthorized, "the registry asked for the token")
	assert.Contains(t, scopes, "repository:plugins/node:pull,push")
}

// An absolute Location is where the next request of the upload goes.
func TestChunked_FollowsAnAbsoluteLocation(t *testing.T) {
	reg := newFakeRegistry()
	srv := httptest.NewServer(reg)
	t.Cleanup(srv.Close)
	reg.base = srv.URL
	dir, usr := bigLayout(t)
	target, err := plugin.NewChunked(repository(t, srv), bodyLimit)
	require.NoError(t, err)

	_, err = plugin.Push(t.Context(), dir, target, nil)
	require.NoError(t, err)
	assert.Equal(t, usr, reg.blobs[digestOf(usr)])
	assert.Equal(t, 4, reg.patches)
}

// Content whose digest is not the descriptor's is not committed; the same content under its own
// digest is.
func TestChunked_RefusesContentWhoseDigestIsNotTheDescriptors(t *testing.T) {
	reg := newFakeRegistry()
	srv := httptest.NewServer(reg)
	t.Cleanup(srv.Close)
	target, err := plugin.NewChunked(repository(t, srv), bodyLimit)
	require.NoError(t, err)
	data := make([]byte, 3*bodyLimit/2)
	_, _ = rand.Read(data)
	desc := ocispec.Descriptor{MediaType: libplugin.MediaTypeUsrLayer, Digest: godigest.FromBytes([]byte("other")), Size: int64(len(data))}

	err = target.Push(t.Context(), desc, bytes.NewReader(data))
	require.ErrorIs(t, err, content.ErrMismatchedDigest)
	assert.Empty(t, reg.blobs, "nothing is committed")

	desc.Digest = godigest.FromBytes(data)
	require.NoError(t, target.Push(t.Context(), desc, bytes.NewReader(data)))
	assert.Equal(t, data, reg.blobs[digestOf(data)])
}

// An error names the upload's path and leaves out the query of its Location.
func TestChunked_AnErrorLeavesOutTheLocationsQuery(t *testing.T) {
	reg := newFakeRegistry()
	reg.query = "&signature=secret"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			http.Error(w, "refused", http.StatusBadRequest)
			return
		}
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	dir, _ := bigLayout(t)
	target, err := plugin.NewChunked(repository(t, srv), bodyLimit)
	require.NoError(t, err)

	_, err = plugin.Push(t.Context(), dir, target, nil)
	require.Error(t, err)
	assert.Regexp(t, `PATCH `+regexp.QuoteMeta(srv.URL)+`/v2/plugins/node/blobs/uploads/\d+: 400`, err.Error())
	assert.NotContains(t, err.Error(), "secret")
	assert.NotContains(t, err.Error(), "state=")
}
