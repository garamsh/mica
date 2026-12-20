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

// MaxChunkBytes is the largest chunk NewChunked takes: Cloudflare refuses a request body over
// 100 MB, which is 100 million bytes.
const MaxChunkBytes = 100_000_000

// Chunked pushes through repo as repo does, except a blob over chunk bytes, which it uploads with
// the chunked flow of the OCI distribution specification: a POST that opens an upload session, a
// PATCH per chunk with its Content-Range, each to the Location the last answer named, and a PUT
// with the digest that closes it. The requests go through repo's client, so its credentials and
// retries apply; a chunk's body can be sent again, so a retried chunk is the whole resumption.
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
		return nil, fmt.Errorf("a chunk of %d bytes is over %d bytes (100 MB), the largest request body Cloudflare accepts", chunk, MaxChunkBytes)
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
	rep, err := c.send(ctx, http.MethodPost, start, nil, nil, http.StatusAccepted)
	if err != nil {
		return fmt.Errorf("%s: opening the upload: %w", expected.Digest, err)
	}
	loc := rep.loc
	h := sha256.New()
	buf := make([]byte, c.chunk)
	var at int64
	for at < expected.Size {
		n, err := io.ReadFull(r, buf[:min(c.chunk, expected.Size-at)])
		if err != nil {
			return fmt.Errorf("%s: reading at %d: %w", expected.Digest, at, err)
		}
		h.Write(buf[:n])
		var resumed bool
		if loc, resumed, err = c.chunkAt(ctx, loc, buf[:n], at); err != nil {
			return fmt.Errorf("%s: the chunk at %d of %d bytes: %w", expected.Digest, at, expected.Size, err)
		}
		if resumed {
			// A registry that refuses a range before it has read the body leaves the transport still
			// reading the chunk's bytes, which the next chunk must not overwrite.
			buf = make([]byte, c.chunk)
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

// maxResumes is how many times one chunk is sent again from the registry's offset.
const maxResumes = 3

// chunkAt sends data, the chunk that starts at offset at of the blob, to the upload at loc and
// returns the Location to continue from. When the registry refuses the range with 416, or answers
// with a Range that ends elsewhere than the chunk, it holds a different amount than was sent: the
// upload status says how much, and the rest of the chunk is sent from there. The chunk is the only
// part of the blob kept, so an offset before it cannot be resumed, and a chunk is resumed at most
// maxResumes times. It reports whether it resumed the chunk.
func (c *Chunked) chunkAt(ctx context.Context, loc *url.URL, data []byte, at int64) (*url.URL, bool, error) {
	end := at + int64(len(data))
	from := at
	for resumes := 0; ; resumes++ {
		header := http.Header{
			"Content-Type":  {"application/octet-stream"},
			"Content-Range": {fmt.Sprintf("%d-%d", from, end-1)},
		}
		rep, err := c.send(ctx, http.MethodPatch, loc, data[from-at:], header, http.StatusAccepted)
		var held int64
		var refused *statusError
		switch {
		case err == nil:
			last, ok := rangeEnd(rep.rng)
			if !ok || last+1 == end {
				return rep.loc, resumes > 0, nil
			}
			held, loc = last+1, rep.loc
		case errors.As(err, &refused) && refused.code == http.StatusRequestedRangeNotSatisfiable:
			status, serr := c.status(ctx, loc)
			if serr != nil {
				return nil, resumes > 0, fmt.Errorf("%w; the upload status: %v", err, serr)
			}
			held, loc = status.offset, status.loc
		default:
			return nil, resumes > 0, err
		}
		if held < at || held > end {
			return nil, resumes > 0, fmt.Errorf("the registry holds %d bytes, outside this chunk of %d to %d: cannot resume", held, at, end)
		}
		if held == end {
			return loc, resumes > 0, nil
		}
		if resumes == maxResumes {
			if err != nil {
				return nil, resumes > 0, err
			}
			return nil, resumes > 0, fmt.Errorf("the registry holds %d bytes again after resuming this chunk %d times from %d", held, resumes, from)
		}
		from = held
	}
}

// uploadStatus is what the registry says of an upload: where to continue, and how many bytes it holds.
type uploadStatus struct {
	loc    *url.URL
	offset int64
}

// status asks the registry how much of the upload at loc it holds.
func (c *Chunked) status(ctx context.Context, loc *url.URL) (uploadStatus, error) {
	rep, err := c.send(ctx, http.MethodGet, loc, nil, nil, http.StatusNoContent)
	if err != nil {
		return uploadStatus{}, err
	}
	// An upload holding nothing and one holding a byte both answer "0-0"; chunks end where a PATCH
	// ended, so it is read as nothing.
	var offset int64
	if last, ok := rangeEnd(rep.rng); ok && last > 0 {
		offset = last + 1
	}
	return uploadStatus{loc: rep.loc, offset: offset}, nil
}

// rangeEnd is the last byte a Range header, "0-<end>", says the registry holds.
func rangeEnd(h string) (int64, bool) {
	_, last, ok := strings.Cut(strings.TrimPrefix(strings.TrimSpace(h), "bytes="), "-")
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(last, 10, 64)
	return n, err == nil && n >= 0
}

// statusError is an answer other than the one a request of the upload expects.
type statusError struct {
	method, path, status string
	code                 int
	msg                  string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("%s %s: %s: %s", e.method, e.path, e.status, e.msg)
}

// reply is the part of an answer the upload goes on from: the Location, resolved against the
// request's URL, and the Range, if any.
type reply struct {
	loc *url.URL
	rng string
}

// send makes one request of the upload with body and returns what the answer says of the upload;
// an answer other than want is a *statusError naming the status and the start of the registry's
// message. An error names the path of the URL and never its query, which carries the registry's
// state of the upload.
func (c *Chunked) send(ctx context.Context, method string, u *url.URL, body []byte, header http.Header, want int) (*reply, error) {
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	maps.Copy(req.Header, header)
	req.ContentLength = int64(len(body))
	resp, err := c.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, u.Path, withoutURL(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != want {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, &statusError{method: method, path: u.Path, status: resp.Status, code: resp.StatusCode, msg: strings.TrimSpace(string(msg))}
	}
	rep := &reply{rng: resp.Header.Get("Range")}
	if method == http.MethodPut {
		return rep, nil
	}
	l := resp.Header.Get("Location")
	if l == "" {
		if method == http.MethodGet {
			rep.loc = u
			return rep, nil
		}
		return nil, errors.New(method + " " + u.Path + ": the answer names no Location")
	}
	if rep.loc, err = u.Parse(l); err != nil {
		return nil, fmt.Errorf("%s %s: the Location of the answer: %w", method, u.Path, withoutURL(err))
	}
	return rep, nil
}

// withoutURL is err without the URL a *url.Error carries.
func withoutURL(err error) error {
	if ue := new(url.Error); errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
