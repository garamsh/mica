package session_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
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

// stall sends requests on conn without reading the answers until the server takes no more, which is
// when it is held up sending. The channel it answers closes when a Send fails.
func stall(t *testing.T, conn *wire.Conn) <-chan struct{} {
	t.Helper()
	var sent atomic.Int64
	failed := make(chan struct{})
	go func() {
		defer close(failed)
		for id := uint64(2); conn.Send(&computerv1alpha1.MediaRequest{Id: id}) == nil; id++ {
			sent.Add(1)
		}
	}()
	last := int64(-1)
	require.Eventually(t, func() bool {
		now := sent.Load()
		still := now == last
		last = now
		return still
	}, time.Minute, 500*time.Millisecond)
	select {
	case <-failed:
		t.Fatal("the connection was closed before the server was held up")
	default:
	}
	return failed
}

func closed(t *testing.T, failed <-chan struct{}) {
	t.Helper()
	select {
	case <-failed:
	case <-time.After(10 * time.Second):
		t.Fatal("the connection was not closed")
	}
}

// A session whose messages are not read ends, and its control connection stays until the flush.
func TestAConnectionThatIsOverIsClosedThoughItsClientDoesNotRead(t *testing.T) {
	for name, onSocket := range bindings {
		t.Run(name, func(t *testing.T) {
			cfg := serve(t, onSocket, bounds(16, 48, long, 100*time.Millisecond))
			control, _ := welcomed(t, cfg, "agent")
			failed := make(chan struct{})
			go func() {
				defer close(failed)
				for id := uint64(1); control.Send(&computerv1alpha1.ControlRequest{Id: id}) == nil; id++ {
				}
			}()
			select {
			case <-failed:
			case <-time.After(time.Minute):
				t.Fatal("the connection was not closed")
			}
		})
	}
}

// Sessions that are opened and ended one after another leave no media connection behind.
func TestTheMediaConnectionOfASessionThatEndsIsClosedAtOnce(t *testing.T) {
	for name, onSocket := range bindings {
		t.Run(name, func(t *testing.T) {
			cfg := serve(t, onSocket, bounds(16, 48, long, long))
			control, welcome := welcomed(t, cfg, "agent")
			failed := stall(t, opened(t, cfg, "agent", welcome))
			require.NoError(t, control.Close())
			closed(t, failed)
		})
	}
}

func TestAReplacedMediaConnectionIsClosedAtOnce(t *testing.T) {
	for name, onSocket := range bindings {
		t.Run(name, func(t *testing.T) {
			cfg := serve(t, onSocket, bounds(16, 48, long, long))
			_, welcome := welcomed(t, cfg, "agent")
			failed := stall(t, opened(t, cfg, "agent", welcome))
			opened(t, cfg, "agent", welcome)
			closed(t, failed)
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
	c := session.NewComputer(&policy{}, &hostCommands{run: map[string]*hostCommand{}})
	t.Cleanup(c.Close)
	_, err := c.Open(t.Context(), session.Principal{Actor: "bot"}, computerv1alpha1.Role_ROLE_UNSPECIFIED)
	require.ErrorIs(t, err, session.ErrForbidden)
	req := httptest.NewRequest(http.MethodGet, "/"+computerapi.PathMedia, nil)
	require.ErrorIs(t, c.ServeMedia(nil, req, session.Principal{Actor: "bot"}, nil), session.ErrForbidden)
}
