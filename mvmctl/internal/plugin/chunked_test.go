package plugin_test

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	oraserr "oras.land/oras-go/v2/content"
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
	posts     int
	patches   int
	largest   int64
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
	next := func(id string) {
		w.Header().Set("Location", "/v2/plugins/node/blobs/uploads/"+id+"?state="+strconv.Itoa(len(f.uploads[id])))
		w.Header().Set("Range", fmt.Sprintf("0-%d", max(len(f.uploads[id])-1, 0)))
		w.WriteHeader(http.StatusAccepted)
	}
	switch r.Method {
	case http.MethodPost:
		f.posts++
		id = strconv.Itoa(f.posts)
		f.uploads[id] = []byte{}
		next(id)
	case http.MethodGet:
		if _, ok := f.uploads[id]; !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Location", "/v2/plugins/node/blobs/uploads/"+id+"?state="+strconv.Itoa(len(f.uploads[id])))
		w.Header().Set("Range", fmt.Sprintf("0-%d", max(len(f.uploads[id])-1, 0)))
		w.WriteHeader(http.StatusNoContent)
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
		next(id)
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

func TestNewChunked_RefusesAChunkThatIsNotPositive(t *testing.T) {
	_, err := plugin.NewChunked(&remote.Repository{}, 0)
	assert.Error(t, err)
}

// tokenRegistry fronts reg with the Bearer flow of a token registry: a request without the token
// is answered 401 naming the token endpoint, which gives the token to a request for the push scope.
func tokenRegistry(t *testing.T, reg *fakeRegistry) (*httptest.Server, *[]string) {
	t.Helper()
	const token = "chunk-token"
	var mu sync.Mutex
	var scopes []string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			mu.Lock()
			scopes = append(scopes, r.URL.Query().Get("scope"))
			mu.Unlock()
			_, _ = io.WriteString(w, `{"token":"`+token+`"}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+srv.URL+`/token",service="fake"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &scopes
}

func TestChunked_AuthenticatesEveryRequestOfTheUploadWithTheToken(t *testing.T) {
	reg := newFakeRegistry()
	srv, scopes := tokenRegistry(t, reg)
	dir, usr := bigLayout(t)
	target, err := plugin.NewChunked(repository(t, srv), bodyLimit)
	require.NoError(t, err)

	_, err = plugin.Push(t.Context(), dir, target, nil)
	require.NoError(t, err)
	assert.Equal(t, usr, reg.blobs[digestOf(usr)])
	assert.Equal(t, 4, reg.patches, "every chunk got through the token check")
	assert.Contains(t, strings.Join(*scopes, " "), "repository:plugins/node:pull,push", "the token was asked for the push scope")
}

func TestChunked_FollowsAnAbsoluteLocation(t *testing.T) {
	reg := newFakeRegistry()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		reg.ServeHTTP(rec, r)
		maps.Copy(w.Header(), rec.Header())
		if l := w.Header().Get("Location"); strings.HasPrefix(l, "/") {
			w.Header().Set("Location", srv.URL+l)
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	t.Cleanup(srv.Close)
	dir, usr := bigLayout(t)
	target, err := plugin.NewChunked(repository(t, srv), bodyLimit)
	require.NoError(t, err)

	_, err = plugin.Push(t.Context(), dir, target, nil)
	require.NoError(t, err)
	assert.Equal(t, usr, reg.blobs[digestOf(usr)])
	assert.Equal(t, 4, reg.patches)
}

func TestChunked_ADigestTheRegistryRefusesOnTheClosingPutFailsNamingIt(t *testing.T) {
	reg := newFakeRegistry()
	dir, usr := bigLayout(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Query().Get("digest") == digestOf(usr) {
			http.Error(w, `{"errors":[{"code":"DIGEST_INVALID"}]}`, http.StatusBadRequest)
			return
		}
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	target, err := plugin.NewChunked(repository(t, srv), bodyLimit)
	require.NoError(t, err)

	_, err = plugin.Push(t.Context(), dir, target, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), digestOf(usr))
	assert.Contains(t, err.Error(), "closing the upload")
	assert.Contains(t, err.Error(), "DIGEST_INVALID")
	assert.NotContains(t, reg.blobs, digestOf(usr))
}

// A chunk the registry stored but answered 416, as when the answer was lost: the upload status
// says it holds the chunk, so the push goes on with the next.
func TestChunked_ResumesFromTheRegistrysOffsetAfterA416ForAChunkItHolds(t *testing.T) {
	reg := newFakeRegistry()
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch && r.Header.Get("Content-Range") == "1048576-2097151" {
			lost := false
			once.Do(func() { lost = true })
			if lost {
				reg.ServeHTTP(httptest.NewRecorder(), r)
				http.Error(w, "range", http.StatusRequestedRangeNotSatisfiable)
				return
			}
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
	assert.Equal(t, 4, reg.patches, "the chunk the registry held was not sent again")
}

// A registry that keeps half of a chunk and says so in its Range: the rest of the chunk is sent.
func TestChunked_SendsTheRestOfAChunkTheRegistryKeptHalfOf(t *testing.T) {
	reg := newFakeRegistry()
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch && r.Header.Get("Content-Range") == "1048576-2097151" {
			short := false
			once.Do(func() { short = true })
			if short {
				body, _ := io.ReadAll(r.Body)
				half := body[:len(body)/2]
				r.Body = io.NopCloser(strings.NewReader(string(half)))
				r.ContentLength = int64(len(half))
				r.Header.Set("Content-Range", fmt.Sprintf("1048576-%d", 1048576+len(half)-1))
			}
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
}

// A registry that holds fewer bytes than the chunk starts at has lost what the push no longer has.
func TestChunked_FailsWhenTheRegistryHoldsLessThanTheChunkStartsAt(t *testing.T) {
	reg := newFakeRegistry()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch && r.Header.Get("Content-Range") == "2097152-3145727" {
			w.Header().Set("Location", r.URL.String())
			http.Error(w, "range", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/blobs/uploads/") {
			w.Header().Set("Range", "0-99")
			w.WriteHeader(http.StatusNoContent)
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
	assert.Contains(t, err.Error(), "the registry holds 100 bytes")
	assert.Contains(t, err.Error(), "the chunk at 2097152")
}

// secretState is the state token a registry puts in the Location of an upload.
const secretState = "s3cr3t-upload-state"

func secretLocations(reg *fakeRegistry, h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			rec := httptest.NewRecorder()
			reg.ServeHTTP(rec, r)
			maps.Copy(w.Header(), rec.Header())
			w.Header().Set("Location", rec.Header().Get("Location")+"&token="+secretState)
			w.WriteHeader(rec.Code)
		case http.MethodPatch:
			h(w, r)
		default:
			reg.ServeHTTP(w, r)
		}
	})
}

func TestChunked_AnErrorNamesThePathOfTheLocationAndNotItsQuery(t *testing.T) {
	reg := newFakeRegistry()
	dir, _ := bigLayout(t)
	for name, handler := range map[string]http.HandlerFunc{
		"a refused chunk": func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "no", http.StatusForbidden)
		},
		"a broken connection": func(w http.ResponseWriter, r *http.Request) {
			conn, _, err := w.(http.Hijacker).Hijack()
			require.NoError(t, err)
			_ = conn.Close()
		},
		"an answer without a Location": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusAccepted)
		},
		"an unparsable Location": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "http://[bad/?token="+secretState)
			w.WriteHeader(http.StatusAccepted)
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(secretLocations(reg, handler))
			t.Cleanup(srv.Close)
			repo := repository(t, srv)
			repo.Client = &auth.Client{Client: http.DefaultClient}
			target, err := plugin.NewChunked(repo, bodyLimit)
			require.NoError(t, err)

			_, err = plugin.Push(t.Context(), dir, target, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "/v2/plugins/node/blobs/uploads/")
			assert.NotContains(t, err.Error(), secretState)
			assert.NotContains(t, err.Error(), "token=")
		})
	}
}

