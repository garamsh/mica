package computertest

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1beta1 "github.com/garamsh/mica/lib/computerapi/computer/v1beta1"
	"github.com/garamsh/mica/lib/computerapi/dpop"
	elementsv1beta1 "github.com/garamsh/mica/lib/computerapi/elements/v1beta1"
	keyboardv1beta1 "github.com/garamsh/mica/lib/computerapi/keyboard/v1beta1"
	microphonev1beta1 "github.com/garamsh/mica/lib/computerapi/microphone/v1beta1"
	monitorv1beta1 "github.com/garamsh/mica/lib/computerapi/monitor/v1beta1"
	pointerv1beta1 "github.com/garamsh/mica/lib/computerapi/pointer/v1beta1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

const (
	agent  = computerv1beta1.Role_ROLE_AGENT
	person = computerv1beta1.Role_ROLE_PERSON

	watching    = computerv1beta1.Mode_MODE_WATCH
	controlling = computerv1beta1.Mode_MODE_CONTROL
)

// header is what a GET of path carries for the credential.
func (s *suite) header(cred Credential, path string) http.Header {
	return s.headerFor(cred, http.MethodGet, path)
}

func (s *suite) headerFor(cred Credential, method, path string) http.Header {
	h := http.Header{}
	if cred.Token != "" {
		h.Set("Authorization", "Bearer "+cred.Token)
	}
	if cred.Key != nil {
		h.Set("Authorization", "DPoP "+cred.Token)
		h.Set("DPoP", s.proof(cred, method, path, ""))
	}
	return h
}

func (s *suite) proof(cred Credential, method, path, nonce string) string {
	proof, err := dpop.Sign(cred.Key, dpop.Request{Method: method, URL: s.Endpoint.Path(path), Token: cred.Token, Nonce: nonce})
	require.NoError(s, err)
	return proof
}

// request makes a plain call, which has Config.Wait to end, and answers its status, header and body.
func (s *suite) request(cred Credential, method, path string, body []byte) (int, http.Header, []byte) {
	s.Helper()
	resp := s.do(cred, method, path, bytes.NewReader(body))
	data, err := io.ReadAll(resp.Body)
	require.NoError(s, err)
	return resp.StatusCode, resp.Header, data
}

// at is where the credential reaches the computer.
func (s *suite) at(cred Credential) wire.Endpoint {
	to := s.Endpoint
	if cred.Socket != "" {
		to.Socket = cred.Socket
	}
	return to
}

// do makes a call and leaves its answer to be read, all within Config.Wait.
func (s *suite) do(cred Credential, method, path string, body io.Reader) *http.Response {
	s.Helper()
	ctx, cancel := context.WithTimeout(s.Context(), s.wait())
	s.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, method, s.Endpoint.Path(path), body)
	require.NoError(s, err)
	req.Header = s.headerFor(cred, method, path)
	return s.send(s.at(cred), req)
}

