package ociregistry

import (
	"context"
	"errors"
	"io"
	"time"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// maxBreaks is how many times in a row a source may end a blob's stream with
// nothing new before the next source is asked.
const maxBreaks = 3

// defaultResumePause is the first wait before a source is asked again for a
// stream that broke, long enough over its tries for a registry that restarts.
const defaultResumePause = time.Second

// resuming reads a blob from its sources in turn. A stream that breaks, or
// ends before the blob does, is opened again at the offset it stopped at, so
// a broken layer costs no other layer and no byte already read. It checks
// nothing: verifying, over it, does.
type resuming struct {
	ctx     context.Context
	desc    ocispec.Descriptor
	sources []source
	body    io.ReadCloser
	read    int64
	breaks  int
	// advanced is whether the open stream has given a byte.
	advanced bool
	// mirrored is whether a byte read came from a mirror.
	mirrored bool
	// pause is the wait before the same source is asked again.
	pause time.Duration
}

// wait waits before the current source is asked again, or until the pull
// ends.
func (r *resuming) wait() {
	select {
	case <-time.After(r.pause << r.breaks):
	case <-r.ctx.Done():
	}
}

// open opens the current source at the offset read, moving to the next one
// when it cannot.
func (r *resuming) open() error {
	for {
		body, err := r.openAt(r.sources[0])
		if err == nil {
			r.body, r.advanced = body, false
			return nil
		}
		switch {
		case r.ctx.Err() != nil:
			return err
		case len(r.sources) > 1:
			r.next(err)
		case r.read > 0 && r.breaks+1 < maxBreaks:
			r.breaks++
			r.wait()
		default:
			return err
		}
	}
}

func (r *resuming) openAt(s source) (io.ReadCloser, error) {
	body, err := s.repo.Blobs().Fetch(r.ctx, r.desc)
	if err != nil || r.read == 0 {
		return body, err
	}
	// A server that takes a range sends the rest alone; from any other the
	// bytes already read are read again and dropped.
	if seeker, ok := body.(io.Seeker); ok {
		if _, err := seeker.Seek(r.read, io.SeekStart); err == nil {
			return body, nil
		}
	}
	if _, err := io.CopyN(io.Discard, body, r.read); err != nil {
		return nil, errors.Join(err, body.Close())
	}
	return body, nil
}

func (r *resuming) next(err error) {
	if m := r.sources[0].mirror; m != "" {
		mirrorFailed(r.ctx, m, err)
	}
	r.sources, r.breaks = r.sources[1:], 0
}

// Read implements io.Reader.
func (r *resuming) Read(p []byte) (int, error) {
	for {
		if r.body == nil {
			if err := r.open(); err != nil {
				return 0, fail(r.ctx, "fetch the layer", err)
			}
		}
		n, err := r.body.Read(p)
		if n > 0 {
			r.read += int64(n)
			r.advanced = true
			r.mirrored = r.mirrored || r.sources[0].mirror != ""
		}
		if err == nil || (errors.Is(err, io.EOF) && r.read >= r.desc.Size) || r.ctx.Err() != nil {
			return n, err
		}
		if r.advanced {
			r.breaks = 0
		} else {
			r.breaks++
		}
		if r.breaks >= maxBreaks {
			if len(r.sources) == 1 {
				return n, err
			}
			r.next(err)
		} else {
			r.wait()
		}
		// The close error of a broken stream says nothing the read did not.
		_ = r.body.Close()
		r.body = nil
		if n > 0 {
			return n, nil
		}
	}
}

// Close implements io.Closer.
func (r *resuming) Close() error {
	if r.body == nil {
		return nil
	}
	return r.body.Close()
}
