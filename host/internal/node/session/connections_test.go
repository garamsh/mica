package session_test

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/host/internal/node/session"
	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/computer/v1alpha1/computertest"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

var bindings = map[string]bool{"unix": true, "websocket": false}

// long is a bound no test waits out.
const long = time.Hour

func bounds(perCaller, all int, open, flush time.Duration) func(*session.Computer) {
	return func(c *session.Computer) { c.SetBounds(perCaller, all, open, flush) }
}

// ended answers once conn gives no more messages.
func ended(t *testing.T, conn *wire.Conn) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if _, err := conn.Receive(&computerv1alpha1.MediaMessage{}); err != nil {
				return
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the connection was not closed")
	}
}

// opened opens the media connection of welcome's session.
func opened(t *testing.T, cfg computertest.Config, token string, welcome *computerv1alpha1.Welcome) *wire.Conn {
	t.Helper()
	conn := dial(t, cfg, token, computerapi.PathMedia, wire.MaxMedia)
	require.NoError(t, conn.Send(&computerv1alpha1.MediaRequest{Id: 1, Request: &computerv1alpha1.MediaRequest_OpenMedia{
		OpenMedia: &computerv1alpha1.OpenMedia{Session: welcome.GetSession(), MediaToken: welcome.GetMediaToken()},
	}}))
	answer := &computerv1alpha1.MediaMessage{}
	_, err := conn.Receive(answer)
	require.NoError(t, err)
	require.NotNil(t, answer.GetMediaOpened())
	return conn
}

func TestTheFirstMessageOfAMediaConnectionIsSmallAndTheLaterOnesNeedNot(t *testing.T) {
	for name, onSocket := range bindings {
		t.Run(name, func(t *testing.T) {
			cfg := serve(t, onSocket, bounds(16, 48, long, long))
			over := dial(t, cfg, "agent", computerapi.PathMedia, wire.MaxMedia)
			// The server may close before it has taken all of it. A first message it read, it would
			// refuse with an answer.
			_ = over.Send(&computerv1alpha1.MediaRequest{Id: 1, Request: &computerv1alpha1.MediaRequest_ProcessInput{
				ProcessInput: &computerv1alpha1.ProcessInput{Data: make([]byte, 4<<10)},
			}})
			_, err := over.Receive(&computerv1alpha1.MediaMessage{})
			require.Error(t, err)

			_, welcome := welcomed(t, cfg, "agent")
			conn := opened(t, cfg, "agent", welcome)
			require.NoError(t, conn.Send(&computerv1alpha1.MediaRequest{Id: 2, Request: &computerv1alpha1.MediaRequest_ProcessInput{
				ProcessInput: &computerv1alpha1.ProcessInput{Data: make([]byte, 64<<10)},
			}}))
			answer := &computerv1alpha1.MediaMessage{}
			_, err = conn.Receive(answer)
			require.NoError(t, err)
			require.EqualValues(t, 2, answer.GetMediaRefused().GetId())
		})
	}
}

func TestMediaConnectionsThatNameNoSessionAreCounted(t *testing.T) {
	for name, onSocket := range bindings {
		t.Run(name, func(t *testing.T) {
			cfg := serve(t, onSocket, bounds(2, 3, long, long))
			dialled := func(token string) (*wire.Conn, int) {
				conn, err := cfg.Endpoint.Dial(t.Context(), computerapi.PathMedia, http.Header{"Authorization": {"Bearer " + token}}, wire.MaxMedia)
				if err != nil {
					var refused *wire.RefusedError
					require.ErrorAs(t, err, &refused)
					return nil, refused.Status
				}
				t.Cleanup(func() { _ = conn.Close() })
				return conn, 0
			}
			first, status := dialled("agent")
			require.Zero(t, status)
			_, status = dialled("agent")
			require.Zero(t, status)
			_, status = dialled("agent")
			require.Equal(t, http.StatusTooManyRequests, status, "one caller's")
			_, status = dialled("other")
			require.Zero(t, status)
			_, status = dialled("person")
			require.Equal(t, http.StatusTooManyRequests, status, "of all")

			require.NoError(t, first.Close())
			require.Eventually(t, func() bool { _, status := dialled("person"); return status == 0 }, 10*time.Second, 10*time.Millisecond)
		})
	}
}

func TestAMediaConnectionThatNamedItsSessionHoldsNoPlaceAmongThoseThatDidNot(t *testing.T) {
	cfg := serve(t, true, bounds(1, 1, long, long))
	_, welcome := welcomed(t, cfg, "agent")
	_, other := welcomed(t, cfg, "agent")
	opened(t, cfg, "agent", welcome)
	opened(t, cfg, "agent", other)
}

func TestAMediaConnectionThatSendsNothingIsClosed(t *testing.T) {
	for name, onSocket := range bindings {
		t.Run(name, func(t *testing.T) {
			cfg := serve(t, onSocket, bounds(16, 48, 100*time.Millisecond, long))
			ended(t, dial(t, cfg, "agent", computerapi.PathMedia, wire.MaxMedia))
		})
	}
}