// send makes the request at the endpoint and leaves its answer to be read.
func (s *suite) send(at wire.Endpoint, req *http.Request) *http.Response {
	s.Helper()
	transport := at.Transport()
	s.Cleanup(transport.CloseIdleConnections)
	resp, err := transport.RoundTrip(req)
	require.NoError(s, err)
	s.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func (s *suite) describe(cred Credential) *computerv1beta1.Description {
	s.Helper()
	status, _, body := s.request(cred, http.MethodGet, computerapi.PathDescribe, nil)
	require.Equal(s, http.StatusOK, status, "%s", body)
	d := &computerv1beta1.Description{}
	require.NoError(s, protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(body, d))
	return d
}

func (s *suite) capabilities() []string {
	var names []string
	for _, c := range s.describe(s.Agent).GetCapabilities() {
		names = append(names, c.GetName())
	}
	return names
}

func (s *suite) capability(name string) *computerv1beta1.Capability {
	for _, c := range s.describe(s.Agent).GetCapabilities() {
		if c.GetName() == name {
			return c
		}
	}
	require.Fail(s, "describe does not name "+name)
	return nil
}

// session is one client's session and everything it was sent.
type session struct {
	*suite
	cred    Credential
	conn    *wire.Conn
	welcome *computerv1beta1.Welcome
	opened  time.Time
	nonce   string
	epoch   uint64
	id      uint64

	mu      sync.Mutex
	answers map[uint64]*computerv1beta1.Answer
	events  []*computerv1beta1.ControlEvent
	over    bool
	last    map[string]uint64
	media   *media
}

// media is a media connection and what came on it.
type media struct {
	conn     *wire.Conn
	messages []*computerv1beta1.MediaMessage
	pools    map[uint64]*os.File
	last     map[string]uint64
	over     bool
	// holds keeps the slots of the frames that come instead of giving them back.
	holds bool
}

func (s *suite) dial(cred Credential, path string, limit int) (*wire.Conn, error) {
	return s.at(cred).Dial(s.Context(), path, s.header(cred, path), limit)
}

func (s *suite) open(cred Credential) *session {
	s.Helper()
	return s.openAt(cred, computerapi.PathControl)
}

// openAt opens a session at a path of the control connection, which may name a role.
func (s *suite) openAt(cred Credential, path string) *session {
	s.Helper()
	conn, err := s.dial(cred, path, wire.MaxControl)
	require.NoError(s, err)
	s.Cleanup(func() { _ = conn.Close() })
	first := &computerv1beta1.ControlMessage{}
	_, err = conn.Receive(first)
	require.NoError(s, err)
	w := first.GetWelcome()
	require.NotNil(s, w, "the first message is Welcome")
	c := &session{
		suite: s, cred: cred, conn: conn, welcome: w, opened: time.Now(), nonce: w.GetNonce(), epoch: w.GetEpoch(),
		answers: map[uint64]*computerv1beta1.Answer{}, last: map[string]uint64{},
	}
	go c.receive()
	return c
}

func (c *session) receive() {
	for {
		m := &computerv1beta1.ControlMessage{}
		_, err := c.conn.Receive(m)
		c.mu.Lock()
		if err != nil {
			c.over = true
			c.mu.Unlock()
			return
		}
		if a := m.GetAnswer(); a != nil {
			c.answers[a.GetId()] = a
		}
		if e := m.GetEvent(); e != nil {
			c.events = append(c.events, e)
			c.checkHeader(c.last, e.GetHeader())
			c.checkTrust(e)
			if up := e.GetEpochRaised(); up != nil {
				c.epoch = up.GetEpoch()
			}
		}
		c.mu.Unlock()
	}
}

func (c *session) checkHeader(last map[string]uint64, h *computerv1beta1.EventHeader) {
	assert.NotEmpty(c, h.GetStream(), "an event names its stream")
	assert.Greater(c, h.GetSequence(), last[h.GetStream()], "the sequence of %s goes up", h.GetStream())
	last[h.GetStream()] = h.GetSequence()
	assert.NotZero(c, h.GetGeneration(), "an event names its generation")
	assert.NotZero(c, h.GetArrivedNs(), "an event says when it came")
	assert.NotEmpty(c, h.GetSource(), "an event names its source")
	assert.NotZero(c, h.GetTrust(), "an event says whose word it is")
}

// checkTrust checks that what only the guest can know is not told as the host's word.
func (c *session) checkTrust(e *computerv1beta1.ControlEvent) {
	want := computerv1beta1.Trust_TRUST_HOST
	switch v := e.GetEvent().(type) {
	case *computerv1beta1.ControlEvent_ActionEnd:
		switch out := v.ActionEnd.GetOutcome(); {
		case v.ActionEnd.GetApplied() != nil || out == computerv1beta1.Outcome_OUTCOME_DONE || out == computerv1beta1.Outcome_OUTCOME_FAILED:
			want = computerv1beta1.Trust_TRUST_GUEST
		case out != computerv1beta1.Outcome_OUTCOME_UNCERTAIN:
			return // One that did not begin was in the computer's queue or in the driver's.
		}
	case *computerv1beta1.ControlEvent_ActionProgress, *computerv1beta1.ControlEvent_Pointer, *computerv1beta1.ControlEvent_Keyboard:
		want = computerv1beta1.Trust_TRUST_GUEST
	case *computerv1beta1.ControlEvent_ProcessEnded:
		return
	}
	assert.Equal(c, want, e.GetHeader().GetTrust(), "whose word %T is", e.GetEvent())
}

// send sends a request and answers its id.
func (c *session) send(r *computerv1beta1.ControlRequest) uint64 {
	c.Helper()
	c.id++
	r.Id = c.id
	require.NoError(c, c.conn.Send(r))
	return r.Id
}

func (c *session) answer(id uint64) *computerv1beta1.Answer {
	c.Helper()
	var a *computerv1beta1.Answer
	c.eventually("an answer", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		a = c.answers[id]
		require.False(c, a == nil && c.over, "the connection ended instead of an answer")
		return a != nil
	})
	return a
}

func (c *session) ask(r *computerv1beta1.ControlRequest) *computerv1beta1.Answer {
	c.Helper()
	return c.answer(c.send(r))
}

