package plugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
)

// DefaultChunkBytes is the largest request body plugin push sends a registry: a blob larger than
// it is uploaded in chunks of it. A registry behind Cloudflare refuses a body over 100 MB.
const DefaultChunkBytes = 50 << 20

// Chunked pushes through repo as repo does, except a blob over chunk bytes, which it uploads with
// the chunked flow of the OCI distribution specification: a POST that opens an upload session, a
// PATCH per chunk with its Content-Range, each to the Location the last answer named, and a PUT
// with the digest that closes it. The requests go through repo's client, so its credentials and
// retries apply; a chunk's body can be sent again, so a retried chunk is the whole resumption.
type Chunked struct {
	*remote.Repository
	chunk int64
}

// NewChunked wraps repo, uploading a blob over chunk bytes in chunks; chunk must be positive.
func NewChunked(repo *remote.Repository, chunk int64) (*Chunked, error) {
	if chunk <= 0 {
		return nil, fmt.Errorf("a chunk of %d bytes is not positive", chunk)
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
		header := http.Header{
			"Content-Type":  {"application/octet-stream"},
			"Content-Range": {fmt.Sprintf("%d-%d", at, at+int64(n)-1)},
		}
		if loc, err = c.send(ctx, http.MethodPatch, loc, buf[:n], header, http.StatusAccepted); err != nil {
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

// send makes one request of the upload with body and returns the Location of its answer, resolved
// against the request's URL; an answer other than want is an error naming the status and the
// start of the registry's message.
func (c *Chunked) send(ctx context.Context, method string, u *url.URL, body []byte, header http.Header, want int) (*url.URL, error) {
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	req.ContentLength = int64(len(body))
	resp, err := c.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != want {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("%s %s: %s: %s", method, u.Redacted(), resp.Status, strings.TrimSpace(string(msg)))
	}
	if method == http.MethodPut {
		return nil, nil
	}
	l := resp.Header.Get("Location")
	if l == "" {
		return nil, errors.New(method + " " + u.Redacted() + ": the answer names no Location")
	}
	return u.Parse(l)
}