// gate stands for clients that do not read: a write to a connection it holds waits until the
// connection is closed. A client that only stops reading holds the server up once the buffers between
// them are full, which over loopback the kernel grows to megabytes.
type gate struct {
	net.Listener
	mu   sync.Mutex
	last *gated
}

func (g *gate) Accept() (net.Conn, error) {
	conn, err := g.Listener.Accept()
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.last = &gated{Conn: conn, waiting: make(chan struct{}), closed: make(chan struct{})}
	return g.last, nil
}

// hold holds the connection accepted last, and answers a channel that closes once a write to it waits.
func (g *gate) hold() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.last.held.Store(true)
	return g.last.waiting
}

type gated struct {
	net.Conn
	held            atomic.Bool
	waiting, closed chan struct{}
	wait, close     sync.Once
}

func (c *gated) Write(b []byte) (int, error) {
	if !c.held.Load() {
		return c.Conn.Write(b)
	}
	c.wait.Do(func() { close(c.waiting) })
	<-c.closed
	return 0, net.ErrClosed
}

func (c *gated) Close() error {
	c.close.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func serveGated(t *testing.T, onSocket bool, set func(*session.Computer)) (computertest.Config, *gate, *session.Computer) {
	t.Helper()
	g := &gate{}
	var computer *session.Computer
	cfg := serveOn(t, onSocket, func(l net.Listener) net.Listener {
		g.Listener = l
		return g
	}, set, func(c *session.Computer) { computer = c })
	return cfg, g, computer
}

func waits(t *testing.T, waiting <-chan struct{}) {
	t.Helper()
	select {
	case <-waiting:
	case <-time.After(10 * time.Second):
		t.Fatal("the server was not held up sending")
	}
}

// stall holds up the server on conn, the media connection accepted last: it waits sending an answer,
// with more requests than it queues answers for behind it.
func stall(t *testing.T, g *gate, conn *wire.Conn) {
	t.Helper()
	waiting := g.hold()
	for id := range uint64(32) {
		require.NoError(t, conn.Send(&computerv1alpha1.MediaRequest{Id: id + 2}))
	}
	waits(t, waiting)
}

// A session whose messages are not read ends, and can be told nothing.
func TestTheConnectionOfASessionThatIsNotReadIsClosedAtOnce(t *testing.T) {
	for name, onSocket := range bindings {
		t.Run(name, func(t *testing.T) {
			cfg, g, _ := serveGated(t, onSocket, bounds(16, 48, long, long))
			control, _ := welcomed(t, cfg, "agent")
			g.hold()
			failed := make(chan struct{})
			go func() {
				defer close(failed)
				for id := uint64(1); control.Send(&computerv1alpha1.ControlRequest{Id: id}) == nil; id++ {
				}
			}()
			select {
			case <-failed:
			case <-time.After(30 * time.Second):
				t.Fatal("the connection was not closed")
			}
		})
	}
}

// replaced opens a person's sessions on the kept place one after another, each of which is left with
// answers it does not read before the next one replaces it, and answers their control connections.
// The server is held up sending on each of those that are replaced, which are all but the last.
func replaced(t *testing.T, cfg computertest.Config, g *gate, c *session.Computer, times int) []*wire.Conn {
	t.Helper()
	open := func() *wire.Conn {
		conn := dial(t, cfg, "person",
			computerapi.PathControl+"?"+computerapi.QueryRole+"="+computerapi.RolePerson, wire.MaxControl)
		_, err := conn.Receive(&computerv1alpha1.ControlMessage{})
		require.NoError(t, err)
		return conn
	}
	// Eight are the bound of one caller, and the next takes the kept place.
	for range 8 {
		open()
	}
	var kept []*wire.Conn
	for range times {
		conn := open()
		waiting := g.hold()
		// Far less than ends the session.
		for id := range uint64(100) {
			require.NoError(t, conn.Send(&computerv1alpha1.ControlRequest{Id: id + 1}))
		}
		waits(t, waiting)
		// The server is held up once what waits to be sent stays as it is.
		last := 0
		require.Eventually(t, func() bool {
			now := c.MostUnsent()
			still := now == last && now > 0
			last = now
			return still
		}, time.Minute, 200*time.Millisecond)
		kept = append(kept, conn)
	}
	open()
	return kept
}

// gone answers once the server closed conn, which is seen by sending on it.
func gone(conn *wire.Conn) bool { return conn.Send(&computerv1alpha1.ControlRequest{Id: 1}) != nil }

func TestASessionThatIsToldWhyItEndedIsClosedThoughItsClientDoesNotRead(t *testing.T) {
	for name, onSocket := range bindings {
		t.Run(name, func(t *testing.T) {
			cfg, g, c := serveGated(t, onSocket, bounds(16, 48, long, 100*time.Millisecond))
			conn := replaced(t, cfg, g, c, 1)[0]
			require.Eventually(t, func() bool { return gone(conn) }, 10*time.Second, 10*time.Millisecond)
		})
	}
}

// However many sessions end with a client that does not read, no more connections stay than the
// bounds allow, the newest of them, and no new session is refused for it.
func TestTheConnectionsOfSessionsThatEndedAreBounded(t *testing.T) {
	for name, onSocket := range bindings {
		for bound, of := range map[string][2]int{"of one caller": {2, 48}, "of all": {16, 2}} {
			t.Run(name+" "+bound, func(t *testing.T) {
				cfg, g, c := serveGated(t, onSocket, bounds(of[0], of[1], long, long))
				conns := replaced(t, cfg, g, c, 5)
				for _, conn := range conns[:3] {
					require.Eventually(t, func() bool { return gone(conn) }, 10*time.Second, 10*time.Millisecond)
				}
				for _, conn := range conns[3:] {
					require.Never(t, func() bool { return gone(conn) }, 500*time.Millisecond, 50*time.Millisecond)
				}
			})
		}
	}
}

// Sessions that are opened and ended one after another leave no media connection behind.
func TestTheMediaConnectionOfASessionThatEndsIsClosedAtOnce(t *testing.T) {
	for name, onSocket := range bindings {
		t.Run(name, func(t *testing.T) {
			cfg, g, _ := serveGated(t, onSocket, bounds(16, 48, long, long))
			control, welcome := welcomed(t, cfg, "agent")
			conn := opened(t, cfg, "agent", welcome)
			stall(t, g, conn)
			require.NoError(t, control.Close())
			ended(t, conn)
		})
	}
}

func TestAReplacedMediaConnectionIsClosedAtOnce(t *testing.T) {
	for name, onSocket := range bindings {
		t.Run(name, func(t *testing.T) {
			cfg, g, _ := serveGated(t, onSocket, bounds(16, 48, long, long))
			_, welcome := welcomed(t, cfg, "agent")
			conn := opened(t, cfg, "agent", welcome)
			stall(t, g, conn)
			opened(t, cfg, "agent", welcome)
			ended(t, conn)
		})
	}
}

// A request that is no upgrade takes no place, and so ends no person's session on the kept one.
func TestARequestThatIsNoUpgradeEndsNoSession(t *testing.T) {
	person := computerapi.PathControl + "?" + computerapi.QueryRole + "=" + computerapi.RolePerson
	for name, onSocket := range bindings {
		t.Run(name, func(t *testing.T) {
			cfg := serve(t, onSocket)
			var kept *wire.Conn
			// Eight are the bound of one caller, and the ninth takes the kept place.
			for range 9 {
				kept = dial(t, cfg, "person", person, wire.MaxControl)
				_, err := kept.Receive(&computerv1alpha1.ControlMessage{})
				require.NoError(t, err)
			}
			transport := &http.Transport{Protocols: new(http.Protocols)}
			transport.Protocols.SetHTTP1(true)
			if onSocket {
				transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", cfg.Endpoint.Socket)
				}
			} else {
				transport.TLSClientConfig = cfg.Endpoint.TLS.Clone()
				transport.TLSClientConfig.NextProtos = []string{"http/1.1"}
			}
			t.Cleanup(transport.CloseIdleConnections)
			websocket := http.Header{
				"Connection": {"Upgrade"}, "Upgrade": {"websocket"},
				"Sec-Websocket-Version": {"13"}, "Sec-Websocket-Key": {"AAAAAAAAAAAAAAAAAAAAAA=="},
			}
			for _, headers := range []http.Header{{}, websocket} {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, cfg.Endpoint.Path(person), nil)
				require.NoError(t, err)
				req.Header = headers.Clone()
				req.Header.Set("Authorization", "Bearer person")
				resp, err := transport.RoundTrip(req)
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
			}
			require.NoError(t, kept.Send(&computerv1alpha1.ControlRequest{Id: 1}))
			answer := &computerv1alpha1.ControlMessage{}
			_, err := kept.Receive(answer)
			require.NoError(t, err)
			require.Nil(t, answer.GetEvent().GetSessionEnded())
		})
	}
}

func TestACallerWithNoNameIsRefused(t *testing.T) {
	c, err := session.NewComputer(&policy{}, &hostCommands{run: map[string]*hostCommand{}},
		session.NewFileStore(filepath.Join(t.TempDir(), "computer.json")), noWake, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	t.Cleanup(c.Close)
	_, err = c.Open(t.Context(), session.Principal{Actor: "bot"}, computerv1alpha1.Role_ROLE_UNSPECIFIED)
	require.ErrorIs(t, err, session.ErrForbidden)
	req := httptest.NewRequest(http.MethodGet, "/"+computerapi.PathMedia, nil)
	require.ErrorIs(t, c.ServeMedia(nil, req, session.Principal{Actor: "bot"}, nil), session.ErrForbidden)
}