// must asks and takes no refusal.
func (c *session) must(r *computerv1beta1.ControlRequest) *computerv1beta1.Answer {
	c.Helper()
	a := c.ask(r)
	require.Nil(c, a.GetRefusal(), "refused: %v", a.GetRefusal())
	return a
}

func (c *session) refused(want computerv1beta1.RefusalReason, r *computerv1beta1.ControlRequest) {
	c.Helper()
	require.Equal(c, want.String(), c.ask(r).GetRefusal().GetReason().String())
}

// saw answers the first event at or after from that is, and its place.
func (c *session) saw(from int, is func(*computerv1beta1.ControlEvent) bool) (*computerv1beta1.ControlEvent, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := from; i < len(c.events); i++ {
		if is(c.events[i]) {
			return c.events[i], i
		}
	}
	return nil, -1
}

func (c *session) mark() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.events)
}

func (c *session) event(what string, from int, is func(*computerv1beta1.ControlEvent) bool) *computerv1beta1.ControlEvent {
	c.Helper()
	var e *computerv1beta1.ControlEvent
	c.eventually(what, func() bool {
		e, _ = c.saw(from, is)
		return e != nil
	})
	return e
}

func (c *session) isOver() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.over
}

// now is the computer's clock, as Welcome let the client read it.
func (c *session) now() uint64 { return c.welcome.GetNowNs() + uint64(time.Since(c.opened)) }

type option func(*computerv1beta1.Acquire)

func ttl(d time.Duration) option {
	return func(a *computerv1beta1.Acquire) { a.Ttl = durationpb.New(d) }
}

func still(d time.Duration) option {
	return func(a *computerv1beta1.Acquire) { a.Still = durationpb.New(d) }
}

func readers(n uint32) option {
	return func(a *computerv1beta1.Acquire) { a.GetMonitor().Readers = n }
}

func acquire(capability string, role computerv1beta1.Role, mode computerv1beta1.Mode, options ...option) *computerv1beta1.ControlRequest {
	a := &computerv1beta1.Acquire{Capability: capability, Role: role, Mode: mode}
	if mode == watching {
		switch capability {
		case computerapi.CapabilityMonitor:
			a.Watch = &computerv1beta1.Acquire_Monitor{Monitor: &monitorv1beta1.Watch{Formats: []monitorv1beta1.Format{monitorv1beta1.Format_FORMAT_XRGB8888, monitorv1beta1.Format_FORMAT_H264}}}
		case computerapi.CapabilityElements:
			a.Watch = &computerv1beta1.Acquire_Elements{Elements: &elementsv1beta1.Watch{}}
		}
	}
	for _, o := range options {
		o(a)
	}
	return &computerv1beta1.ControlRequest{Request: &computerv1beta1.ControlRequest_Acquire{Acquire: a}}
}

func (c *session) acquire(capability string, role computerv1beta1.Role, mode computerv1beta1.Mode, options ...option) *computerv1beta1.Acquired {
	c.Helper()
	got := c.must(acquire(capability, role, mode, options...)).GetAcquired()
	require.NotEmpty(c, got.GetLease())
	return got
}

func (c *session) release(lease string) {
	c.Helper()
	c.must(&computerv1beta1.ControlRequest{Request: &computerv1beta1.ControlRequest_ReleaseLease{ReleaseLease: &computerv1beta1.ReleaseLease{Lease: lease}}})
}

func (c *session) renewal() *computerv1beta1.ControlRequest {
	r := &computerv1beta1.Renew{Token: c.cred.Token}
	if c.cred.Key != nil {
		r.Proof = c.proof(c.cred, http.MethodGet, computerapi.PathControl, c.nonce)
	}
	return &computerv1beta1.ControlRequest{Request: &computerv1beta1.ControlRequest_Renew{Renew: r}}
}

func (c *session) renew() *computerv1beta1.Renewed {
	c.Helper()
	got := c.must(c.renewal()).GetRenewed()
	c.nonce = got.GetNonce()
	return got
}

// act is an action for a lease, with a key of its own and ten seconds to begin.
func (c *session) act(lease string, action any) *computerv1beta1.Act {
	a := &computerv1beta1.Act{Lease: lease, Key: rand.Text(), Epoch: c.epochNow(), ExpiresNs: c.now() + uint64(10*time.Second)}
	switch v := action.(type) {
	case *monitorv1beta1.Action:
		a.Action = &computerv1beta1.Act_Monitor{Monitor: v}
	case *pointerv1beta1.Action:
		a.Action = &computerv1beta1.Act_Pointer{Pointer: v}
	case *keyboardv1beta1.Action:
		a.Action = &computerv1beta1.Act_Keyboard{Keyboard: v}
	case *microphonev1beta1.Action:
		a.Action = &computerv1beta1.Act_Microphone{Microphone: v}
	case *elementsv1beta1.Action:
		a.Action = &computerv1beta1.Act_Elements{Elements: v}
	}
	return a
}