func TestNewChunked_RefusesAChunkOverCloudflaresBodyLimit(t *testing.T) {
	_, err := plugin.NewChunked(&remote.Repository{}, plugin.MaxChunkBytes+1)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Cloudflare")
	assert.Contains(t, err.Error(), "100 MB")

	_, err = plugin.NewChunked(&remote.Repository{}, plugin.MaxChunkBytes)
	assert.NoError(t, err, "a chunk of the limit itself is taken")
}

// A registry that keeps a quarter of a chunk each time takes it in four sends: three resumes.
func TestChunked_ResumesAChunkUpToThreeTimes(t *testing.T) {
	reg := newFakeRegistry()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var from, to int
		if _, err := fmt.Sscanf(r.Header.Get("Content-Range"), "%d-%d", &from, &to); err == nil && r.Method == http.MethodPatch && from >= 1048576 && from < 2097152 {
			body, _ := io.ReadAll(r.Body)
			quarter := body[:min(len(body), 262144)]
			r.Body = io.NopCloser(strings.NewReader(string(quarter)))
			r.ContentLength = int64(len(quarter))
			r.Header.Set("Content-Range", fmt.Sprintf("%d-%d", from, from+len(quarter)-1))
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
}

// An upload that holds nothing answers "0-0", which is not a byte held.
func TestChunked_ReadsAnEmptyUploadsStatusAsNothingHeld(t *testing.T) {
	reg := newFakeRegistry()
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch && r.Header.Get("Content-Range") == "0-1048575" {
			refuse := false
			once.Do(func() { refuse = true })
			if refuse {
				w.Header().Set("Location", r.URL.String())
				http.Error(w, "range", http.StatusRequestedRangeNotSatisfiable)
				return
			}
		}
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/blobs/uploads/") {
			rec := httptest.NewRecorder()
			reg.ServeHTTP(rec, r)
			w.Header().Set("Location", rec.Header().Get("Location"))
			w.Header().Set("Range", "0-0")
			w.WriteHeader(http.StatusNoContent)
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
}

// Content whose digest is not the descriptor's is not committed.
func TestChunked_RefusesContentWhoseDigestIsNotTheDescriptors(t *testing.T) {
	reg := newFakeRegistry()
	srv := httptest.NewServer(reg)
	t.Cleanup(srv.Close)
	content := make([]byte, 3<<19)
	_, _ = rand.Read(content)
	other := make([]byte, len(content))
	_, _ = rand.Read(other)
	target, err := plugin.NewChunked(repository(t, srv), bodyLimit)
	require.NoError(t, err)

	err = target.Push(t.Context(), ocispec.Descriptor{
		MediaType: "application/octet-stream", Digest: digest.Digest(digestOf(content)), Size: int64(len(content)),
	}, strings.NewReader(string(other)))
	require.Error(t, err)
	assert.ErrorIs(t, err, oraserr.ErrMismatchedDigest)
	assert.Empty(t, reg.blobs)
}

// A registry that keeps a fifth of a chunk each time would need a fourth resume: the push stops after
// the third, four sends of the chunk in all, naming the chunk and what the registry holds. The
// control keeps a quarter, which three resumes finish.
func TestChunked_FailsAChunkThatNeedsMoreThanThreeResumes(t *testing.T) {
	for name, c := range map[string]struct {
		keep    int
		wantErr bool
	}{
		"a quarter kept each time": {keep: 262144},
		"a fifth kept each time":   {keep: 209715, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			reg := newFakeRegistry()
			var mu sync.Mutex
			sends := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var from, to int
				if _, err := fmt.Sscanf(r.Header.Get("Content-Range"), "%d-%d", &from, &to); err == nil && r.Method == http.MethodPatch && from >= 1048576 && from < 2097152 {
					mu.Lock()
					sends++
					mu.Unlock()
					body, _ := io.ReadAll(r.Body)
					kept := body[:min(len(body), c.keep)]
					r.Body = io.NopCloser(strings.NewReader(string(kept)))
					r.ContentLength = int64(len(kept))
					r.Header.Set("Content-Range", fmt.Sprintf("%d-%d", from, from+len(kept)-1))
				}
				reg.ServeHTTP(w, r)
			}))
			t.Cleanup(srv.Close)
			dir, usr := bigLayout(t)
			target, err := plugin.NewChunked(repository(t, srv), bodyLimit)
			require.NoError(t, err)

			_, err = plugin.Push(t.Context(), dir, target, nil)
			mu.Lock()
			assert.Equal(t, 4, sends, "the chunk is sent once and resumed three times")
			mu.Unlock()
			if !c.wantErr {
				require.NoError(t, err)
				assert.Equal(t, usr, reg.blobs[digestOf(usr)])
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "the chunk at 1048576")
			assert.Contains(t, err.Error(), fmt.Sprintf("the registry holds %d bytes again after resuming this chunk 3 times", 1048576+4*c.keep))
			assert.NotContains(t, reg.blobs, digestOf(usr), "no blob is closed")
		})
	}
}
