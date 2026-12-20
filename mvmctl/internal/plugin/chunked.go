package plugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
)

// DefaultChunkBytes is the largest request body plugin push sends a registry: a blob larger than
// it is uploaded in chunks of it. A registry behind Cloudflare refuses a body over 100 MB.
const DefaultChunkBytes = 50 << 20

// MaxChunkBytes is the largest chunk NewChunked takes: 100 MB, the largest request body a
// registry behind Cloudflare accepts.
const MaxChunkBytes = 100_000_000

// resumes is how many times one chunk is sent again from where the registry says its upload ends,
// after the registry refused the chunk's range with 416.
const resumes = 3

// Chunked pushes through repo as repo does, except a blob over chunk bytes, which it uploads with
// the chunked flow of the OCI distribution specification: a POST that opens an upload session, a
// PATCH per chunk with its Content-Range, each to the Location the last answer named, and a PUT
// with the digest that closes it. The requests go through repo's client, so its credentials and
// retries apply; a chunk's body can be sent again. A chunk the registry refuses with 416, as it
// does when a retry sends a chunk whose first answer was lost, resumes from where the registry's
// upload status says the session ends.
type Chunked struct {
	*remote.Repository
	chunk int64
}

// NewChunked wraps repo, uploading a blob over chunk bytes in chunks; chunk must be positive and
// at most MaxChunkBytes.
func NewChunked(repo *remote.Repository, chunk int64) (*Chunked, error) {
	if chunk <= 0 {
		return nil, fmt.Errorf("a chunk of %d bytes is not positive", chunk)
	}
	if chunk > MaxChunkBytes {
		return nil, fmt.Errorf("a chunk of %d bytes is over %d, the largest body a registry behind Cloudflare accepts", chunk, MaxChunkBytes)
	}
	return &Chunked{Repository: repo, chunk: chunk}, nil
}

// manifestTypes are the media types repo pushes as manifests, which stay on its own path.
var manifestTypes = map[string]bool{
	ocispec.MediaTypeImageManifest:                              true,
	ocispec.MediaTypeImageIndex:                                 true,
	"application/vnd.docker.distribution.manifest.v2+json":      true,
	"application/vnd.docker.distribution.manifest.list.v2+json": true,
}

// Push uploads expected's content, a blob over the chunk size in chunks and anything else as repo
// does. A blob the repository holds already is not sent again.
func (c *Chunked) Push(ctx context.Context, expected ocispec.Descriptor, r io.Reader) error {
	if expected.Size <= c.chunk || manifestTypes[expected.MediaType] {
		return c.Repository.Push(ctx, expected, r)
	}
	ok, err := c.Exists(ctx, expected)
	if err != nil {
		return err
	}
	if ok {
		return nil
	}
	return c.upload(ctx, expected, r)
}

func (c *Chunked) client() remote.Client {
	if c.Client != nil {
		return c.Client
	}
	return auth.DefaultClient
}

func (c *Chunked) upload(ctx context.Context, expected ocispec.Descriptor, r io.Reader) error {
	ref := c.Reference
	ctx = auth.AppendRepositoryScope(ctx, ref, auth.ActionPull, auth.ActionPush)
	scheme := "https"
	if c.PlainHTTP {
		scheme = "http"
	}
	start := &url.URL{Scheme: scheme, Host: ref.Host(), Path: "/v2/" + ref.Repository + "/blobs/uploads/"}
	loc, err := c.send(ctx, http.MethodPost, start, nil, nil, http.StatusAccepted)
	if err != nil {
		return fmt.Errorf("%s: opening the upload: %w", expected.Digest, err)
	}
	h := sha256.New()
	buf := make([]byte, c.chunk)
	var at int64
	for at < expected.Size {
		n, err := io.ReadFull(r, buf[:min(c.chunk, expected.Size-at)])
		if err != nil {
			return fmt.Errorf("%s: reading at %d: %w", expected.Digest, at, err)
		}
		h.Write(buf[:n])
		if loc, err = c.patch(ctx, loc, at, buf[:n]); err != nil {
			return fmt.Errorf("%s: the chunk at %d of %d bytes: %w", expected.Digest, at, expected.Size, err)
		}
		at += int64(n)
	}
	if extra, _ := r.Read(make([]byte, 1)); extra > 0 {
		return fmt.Errorf("%s: %w: the content is longer than %d bytes", expected.Digest, content.ErrTrailingData, expected.Size)
	}
	if got := "sha256:" + hex.EncodeToString(h.Sum(nil)); expected.Digest.Algorithm() != "sha256" || got != expected.Digest.String() {
		return fmt.Errorf("%s: %w: the content read is %s", expected.Digest, content.ErrMismatchedDigest, got)
	}
	q := loc.Query()
	q.Set("digest", expected.Digest.String())
	loc.RawQuery = q.Encode()
	if _, err := c.send(ctx, http.MethodPut, loc, nil, nil, http.StatusCreated); err != nil {
		return fmt.Errorf("%s: closing the upload: %w", expected.Digest, err)
	}
	return nil
}