func (c *session) epochNow() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.epoch
}

func acting(a *computerv1beta1.Act) *computerv1beta1.ControlRequest {
	return &computerv1beta1.ControlRequest{Request: &computerv1beta1.ControlRequest_Act{Act: a}}
}

// done does an action to its end, which has to be done.
func (c *session) done(a *computerv1beta1.Act) *computerv1beta1.ActionEnd {
	c.Helper()
	c.must(acting(a))
	return c.ended(a.GetKey(), computerv1beta1.Outcome_OUTCOME_DONE)
}

// ended waits for the end of an action, which has to be want.
func (c *session) ended(key string, want computerv1beta1.Outcome) *computerv1beta1.ActionEnd {
	c.Helper()
	e := c.event("the end of an action", 0, endOf(key)).GetActionEnd()
	require.Equal(c, want.String(), e.GetOutcome().String(), "%s", e.GetDetail())
	return e
}

func endOf(key string) func(*computerv1beta1.ControlEvent) bool {
	return func(e *computerv1beta1.ControlEvent) bool { return e.GetActionEnd().GetKey() == key }
}

func (c *session) ends(key string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, e := range c.events {
		if endOf(key)(e) {
			n++
		}
	}
	return n
}

func cancelling(key string) *computerv1beta1.ControlRequest {
	return &computerv1beta1.ControlRequest{Request: &computerv1beta1.ControlRequest_Cancel{Cancel: &computerv1beta1.Cancel{Key: key}}}
}

func (c *session) cancel(key string) {
	c.Helper()
	c.must(cancelling(key))
}

func halting(scope computerv1beta1.Scope, role computerv1beta1.Role) *computerv1beta1.ControlRequest {
	return &computerv1beta1.ControlRequest{Request: &computerv1beta1.ControlRequest_Halt{Halt: &computerv1beta1.Halt{Scope: scope, Role: role}}}
}

func resuming(scope computerv1beta1.Scope, role computerv1beta1.Role) *computerv1beta1.ControlRequest {
	return &computerv1beta1.ControlRequest{Request: &computerv1beta1.ControlRequest_Resume{Resume: &computerv1beta1.Resume{Scope: scope, Role: role}}}
}

// halt halts and takes the epoch it answers.
func (c *session) halt(scope computerv1beta1.Scope, role computerv1beta1.Role) {
	c.Helper()
	epoch := c.must(halting(scope, role)).GetHalted().GetEpoch()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.epoch = epoch
}

func (c *session) resume(scope computerv1beta1.Scope, role computerv1beta1.Role) {
	c.Helper()
	require.Equal(c, c.epochNow(), c.must(resuming(scope, role)).GetResumed().GetEpoch(), "a resume leaves the epoch")
}

// neutral waits until every device was said to be neutral after from.
func (c *session) neutral(capability string, from int) *computerv1beta1.DeviceNeutral {
	c.Helper()
	return c.event(capability+" to be neutral", from, func(e *computerv1beta1.ControlEvent) bool {
		return e.GetDeviceNeutral().GetCapability() == capability
	}).GetDeviceNeutral()
}

// openMedia opens the session's media connection.
func (c *session) openMedia() *media {
	c.Helper()
	m := c.dialMedia(c.cred, c.welcome.GetSession(), c.welcome.GetMediaToken())
	require.NotNil(c, m, "the media connection was refused")
	return m
}

// dialMedia opens a media connection, or answers nil when the computer refuses it.
func (c *session) dialMedia(cred Credential, id, token string) *media {
	c.Helper()
	conn, err := c.dial(cred, computerapi.PathMedia, wire.MaxMedia)
	require.NoError(c, err)
	c.Cleanup(func() { _ = conn.Close() })
	require.NoError(c, conn.Send(&computerv1beta1.MediaRequest{Id: 1, Request: &computerv1beta1.MediaRequest_OpenMedia{OpenMedia: &computerv1beta1.OpenMedia{Session: id, MediaToken: token}}}))
	first := &computerv1beta1.MediaMessage{}
	if _, err := conn.Receive(first); err != nil || first.GetMediaOpened() == nil {
		return nil
	}
	m := &media{conn: conn, pools: map[uint64]*os.File{}, last: map[string]uint64{}}
	c.mu.Lock()
	c.media = m
	c.mu.Unlock()
	go c.receiveMedia(m)
	return m
}

