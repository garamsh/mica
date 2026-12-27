package session

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"sync"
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
	// The most media connections that have named no session yet, of one caller and of all: each may
	// have a session, and one that replaces it.
	openingPerCaller = 2 * sessionsPerCaller
	allOpening       = 2 * allSessions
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
	// A request that is no upgrade is answered before it takes a place, which may be another session's.
	if !wire.Upgradable(r) {
		conn, err := wire.Accept(w, r, wire.MaxControl, origins...)
		if err == nil {
			_ = conn.Close()
			err = errors.New("the request asks for no upgrade")
		}
		return fmt.Errorf("%w: %w", ErrUpgrade, err)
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
	pump(conn, s.ctx, c.flushTimeout,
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
// and serves it until either end closes it. Three callers can fill the places of the connections that
// have named none, which delays another's by up to openTimeout; no halt goes over this connection.
func (c *Computer) ServeMedia(w http.ResponseWriter, r *http.Request, p Principal, origins []string) error {
	if !wire.OriginAllowed(r, origins) {
		return ErrOrigin
	}
	if p.Name == "" {
		return ErrForbidden
	}
	switch c.decide(r.Context(), p, Ask{Action: computerapi.ActionDescribe}) {
	case Allow:
	case Unavailable:
		return ErrPolicyUnavailable
	case Refuse:
		return ErrForbidden
	}
	// Until it names a session a connection is no session's, so it has a bound of its own.
	named, ok := c.opening(p.caller())
	if !ok {
		return fmt.Errorf("%w: media connections that have named no session", ErrLimit)
	}
	defer named()
	conn, err := wire.Accept(w, r, wire.MaxMediaOpening, origins...)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUpgrade, err)
	}
	defer conn.Close()
	first := &computerv1alpha1.MediaRequest{}
	slow := time.AfterFunc(c.openTimeout, func() { _ = conn.Close() })
	_, err = conn.Receive(first)
	if !slow.Stop() || err != nil {
		return nil
	}
	m, refused := c.openMedia(p, first, func() { _ = conn.Close() })
	if refused != nil {
		// The connection is closed next, whether or not the client takes this.
		_ = conn.Send(&computerv1alpha1.MediaMessage{Message: &computerv1alpha1.MediaMessage_MediaRefused{
			MediaRefused: &computerv1alpha1.MediaRefused{Id: first.GetId(), Refusal: refused},
		}})
		return nil
	}
	named()
	conn.SetLimit(wire.MaxMedia)
	pump(conn, m.ctx, c.flushTimeout,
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

// opening takes a place for a media connection of who that has named no session, and answers what
// gives it back, or false when there is none.
func (c *Computer) opening(who caller) (func(), bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	all := 0
	for _, n := range c.unnamed {
		all += n
	}
	if c.unnamed[who] >= c.openingPerCaller || all >= c.allOpening {
		return nil, false
	}
	c.unnamed[who]++
	return sync.OnceFunc(func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.unnamed[who]--; c.unnamed[who] == 0 {
			delete(c.unnamed, who)
		}
	}), true
}

// openMedia makes the media connection that first asks for, for the caller the session is of (CC-6).
func (c *Computer) openMedia(p Principal, first *computerv1alpha1.MediaRequest, drop func()) (*Media, *computerv1alpha1.Refusal) {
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
		if m, err := found.openMedia(drop); err == nil {
			return m, nil
		}
	}
	return nil, refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "no such session")
}

// pump sends what next answers and takes what the client sends until take answers false. over ends
// when the connection has no more to say, and end ends what it serves. It closes conn.
func pump(conn *wire.Conn, over context.Context, flush time.Duration, next func() (proto.Message, error), take func() bool, end func()) {
	// A client that does not read holds a Send up, and closing the connection ends that.
	stop := context.AfterFunc(over, func() { time.AfterFunc(flush, func() { _ = conn.Close() }) })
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
