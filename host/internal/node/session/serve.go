package session

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

// The reasons a connection is not upgraded, beside those of Open and of the policy. The caller
// answers the request for any of them but ErrUpgrade.
var (
	// ErrOrigin is an upgrade a page of a browser asks for, of an origin that is not listed (CC-43).
	ErrOrigin = errors.New("the origin is not allowed")
	// ErrUpgrade is a request that is no upgrade the binding takes, which was answered already.
	ErrUpgrade = errors.New("the request was not upgraded")
)

const (
	// flushTimeout is how long a client is given to take the last messages of a connection that is
	// over, after which it is closed though the client does not read.
	flushTimeout = 5 * time.Second
	// openTimeout bounds the wait for the first message of a media connection.
	openTimeout = 10 * time.Second
)

// ServeControl upgrades r to the control connection of a session of p and serves it until either end
// closes it. origins are those a browser's page may come from.
func (c *Computer) ServeControl(w http.ResponseWriter, r *http.Request, p Principal, origins []string) error {
	if !wire.OriginAllowed(r, origins) {
		return ErrOrigin
	}
	var role computerv1alpha1.Role
	switch r.URL.Query().Get(computerapi.QueryRole) {
	case "":
	case computerapi.RolePerson:
		role = rolePerson
	case computerapi.RoleAgent:
		role = roleAgent
	default:
		return ErrRole
	}
	// The session takes its place before the upgrade is answered, so that upgrades that arrive
	// together stay within the bounds.
	s, err := c.Open(r.Context(), p, role)
	if err != nil {
		return err
	}
	defer s.Close()
	conn, err := wire.Accept(w, r, wire.MaxControl, origins...)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUpgrade, err)
	}
	pump(conn, s.ctx,
		func() (proto.Message, error) { return s.Receive(context.Background()) },
		func() bool {
			req := &computerv1alpha1.ControlRequest{}
			if _, err := conn.Receive(req); err != nil {
				return false
			}
			return s.Handle(req)
		},
		s.Close)
	return nil
}

// ServeMedia upgrades r to the media connection of the session of p that its first message names,
// and serves it until either end closes it.
func (c *Computer) ServeMedia(w http.ResponseWriter, r *http.Request, p Principal, origins []string) error {
	if !wire.OriginAllowed(r, origins) {
		return ErrOrigin
	}
	switch c.decide(r.Context(), p, Ask{Action: computerapi.ActionDescribe}) {
	case Allow:
	case Unavailable:
		return ErrPolicyUnavailable
	case Refuse:
		return ErrForbidden
	}
	conn, err := wire.Accept(w, r, wire.MaxMedia, origins...)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUpgrade, err)
	}
	defer conn.Close()
	first := &computerv1alpha1.MediaRequest{}
	slow := time.AfterFunc(openTimeout, func() { _ = conn.Close() })
	_, err = conn.Receive(first)
	if !slow.Stop() || err != nil {
		return nil
	}
	m, refused := c.openMedia(p, first)
	if refused != nil {
		// The connection is closed next, whether or not the client takes this.
		_ = conn.Send(&computerv1alpha1.MediaMessage{Message: &computerv1alpha1.MediaMessage_MediaRefused{
			MediaRefused: &computerv1alpha1.MediaRefused{Id: first.GetId(), Refusal: refused},
		}})
		return nil
	}
	pump(conn, m.ctx,
		func() (proto.Message, error) { return m.Receive(context.Background()) },
		func() bool {
			req := &computerv1alpha1.MediaRequest{}
			if _, err := conn.Receive(req); err != nil {
				return false
			}
			m.Handle(req)
			return true
		},
		m.Close)
	return nil
}

// openMedia makes the media connection that first asks for, for the caller the session is of (CC-6).
func (c *Computer) openMedia(p Principal, first *computerv1alpha1.MediaRequest) (*Media, *computerv1alpha1.Refusal) {
	if wire.UnknownField(first) {
		return nil, refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_UNKNOWN_FIELD, "")
	}
	open := first.GetOpenMedia()
	var found *Session
	c.mu.Lock()
	for s := range c.sessions {
		if s.id == open.GetSession() && s.principal.caller() == p.caller() &&
			subtle.ConstantTimeCompare([]byte(s.mediaToken), []byte(open.GetMediaToken())) == 1 {
			found = s
		}
	}
	c.mu.Unlock()
	if found != nil {
		if m, err := found.OpenMedia(); err == nil {
			return m, nil
		}
	}
	return nil, refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "no such session")
}

// pump sends what next answers and takes what the client sends until take answers false. over ends
// when the connection has no more to say, and end ends what it serves. It closes conn.
func pump(conn *wire.Conn, over context.Context, next func() (proto.Message, error), take func() bool, end func()) {
	// A client that does not read holds a Send up, and closing the connection ends that.
	stop := context.AfterFunc(over, func() { time.AfterFunc(flushTimeout, func() { _ = conn.Close() }) })
	defer stop()
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		// Closing ends the Receive under way.
		defer conn.Close()
		for {
			m, err := next()
			if err != nil || conn.Send(m) != nil {
				return
			}
		}
	}()
	for take() {
	}
	end()
	<-sent
}