func (c *session) receiveMedia(m *media) {
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, f := range m.pools {
			_ = f.Close()
		}
	}()
	for {
		msg := &computerv1beta1.MediaMessage{}
		files, err := m.conn.Receive(msg)
		c.mu.Lock()
		if err != nil {
			m.over = true
			c.mu.Unlock()
			return
		}
		if p := msg.GetPoolOpened(); p != nil && assert.Len(c, files, 1, "a pool comes with its descriptor") {
			m.pools[p.GetPool()] = files[0]
		}
		if e := msg.GetEvent(); e != nil {
			c.checkHeader(m.last, e.GetHeader())
			assert.Equal(c, computerv1beta1.Trust_TRUST_GUEST.String(), e.GetHeader().GetTrust().String(), "what the guest shows is its claim")
		}
		m.messages = append(m.messages, msg)
		holds := m.holds
		c.mu.Unlock()
		if slot := msg.GetEvent().GetFrame().GetSlot(); slot != nil && !holds {
			giveBack(m, slot)
		}
	}
}

func giveBack(m *media, slot *monitorv1beta1.Slot) {
	_ = m.conn.Send(&computerv1beta1.MediaRequest{Id: 2, Request: &computerv1beta1.MediaRequest_ReleaseSlot{ReleaseSlot: &computerv1beta1.ReleaseSlot{Pool: slot.GetPool(), Slot: slot.GetSlot()}}})
}

// message waits for the first message at or after from that is.
func (c *session) message(what string, from int, is func(*computerv1beta1.MediaMessage) bool) *computerv1beta1.MediaMessage {
	c.Helper()
	var got *computerv1beta1.MediaMessage
	c.eventually(what, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, m := range c.media.messages[min(from, len(c.media.messages)):] {
			if is(m) {
				got = m
				return true
			}
		}
		return false
	})
	return got
}

func (c *session) mediaMark() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.media.messages)
}

// frame waits for a frame that shows at least the generation, and whose observation is after.
func (c *session) frame(after, generation uint64) *computerv1beta1.MediaEvent {
	c.Helper()
	return c.message("a frame", 0, func(m *computerv1beta1.MediaMessage) bool {
		e := m.GetEvent()
		return e.GetFrame() != nil && e.GetObservation() > after && e.GetHeader().GetGeneration() >= generation
	}).GetEvent()
}

// frameShowing waits for the frame that shows what an action did, or for the next one where the
// computer names no causes.
func (c *session) frameShowing(key string, after uint64) *computerv1beta1.MediaEvent {
	c.Helper()
	if !c.KnowsCauses {
		return c.frame(after, 0)
	}
	return c.message("a frame that names the action", 0, func(m *computerv1beta1.MediaMessage) bool {
		return m.GetEvent().GetFrame() != nil && namesCause(m.GetEvent().GetHeader(), key)
	}).GetEvent()
}

func namesCause(h *computerv1beta1.EventHeader, key string) bool {
	for _, cause := range h.GetCauses() {
		if cause.GetAction() == key {
			return true
		}
	}
	return false
}

// refusal waits for the answer to the media request id.
func (c *session) refusal(id uint64) *computerv1beta1.Refusal {
	c.Helper()
	return c.message("a refused media request", 0, func(m *computerv1beta1.MediaMessage) bool { return m.GetMediaRefused().GetId() == id }).GetMediaRefused().GetRefusal()
}

// refusedSoFar answers the refusal of the media request id when it has come, or nil.
func (c *session) refusedSoFar(id uint64) *computerv1beta1.Refusal {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range c.media.messages {
		if m.GetMediaRefused().GetId() == id {
			return m.GetMediaRefused().GetRefusal()
		}
	}
	return nil
}

func typing(text string) *keyboardv1beta1.Action {
	return &keyboardv1beta1.Action{Action: &keyboardv1beta1.Action_Type{Type: &keyboardv1beta1.Type{Text: text}}}
}

const keyA, keyB = 30, 48

func pressing() *keyboardv1beta1.Action { return pressingKey(keyA) }

func pressingKey(code uint32) *keyboardv1beta1.Action {
	return &keyboardv1beta1.Action{Action: &keyboardv1beta1.Action_Press{Press: &keyboardv1beta1.Press{Key: &keyboardv1beta1.Key{Code: code}}}}
}

const leftButton = 0x110

func (s *suite) clicking() *pointerv1beta1.Action {
	s.need(s.ClickAt != nil, "ClickAt")
	return &pointerv1beta1.Action{Action: &pointerv1beta1.Action_Click{Click: &pointerv1beta1.Click{At: s.ClickAt, Button: leftButton}}}
}
