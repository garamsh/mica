package computerfake

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/dpop"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

// problemType is what the type URI of every problem of the node API starts with.
const problemType = "tag:sandbox.garam.sh,2026:node-api/"

type problem struct {
	Type     string `json:"type"`
	Title    string `json:"title"`
	Status   int    `json:"status"`
	Detail   string `json:"detail,omitempty"`
	Instance string `json:"instance,omitempty"`
}

func refuseHTTP(w http.ResponseWriter, status int, name, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	switch status {
	case http.StatusUnauthorized:
		w.Header()["Www-Authenticate"] = []string{"Bearer", `DPoP algs="ES256"`}
	case http.StatusServiceUnavailable:
		w.Header().Set("Retry-After", "1")
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(problem{Type: problemType + name, Title: name, Status: status, Detail: detail})
}

// ServeHTTP serves the paths below the computer's URL, whatever comes before them.
func (c *Computer) ServeHTTP(w http.ResponseWriter, r *http.Request) { c.mux.ServeHTTP(w, r) }

func (c *Computer) routes() {
	c.mux = http.NewServeMux()
	handle := func(pattern string, action computerapi.Action, h func(http.ResponseWriter, *http.Request, Caller)) {
		c.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			caller, err := c.authenticate(r)
			if err != nil {
				refuseHTTP(w, http.StatusUnauthorized, "unauthenticated", err.Error())
				return
			}
			switch c.ask(Ask{Caller: caller, Action: action}) {
			case Refuse:
				refuseHTTP(w, http.StatusForbidden, "forbidden", "")
			case Unavailable:
				refuseHTTP(w, http.StatusServiceUnavailable, "authorization-unavailable", "")
			case Allow:
				h(w, r, caller)
			}
		})
	}
	c.mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		refuseHTTP(w, http.StatusBadRequest, "invalid-request", "no such call")
	})
	handle("GET /"+computerapi.PathDescribe, computerapi.ActionDescribe, c.serveDescribe)
	handle("GET /"+computerapi.PathControl, computerapi.ActionDescribe, c.serveControl)
	handle("GET /"+computerapi.PathMedia, computerapi.ActionDescribe, c.serveMedia)
	c.baseRoutes(handle)
}

func onSocket(r *http.Request) bool {
	addr, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	return addr != nil && addr.Network() == "unix"
}

// servedAs answers whether r names the computer by the address it was reached at. On a Unix socket a
// client names it as it likes.
func servedAs(r *http.Request) bool {
	addr, _ := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
	if addr == nil {
		return true
	}
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	return addr.IP.Equal(net.ParseIP(host)) || (addr.IP.IsLoopback() && strings.EqualFold(host, "localhost"))
}

func (c *Computer) authenticate(r *http.Request) (Caller, error) {
	given := r.Header.Get("Authorization")
	if given == "" {
		if c.opts.SocketCaller != nil && onSocket(r) {
			return *c.opts.SocketCaller, nil
		}
		return Caller{}, errors.New("no credential")
	}
	scheme, token, _ := strings.Cut(given, " ")
	request := dpop.RequestOf(r)
	request.Token = token
	caller, err := c.callerOf(r.Header.Get("DPoP"), request)
	if err == nil && caller.KeyThumbprint != "" && !servedAs(r) && !c.faults[faultTakesAProofForAnyHost] {
		return Caller{}, errors.New("the call names a host the computer is not served as")
	}
	want := "Bearer"
	if caller.KeyThumbprint != "" {
		want = "DPoP"
	}
	if err == nil && !strings.EqualFold(scheme, want) && !c.faults[faultTakesABoundBearer] {
		return Caller{}, errors.New("the token comes by the scheme " + want)
	}
	return caller, err
}

// callerOf answers who the token of r speaks for, once its proof is checked where it is bound to a key.
func (c *Computer) callerOf(proof string, r dpop.Request) (Caller, error) {
	caller, ok := c.opts.Callers[r.Token]
	c.mu.Lock()
	ok = ok && !c.expired[r.Token]
	proofs := c.proofs
	if c.faults[faultTakesAUsedProof] {
		proofs = dpop.NewFirstVerifier()
	}
	c.mu.Unlock()
	if !ok {
		return Caller{}, errors.New("the token does not verify")
	}
	if caller.KeyThumbprint != "" && !c.faults[faultTakesAnyProof] {
		if err := proofs.Verify(proof, caller.KeyThumbprint, r); err != nil {
			return Caller{}, err
		}
	}
	return caller, nil
}