// patch sends chunk, the blob's bytes from at, to the upload at loc and returns the Location to
// go on at. When the registry refuses the range with 416 it asks the upload's status and sends the
// rest of the chunk from where the session ends, which must lie within the chunk.
func (c *Chunked) patch(ctx context.Context, loc *url.URL, at int64, chunk []byte) (*url.URL, error) {
	end := at + int64(len(chunk))
	from := at
	for resumed := 0; ; resumed++ {
		header := http.Header{
			"Content-Type":  {"application/octet-stream"},
			"Content-Range": {fmt.Sprintf("%d-%d", from, end-1)},
		}
		next, err := c.send(ctx, http.MethodPatch, loc, chunk[from-at:], header, http.StatusAccepted)
		var refused *statusError
		if err == nil || !errors.As(err, &refused) || refused.code != http.StatusRequestedRangeNotSatisfiable || resumed == resumes {
			return next, err
		}
		held, next, err := c.status(ctx, loc)
		if err != nil {
			return nil, fmt.Errorf("after a refused range: %w", err)
		}
		if held < at || held > end {
			return nil, fmt.Errorf("after a refused range the registry holds %d bytes, outside the chunk", held)
		}
		if held == end {
			return next, nil
		}
		loc, from = next, held
	}
}

// status asks the upload at loc how many bytes it holds, and the Location to go on at.
func (c *Chunked) status(ctx context.Context, loc *url.URL) (int64, *url.URL, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, loc.String(), nil)
	if err != nil {
		return 0, nil, err
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent {
		return 0, nil, answerError(resp, http.MethodGet, loc)
	}
	held, err := heldBytes(resp.Header.Get("Range"))
	if err != nil {
		return 0, nil, fmt.Errorf("GET %s: %w", bare(loc), err)
	}
	next, err := location(resp, http.MethodGet, loc)
	return held, next, err
}

// heldBytes reads an upload status's Range, "0-<last offset held>", as the number of bytes held.
// An upload holding nothing and one holding a byte both answer "0-0"; chunks end where a PATCH
// ended, so it is read as nothing.
func heldBytes(r string) (int64, error) {
	last, ok := strings.CutPrefix(r, "0-")
	n, err := strconv.ParseInt(last, 10, 64)
	if !ok || err != nil || n < 0 {
		return 0, fmt.Errorf("the upload status's Range %q is not 0-<offset>", r)
	}
	if n == 0 {
		return 0, nil
	}
	return n + 1, nil
}

// send makes one request of the upload with body and returns the Location of its answer, resolved
// against the request's URL; an answer other than want is a *statusError.
func (c *Chunked) send(ctx context.Context, method string, u *url.URL, body []byte, header http.Header, want int) (*url.URL, error) {
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	maps.Copy(req.Header, header)
	req.ContentLength = int64(len(body))
	resp, err := c.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != want {
		return nil, answerError(resp, method, u)
	}
	if method == http.MethodPut {
		return nil, nil
	}
	return location(resp, method, u)
}

// location is the Location of resp to the request method made at u, resolved against u.
func location(resp *http.Response, method string, u *url.URL) (*url.URL, error) {
	l := resp.Header.Get("Location")
	if l == "" {
		return nil, errors.New(method + " " + bare(u) + ": the answer names no Location")
	}
	return u.Parse(l)
}

// statusError is an answer of the registry other than the one the upload's step expects, with the
// start of the registry's message.
type statusError struct {
	method, where, status, msg string
	code                       int
}

func (e *statusError) Error() string {
	return fmt.Sprintf("%s %s: %s: %s", e.method, e.where, e.status, e.msg)
}

func answerError(resp *http.Response, method string, u *url.URL) error {
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return &statusError{method: method, where: bare(u), status: resp.Status, msg: strings.TrimSpace(string(msg)), code: resp.StatusCode}
}

// bare is u without its query, fragment and user: an upload's Location carries the registry's
// session state in its query, and some registries a signature good for the whole upload.
func bare(u *url.URL) string {
	b := *u
	b.User, b.RawQuery, b.ForceQuery, b.Fragment, b.RawFragment = nil, "", false, "", ""
	return b.String()
}
