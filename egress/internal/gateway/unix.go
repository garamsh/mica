package gateway

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"os"
	"sync"
	"syscall"

	"github.com/garamsh/mvmd/lib/egressapi"
)

// umaskMu is held while ListenUnix narrows the process's umask, which every goroutine shares.
var umaskMu sync.Mutex

// ListenUnix listens on the unix socket at path, mode 0600, after removing a socket a previous
// run left there. It refuses to remove anything at path that is not a socket, and makes no
// directory: the one path is in is its caller's, mode 0700 (ADR 0124 item 6).
func ListenUnix(path string) (net.Listener, error) {
	switch fi, err := os.Lstat(path); {
	case err == nil && fi.Mode().Type() != fs.ModeSocket:
		return nil, fmt.Errorf("%s exists and is not a socket", path)
	case err == nil:
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	case !errors.Is(err, fs.ErrNotExist):
		return nil, err
	}
	umaskMu.Lock()
	defer umaskMu.Unlock()
	// The umask makes the socket 0600 as it is created, with no moment at a looser mode.
	old := syscall.Umask(0o177)
	defer syscall.Umask(old)
	return net.Listen("unix", path)
}

// workspaceOf returns the workspace of st a connection belongs to, by the socket tag names when it
// came in on one, else by its source address src, and the reason for the refusal when none is.
// A socket's connection is its workspace's only while the table still gives the socket to the
// workspace it was opened for, so that a connection accepted before a table moved the path to
// another workspace is never that one's.
func (st *state) workspaceOf(src netip.Addr, tag *socketTag) (egressapi.Allowed, string, bool) {
	if tag == nil {
		a, ok := st.Lookup(src)
		return a, "the source address is no workspace's", ok
	}
	a, ok := st.LookupSocket(tag.path)
	if !ok || socketOf(a, tag.llm) != *tag {
		return egressapi.Allowed{}, "the socket is no workspace's", false
	}
	return a, "", true
}

// socketTag names the socket a connection came in on: its path, whether it is the LLM listener's
// rather than the proxy's, and the workspace the table it was opened for gave it to.
type socketTag struct {
	path      string
	llm       bool
	workspace string
}

// socketOf returns the tag of the socket of a workspace of the rules: a's proxy socket, or its LLM
// socket when llm is set.
func socketOf(a egressapi.Allowed, llm bool) socketTag {
	if llm {
		return socketTag{path: a.LLMSocket, llm: true, workspace: a.ID}
	}
	return socketTag{path: a.Socket, workspace: a.ID}
}

// socketListener is a listener of a workspace's LLM socket, whose connections carry its tag to the
// LLM listener's handler through socketContext.
type socketListener struct {
	net.Listener
	tag socketTag
}

func (l socketListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &socketConn{Conn: c, tag: l.tag}, nil
}

// socketConn is a connection socketListener accepted.
type socketConn struct {
	net.Conn
	tag socketTag
}

// CloseWrite ends the connection's sending side, which the embedded net.Conn's method set hides.
func (c *socketConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return c.Conn.Close()
}

// socketKey is the context key of the socketTag of the connection a request came in on.
type socketKey struct{}

// socketContext is the LLM listener's http.Server.ConnContext: a connection socketListener
// accepted carries its tag into each of its requests' contexts.
func socketContext(ctx context.Context, c net.Conn) context.Context {
	if sc, ok := c.(*socketConn); ok {
		return context.WithValue(ctx, socketKey{}, sc.tag)
	}
	return ctx
}

// socketOfRequest returns the tag of the socket r came in on, and false when it came in over TCP.
func socketOfRequest(r *http.Request) (socketTag, bool) {
	t, ok := r.Context().Value(socketKey{}).(socketTag)
	return t, ok
}