func (c *Computer) serveDescribe(w http.ResponseWriter, r *http.Request, _ Caller) {
	c.mu.Lock()
	d := c.describe(onSocket(r))
	c.mu.Unlock()
	data, err := protojson.Marshal(d)
	if err != nil {
		refuseHTTP(w, http.StatusBadGateway, "runtime-failed", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

// refuseUpgrade refuses an upgrade a page of a browser asks for, unless its origin is listed.
func (c *Computer) refuseUpgrade(w http.ResponseWriter, r *http.Request) bool {
	c.mu.Lock()
	allowed := wire.OriginAllowed(r, c.opts.Origins) || c.faults[faultLetsPagesIn]
	c.mu.Unlock()
	if !allowed {
		refuseHTTP(w, http.StatusForbidden, computerapi.ProblemOrigin, "")
	}
	return !allowed
}

// namedRole answers the role the upgrade names, 0 when it names none, or refuses the upgrade.
func (c *Computer) namedRole(w http.ResponseWriter, r *http.Request, caller Caller) (computerv1alpha1.Role, bool) {
	var role computerv1alpha1.Role
	switch name := r.URL.Query().Get(computerapi.QueryRole); name {
	case "":
		return 0, true
	case computerapi.RolePerson:
		role = person
	case computerapi.RoleAgent:
		role = agent
	default:
		refuseHTTP(w, http.StatusBadRequest, "invalid-request", "no such role")
		return 0, false
	}
	switch c.ask(Ask{Caller: caller, Action: computerapi.ActionRoleAssume, Role: role}) {
	case Refuse:
		refuseHTTP(w, http.StatusForbidden, "forbidden", "")
		return 0, false
	case Unavailable:
		refuseHTTP(w, http.StatusServiceUnavailable, "authorization-unavailable", "")
		return 0, false
	}
	return role, true
}

// sessionFits answers whether caller may have one more session within the bounds.
func (c *Computer) sessionFits(caller Caller) bool {
	mine := 0
	for _, s := range c.sessions {
		if s.caller.same(caller) {
			mine++
		}
	}
	for other := range c.entering {
		if other.same(caller) {
			mine++
		}
	}
	return mine < maxSessions && len(c.sessions)+len(c.entering) < maxAllSessions
}

// admit gives an upgrade of caller a place, or answers false when there is none for it; leave gives the
// place back, once the session counts by itself or the upgrade failed. kept says that it is the place
// that is kept for a person.
func (c *Computer) admit(caller Caller, named computerv1alpha1.Role) (kept bool, leave func(), ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fits := c.sessionFits(caller)
	// A person is let in beyond the bounds, in place of the session they had there.
	room := named == person && !c.faults[faultKeepsNoRoomForAPerson]
	if c.faults[faultKeptPlaceIsNotGivenAnew] {
		for _, s := range c.sessions {
			room = room && !(s.kept && s.caller.same(caller))
		}
	}
	if !fits && !room && !c.faults[faultBoundsNothing] {
		return false, nil, false
	}
	place := &caller
	if !c.faults[faultCountsASessionLate] {
		c.entering[place] = struct{}{}
	}
	return !fits && named == person, func() { delete(c.entering, place) }, true
}

func (c *Computer) serveControl(w http.ResponseWriter, r *http.Request, caller Caller) {
	if c.faults[faultReplacesBeforeItAsks] {
		c.mu.Lock()
		c.endKept(caller)
		c.mu.Unlock()
	}
	if c.refuseUpgrade(w, r) {
		return
	}
	if r.URL.Query().Get(computerapi.QueryRole) == computerapi.RolePerson {
		c.mu.Lock()
		if c.faults[faultReplacesBeforeTheRole] {
			c.endKept(caller)
		}
		c.mu.Unlock()
	}
	named, ok := c.namedRole(w, r, caller)
	if !ok {
		return
	}
	kept, leave, ok := c.admit(caller, named)
	if !ok {
		refuseHTTP(w, http.StatusTooManyRequests, computerapi.ProblemLimit, "too many sessions")
		return
	}
	limit := wire.MaxControl
	c.mu.Lock()
	if c.faults[faultTakesAnyLength] {
		limit *= 2
	}
	late := c.faults[faultCountsASessionLate]
	c.mu.Unlock()
	conn, err := wire.Accept(w, r, limit, r.Header.Get("Origin"))
	if err != nil {
		c.locked(leave)
		return
	}
	defer conn.Close()
	_, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if late {
		time.Sleep(50 * time.Millisecond)
	}
	s := c.openSession(conn, caller, dpop.RequestOf(r).URL, token, named, kept, leave)
	defer func() {
		c.mu.Lock()
		c.endSession(s, 0)
		c.mu.Unlock()
	}()
	go s.sendControl()
	requests := make(chan queued, maxWaiting)
	defer close(requests)
	go func() {
		for q := range requests {
			c.control(s, q)
		}
	}()
	for {
		req := &computerv1alpha1.ControlRequest{}
		if _, err := conn.Receive(req); err != nil || req.GetId() == 0 {
			return
		}
		c.arrive(s, req, requests)
	}
}

// queued is a request that waits for its turn, and what had arrived before it.
type queued struct {
	req *computerv1alpha1.ControlRequest
	// halts are those of the session, and arrivals those of the computer.
	halts, arrivals uint64
	// after is closed once the session's halts of the computer before it were carried out.
	after chan struct{}
}

// arrive takes a request in the order they come. A halt does not wait for those before it: one of the
// session is done here, and one of the computer once the policy answered.
func (c *Computer) arrive(s *session, req *computerv1alpha1.ControlRequest, requests chan queued) {
	c.mu.Lock()
	ofComputer := req.GetHalt().GetScope() == computerv1alpha1.Scope_SCOPE_COMPUTER
	halts := req.GetHalt() != nil && !c.faults[faultHaltWaitsItsTurn]
	switch {
	case ofComputer:
		c.arrivals++
	case req.GetHalt() != nil:
		s.arrived++
	}
	q := queued{req: req, halts: s.arrived, arrivals: c.arrivals, after: s.halting}
	if halts && ofComputer {
		s.halting = make(chan struct{})
	}
	done := s.halting
	c.mu.Unlock()
	switch {
	case halts && ofComputer:
		go func() {
			c.control(s, q)
			if q.after != nil {
				<-q.after
			}
			close(done)
		}()
	case halts:
		c.control(s, q)
	default:
		select {
		case requests <- q:
		default:
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.faults[faultBoundsNothing] {
				c.mu.Unlock()
				requests <- q
				c.mu.Lock()
				return
			}
			s.refuse(req.GetId(), computerv1alpha1.RefusalReason_REFUSAL_REASON_LIMIT, "too many requests wait")
		}
	}
}

func (c *Computer) serveMedia(w http.ResponseWriter, r *http.Request, caller Caller) {
	if c.refuseUpgrade(w, r) {
		return
	}
	limit := wire.MaxMediaOpening
	c.mu.Lock()
	if c.faults[faultTakesAnyOpening] {
		limit = wire.MaxMedia
	}
	c.mu.Unlock()
	conn, err := wire.Accept(w, r, limit, r.Header.Get("Origin"))
	if err != nil {
		return
	}
	defer conn.Close()
	first := &computerv1alpha1.MediaRequest{}
	if _, err := conn.Receive(first); err != nil {
		return
	}
	s, ok := c.openMedia(conn, caller, first)
	if !ok {
		_ = conn.Send(&computerv1alpha1.MediaMessage{Message: &computerv1alpha1.MediaMessage_MediaRefused{MediaRefused: &computerv1alpha1.MediaRefused{
			Id: first.GetId(), Refusal: refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE, "no such session"),
		}}})
		return
	}
	conn.SetLimit(wire.MaxMedia)
	go s.sendMedia(conn)
	for {
		req := &computerv1alpha1.MediaRequest{}
		if _, err := conn.Receive(req); err != nil {
			c.closeMedia(s, conn)
			return
		}
		c.media(s, conn, req)
	}
}
