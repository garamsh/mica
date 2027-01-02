package clientsocket

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/lib/hostapi"
)

// stopGrace is how long the calls in progress have to end at a Close.
const stopGrace = 5 * time.Second

// socket is one client socket, changed with Sockets.changing held, and its object
// with Sockets.mu too.
type socket struct {
	object hostapi.Socket
	// serving is nil while the socket is not served.
	serving *serving
}

// serving is a socket's listener, from its start to its end.
type serving struct {
	net.Listener
	sockets *Sockets
	name    string
	// ended is guarded by Sockets.mu.
	ended bool
}

// connection is a connection of a socket.
type connection struct {
	of *serving
	// taken says that a handler took it from the server, and that it ends with
	// the handler.
	taken bool
}

// connectionKey is the context key of the net.Conn a request came on.
type connectionKey struct{}

// server serves every socket. What comes on one is known by its connection.
func (s *Sockets) server() *http.Server {
	srv := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
		Protocols:         new(http.Protocols),
		ConnContext: func(ctx context.Context, conn net.Conn) context.Context {
			return context.WithValue(ctx, connectionKey{}, conn)
		},
		ConnState: s.follow,
	}
	srv.Protocols.SetHTTP1(true)
	srv.Protocols.SetUnencryptedHTTP2(true)
	return srv
}

// Serve serves every socket kept and, from then on, those that are put. api
// serves the calls, and asks s who calls and what the caller may do. It takes
// off what an earlier run left of sockets that are gone.
func (s *Sockets) Serve(api http.Handler) error {
	s.changing.Lock()
	defer s.changing.Unlock()
	left, err := takeDir(s.served)
	if err != nil {
		return fmt.Errorf("the directory the client sockets are served in: %w", err)
	}
	for _, entry := range left {
		if entry.IsDir() && s.held[entry.Name()] == nil {
			s.clear(entry.Name())
		}
	}
	s.srv.Handler = s.followed(api)
	for _, socket := range s.held {
		if err := s.start(socket); err != nil {
			return err
		}
	}
	return nil
}

// takeDir makes the directory the sockets are served in, or takes one that is
// empty, and marks it. It answers what is in it. One with something in it and no
// mark is another's, whose mode and directories are not to be changed.
func takeDir(dir string) ([]os.DirEntry, error) {
	// Others pass through it to the directory that is theirs, and do not list it.
	if err := os.MkdirAll(dir, 0o711); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	marked := slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() == mark })
	if !marked && len(entries) > 0 {
		return nil, fmt.Errorf("%s holds %s, which is not mica-host's: it has to be a directory of its own", dir, entries[0].Name())
	}
	if !marked {
		if err := os.WriteFile(filepath.Join(dir, mark), nil, 0o600); err != nil {
			return nil, err
		}
	}
	return entries, os.Chmod(dir, 0o711)
}

// start serves the socket, which is left as it is when it is served. The
// caller holds s.changing.
func (s *Sockets) start(held *socket) error {
	if held.serving != nil {
		return nil
	}
	name := held.object.Name
	lis, err := listen(s.path(name), held.object.User, held.object.Group)
	if err != nil {
		return fmt.Errorf("serve the client socket %s: %w", name, err)
	}
	held.serving = &serving{Listener: lis, sockets: s, name: name}
	go func(l *serving) {
		err := s.srv.Serve(l)
		if !errors.Is(err, net.ErrClosed) && !errors.Is(err, http.ErrServerClosed) {
			s.log.Error("a client socket is served no more", "name", name, "error", err)
		}
	}(held.serving)
	return nil
}

