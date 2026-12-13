package api

import (
	"context"
	"io"
	"net/http"
	"sync"

	"github.com/garamsh/mvmd/lib/hostapi"
)

// Local returns a client of the host API that reaches its operations in process, with no listener,
// TLS or role: how the single-host Machine API calls hostd's microVM, snapshot and guest code (naru ADR
// 0146 item 1).
func (s *Server) Local() *hostapi.Client {
	return hostapi.NewClient("http://hostd", &http.Client{Transport: inProcess{s.recovering(s.routes())}})
}

// inProcess is an http.RoundTripper that answers a request with a handler in the same process. The
// response is returned once the handler has begun it, and its body is read as the handler writes it,
// so a stream (an exec session's output) reaches its reader while it runs.
type inProcess struct{ h http.Handler }

func (p inProcess) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body == nil {
		r.Body = http.NoBody
	}
	ctx, cancel := context.WithCancel(r.Context())
	pr, pw := io.Pipe()
	w := &answer{header: http.Header{}, pw: pw, began: make(chan struct{})}
	go func() {
		defer cancel()
		p.h.ServeHTTP(w, r.WithContext(ctx))
		w.begin(http.StatusOK)
		_ = pw.Close()
	}()
	select {
	case <-w.began:
	case <-ctx.Done():
		_ = pr.Close()
		return nil, ctx.Err()
	}
	return &http.Response{
		StatusCode: w.status, Status: http.StatusText(w.status), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: w.sent, Body: &answerBody{PipeReader: pr, cancel: cancel}, ContentLength: -1, Request: r,
	}, nil
}

// answerBody is the body of an in-process response: closing it ends the handler that writes it.
type answerBody struct {
	*io.PipeReader
	cancel context.CancelFunc
}

func (b *answerBody) Close() error {
	b.cancel()
	return b.PipeReader.Close()
}

// answer is the http.ResponseWriter of an in-process request: its status and header, which are
// fixed when the answer begins, and its body, which is written to a pipe.
type answer struct {
	header http.Header
	pw     *io.PipeWriter
	began  chan struct{}
	once   sync.Once
	status int
	sent   http.Header
}

func (a *answer) Header() http.Header { return a.header }

// begin fixes the status and the header the first time it is called.
func (a *answer) begin(status int) {
	a.once.Do(func() {
		a.status, a.sent = status, a.header.Clone()
		close(a.began)
	})
}

func (a *answer) WriteHeader(status int) { a.begin(status) }

func (a *answer) Write(b []byte) (int, error) {
	a.begin(http.StatusOK)
	return a.pw.Write(b)
}

// Flush begins the answer, so a reader of a stream with nothing yet to say has its headers.
func (a *answer) Flush() { a.begin(http.StatusOK) }