// listen listens at path, in a directory of its own, for user, mica-host's own
// when nil, and the members of group. The directory stays when the socket is
// made anew, so a box that was given it has the new one.
func listen(path string, user, group *uint32) (net.Listener, error) {
	dir := filepath.Dir(path)
	// Nobody else reaches the socket before it is its user's.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	lis, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	mode, uid, gid := os.FileMode(0o600), -1, -1
	if user != nil {
		uid = int(*user)
	}
	if group != nil {
		mode, gid = 0o660, int(*group)
	}
	err = os.Chown(path, uid, gid)
	if err == nil {
		err = os.Chmod(path, mode)
	}
	if err == nil {
		err = os.Chmod(dir, 0o755)
	}
	if err != nil {
		_ = lis.Close()
		return nil, err
	}
	return lis, nil
}

// clear takes the socket's directory away. What else someone put in it stays.
func (s *Sockets) clear(name string) {
	_ = os.Remove(s.path(name))
	_ = os.Remove(filepath.Join(s.served, name))
}

// Accept implements net.Listener.
func (l *serving) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.sockets.mu.Lock()
	defer l.sockets.mu.Unlock()
	if l.ended {
		_ = conn.Close()
		return nil, net.ErrClosed
	}
	l.sockets.conns[conn] = &connection{of: l}
	return conn, nil
}

// end stops serving the socket and ends its connections. The caller holds
// s.changing.
func (s *Sockets) end(held *socket) {
	if held.serving == nil {
		return
	}
	s.mu.Lock()
	held.serving.ended = true
	for conn, c := range s.conns {
		if c.of == held.serving {
			_ = conn.Close()
		}
	}
	s.mu.Unlock()
	_ = held.serving.Close()
	held.serving = nil
}

// follow forgets a connection that ended. One that a handler took is no longer
// the server's to follow, and is forgotten when the handler is done.
func (s *Sockets) follow(conn net.Conn, state http.ConnState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch state {
	case http.StateClosed:
		delete(s.conns, conn)
	case http.StateHijacked:
		if c := s.conns[conn]; c != nil {
			c.taken = true
		}
	}
}

// followed is api, after which a connection it took is forgotten.
func (s *Sockets) followed(api http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			conn, _ := r.Context().Value(connectionKey{}).(net.Conn)
			s.mu.Lock()
			defer s.mu.Unlock()
			if c := s.conns[conn]; c != nil && c.taken {
				delete(s.conns, conn)
			}
		}()
		api.ServeHTTP(w, r)
	})
}

// Close ends every connection and serves no socket from then on. The calls in
// progress get a moment to be answered.
func (s *Sockets) Close() {
	s.changing.Lock()
	defer s.changing.Unlock()
	ending, cancel := context.WithTimeout(context.Background(), stopGrace)
	defer cancel()
	if err := s.srv.Shutdown(ending); err != nil {
		_ = s.srv.Close()
	}
	for _, held := range s.held {
		// The server does not know one yet that only just started.
		if held.serving != nil {
			_ = held.serving.Close()
			held.serving = nil
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for conn := range s.conns {
		_ = conn.Close()
	}
}

// Authenticate answers the socket that r came on as its caller. A connection of
// a socket that ended is nobody's, also where another has its name by now.
func (s *Sockets) Authenticate(r *http.Request) (node.Caller, error) {
	conn, _ := r.Context().Value(connectionKey{}).(net.Conn)
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.conns[conn]
	if c == nil || c.of.ended {
		return node.Caller{}, &node.AuthenticationError{Reason: "it came on no client socket"}
	}
	return node.Caller{Name: c.of.name, Source: node.SourceSocket}, nil
}

// Authorize answers whether the caller's socket names the computer, and the
// role where one is asked for.
func (s *Sockets) Authorize(_ context.Context, access node.Access) (bool, error) {
	if access.Caller.Source != node.SourceSocket {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	held, ok := s.held[access.Caller.Name]
	if !ok {
		return false, nil
	}
	computer := hostapi.Computer{Namespace: access.Resource.Namespace, Name: access.Resource.Name}
	return slices.Contains(held.object.Computers, computer) &&
		(access.Resource.Role == "" || slices.Contains(held.object.Roles, access.Resource.Role)), nil
}

var (
	_ node.Authenticator = (*Sockets)(nil)
	_ node.Authorizer    = (*Sockets)(nil)
)
