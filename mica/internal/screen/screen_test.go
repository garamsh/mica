package screen_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/computer/v1alpha1/computerfake"
	elementsv1alpha1 "github.com/garamsh/mica/lib/computerapi/elements/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
	"github.com/garamsh/mica/mica/internal/screen"
)

const wait = 20 * time.Second

// fixture is a computer and the page's server for it.
type fixture struct {
	t        *testing.T
	computer *computerfake.Computer
	at       wire.Endpoint
	url      string
}

func serve(t *testing.T, opts computerfake.Options) *fixture {
	t.Helper()
	return serveAs(t, computerv1alpha1.Role_ROLE_PERSON, opts)
}

func serveAs(t *testing.T, role computerv1alpha1.Role, opts computerfake.Options) *fixture {
	t.Helper()
	opts.Callers = map[string]computerfake.Caller{"person": {Name: "alice"}, "agent": {Name: "alice", Actor: "bot"}}
	x := &fixture{t: t, computer: computerfake.New(opts)}
	t.Cleanup(x.computer.Close)
	srv := httptest.NewTLSServer(x.computer)
	t.Cleanup(srv.Close)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	x.at = wire.Endpoint{URL: srv.URL, TLS: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server, url := screen.NewServer(lis, screen.Options{
		Endpoint: x.at, Role: role, Still: time.Second, Token: func() (string, error) { return "person", nil },
	})
	x.url = url
	ctx, cancel := context.WithCancel(context.Background())
	page := &http.Server{Handler: server, BaseContext: func(net.Listener) context.Context { return ctx }}
	go func() { _ = page.Serve(lis) }()
	t.Cleanup(func() { cancel(); _ = page.Close() })
	return x
}

// page is what the page does, without a browser.
type page struct {
	t  *testing.T
	ws *websocket.Conn
	// notes are those it was told.
	notes []string
}

func (x *fixture) open() *page {
	x.t.Helper()
	ctx, cancel := context.WithTimeout(x.t.Context(), wait)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, x.url+"session", nil)
	require.NoError(x.t, err)
	ws.SetReadLimit(wire.MaxMedia)
	x.t.Cleanup(func() { _ = ws.CloseNow() })
	return &page{t: x.t, ws: ws}
}

type shown struct {
	whole         bool
	seen          uint64
	width, height uint32
	data          []byte
}

// read takes one message: a picture, or a note, which it keeps.
func (p *page) read() (shown, bool) {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(p.t.Context(), wait)
	defer cancel()
	kind, b, err := p.ws.Read(ctx)
	require.NoError(p.t, err)
	if kind == websocket.MessageText {
		var said struct{ Note string }
		require.NoError(p.t, json.Unmarshal(b, &said))
		p.notes = append(p.notes, said.Note)
		return shown{}, false
	}
	return shown{whole: b[0] == 1, seen: binary.BigEndian.Uint64(b[1:]), width: binary.BigEndian.Uint32(b[9:]), height: binary.BigEndian.Uint32(b[13:]), data: b[17:]}, true
}

// picture waits for the next picture.
func (p *page) picture() shown {
	p.t.Helper()
	for {
		if s, is := p.read(); is {
			return s
		}
	}
}

// noted waits until the page was told as many notes.
func (p *page) noted(n int) []string {
	p.t.Helper()
	for len(p.notes) < n {
		p.read()
	}
	return p.notes
}

func (p *page) does(input map[string]any) {
	p.t.Helper()
	b, err := json.Marshal(input)
	require.NoError(p.t, err)
	require.NoError(p.t, p.ws.Write(p.t.Context(), websocket.MessageText, b))
}

// watch gives another client's look at a device of the computer, which ends with the test.
func (x *fixture) watch(a *computerv1alpha1.Acquire) (control, media *wire.Conn) {
	x.t.Helper()
	header := http.Header{"Authorization": {"Bearer agent"}}
	control, err := x.at.Dial(x.t.Context(), computerapi.PathControl, header, wire.MaxControl)
	require.NoError(x.t, err)
	x.t.Cleanup(func() { _ = control.Close() })
	first := &computerv1alpha1.ControlMessage{}
	_, err = control.Receive(first)
	require.NoError(x.t, err)
	media, err = x.at.Dial(x.t.Context(), computerapi.PathMedia, header, wire.MaxMedia)
	require.NoError(x.t, err)
	x.t.Cleanup(func() { _ = media.Close() })
	require.NoError(x.t, media.Send(&computerv1alpha1.MediaRequest{Id: 1, Request: &computerv1alpha1.MediaRequest_OpenMedia{
		OpenMedia: &computerv1alpha1.OpenMedia{Session: first.GetWelcome().GetSession(), MediaToken: first.GetWelcome().GetMediaToken()},
	}}))
	a.Role = computerv1alpha1.Role_ROLE_AGENT
	require.NoError(x.t, control.Send(&computerv1alpha1.ControlRequest{Id: 1, Request: &computerv1alpha1.ControlRequest_Acquire{Acquire: a}}))
	return control, media
}

// shows waits until the text field of the computer has the text.
func (x *fixture) shows(text string) {
	x.t.Helper()
	_, media := x.watch(&computerv1alpha1.Acquire{
		Capability: computerapi.CapabilityElements, Mode: computerv1alpha1.Mode_MODE_WATCH, Watch: &computerv1alpha1.Acquire_Elements{Elements: &elementsv1alpha1.Watch{}},
	})
	late := time.AfterFunc(wait, func() { _ = media.Close() })
	defer late.Stop()
	for {
		m := &computerv1alpha1.MediaMessage{}
		_, err := media.Receive(m)
		require.NoError(x.t, err, "nothing shows %q", text)
		if slices.ContainsFunc(m.GetEvent().GetTree().GetNodes(), func(n *elementsv1alpha1.Node) bool { return n.GetValue() == text }) {
			return
		}
	}
}

// other is an agent that controls the pointer beside the page.
type other struct {
	t       *testing.T
	control *wire.Conn
}

func (x *fixture) other() *other {
	x.t.Helper()
	control, _ := x.watch(&computerv1alpha1.Acquire{Capability: computerapi.CapabilityPointer, Mode: computerv1alpha1.Mode_MODE_CONTROL})
	o := &other{t: x.t, control: control}
	o.told(func(e *computerv1alpha1.ControlEvent) bool { return e.GetPointer() != nil })
	return o
}

// told waits for an event.
func (o *other) told(is func(*computerv1alpha1.ControlEvent) bool) {
	o.t.Helper()
	late := time.AfterFunc(wait, func() { _ = o.control.Close() })
	defer late.Stop()
	for {
		m := &computerv1alpha1.ControlMessage{}
		_, err := o.control.Receive(m)
		require.NoError(o.t, err)
		if is(m.GetEvent()) {
			return
		}
	}
}

// held waits until these buttons are down on the computer.
func (o *other) held(buttons ...uint32) {
	o.t.Helper()
	o.told(func(e *computerv1alpha1.ControlEvent) bool {
		return e.GetPointer() != nil && slices.Equal(e.GetPointer().GetHeld(), buttons)
	})
}

func TestThePageShowsTheScreenAndWorksIt(t *testing.T) {
	x := serve(t, computerfake.Options{})
	p := x.open()
	first := p.picture()
	assert.True(t, first.whole)
	assert.NotZero(t, first.seen)
	assert.Positive(t, first.width*first.height)
	assert.Equal(t, []byte{0, 0, 0, 1, 0x67}, first.data[:5], "the page reads the stream's profile there")

	p.does(map[string]any{"do": "move", "x": 20, "y": 12, "seen": first.seen})
	agent := x.other()
	p.does(map[string]any{"do": "press", "button": 272})
	agent.held(272)
	p.does(map[string]any{"do": "release", "button": 272})
	agent.held()
	p.does(map[string]any{"do": "down", "code": 30, "text": "a"})
	p.does(map[string]any{"do": "up", "code": 30})
	long := strings.Repeat("한", 1500)
	p.does(map[string]any{"do": "type", "text": long + "글"})
	x.shows("a" + long + "글")
	assert.Greater(t, p.picture().seen, first.seen)
	assert.Empty(t, p.notes)
}

func TestTheSessionGoesOnWhileThePageIsOpen(t *testing.T) {
	x := serve(t, computerfake.Options{SessionTTL: 4 * time.Second})
	p := x.open()
	first := p.picture()
	time.Sleep(5 * time.Second)
	p.does(map[string]any{"do": "type", "text": "later"})
	x.shows("later")
	assert.Greater(t, p.picture().seen, first.seen)
}

func TestAPageThatMayNotControlShows(t *testing.T) {
	x := serve(t, computerfake.Options{Policy: func(a computerfake.Ask) computerfake.Decision {
		if a.Action == computerapi.ActionDeviceControl && a.Caller.Actor == "" {
			return computerfake.Refuse
		}
		return computerfake.Allow
	}})
	p := x.open()
	p.picture()
	p.noted(2)
	assert.Contains(t, p.notes[0]+p.notes[1], "keyboard/v1alpha1 is not controlled from here")
}

func TestAPageIsToldWhyItEnds(t *testing.T) {
	x := serve(t, computerfake.Options{Policy: func(a computerfake.Ask) computerfake.Decision {
		if a.Action == computerapi.ActionDeviceWatch {
			return computerfake.Refuse
		}
		return computerfake.Allow
	}})
	_, _, err := x.open().ws.Read(t.Context())
	var closed websocket.CloseError
	require.ErrorAs(t, err, &closed)
	assert.Contains(t, closed.Reason, "FORBIDDEN")
}

func TestThePageIsForItsAddressAlone(t *testing.T) {
	x := serve(t, computerfake.Options{})
	get := func(url string, edit func(*http.Request)) int {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		require.NoError(t, err)
		edit(r)
		resp, err := http.DefaultClient.Do(r)
		require.NoError(t, err)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	same := func(*http.Request) {}
	assert.Equal(t, http.StatusOK, get(x.url, same))
	address, _, _ := strings.Cut(strings.TrimPrefix(x.url, "http://"), "/")
	root := "http://" + address
	assert.Equal(t, http.StatusNotFound, get(root+"/", same))
	assert.Equal(t, http.StatusNotFound, get(root+"/session", same))
	assert.Equal(t, http.StatusForbidden, get(x.url, func(r *http.Request) { r.Host = "elsewhere.example.com" }), "a name that leads here")
	_, _, err := websocket.Dial(t.Context(), x.url+"session", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {"https://elsewhere.example.com"}}})
	assert.Error(t, err)
}

func TestAStillPersonGivesTheDevicesBack(t *testing.T) {
	x := serve(t, computerfake.Options{})
	p := x.open()
	p.picture()
	agent := x.other()
	p.does(map[string]any{"do": "press", "button": 272})
	agent.held(272)
	agent.held() // What the person held down is let go as they give the pointer back.
}

func TestWhatWasNotDoneIsSaid(t *testing.T) {
	x := serve(t, computerfake.Options{})
	p := x.open()
	p.picture()
	for range 20 { // More than the inputs that may be under way.
		p.does(map[string]any{"do": "press", "button": 9999})
	}
	for _, note := range p.noted(20) {
		assert.Contains(t, note, "no such button")
	}
}

func TestAnAgentGoesOnAfterAHalt(t *testing.T) {
	x := serveAs(t, computerv1alpha1.Role_ROLE_AGENT, computerfake.Options{})
	p := x.open()
	p.picture()
	control, _ := x.watch(&computerv1alpha1.Acquire{Capability: computerapi.CapabilityElements, Mode: computerv1alpha1.Mode_MODE_WATCH, Watch: &computerv1alpha1.Acquire_Elements{Elements: &elementsv1alpha1.Watch{}}})
	agent := &other{t: t, control: control}
	require.NoError(t, agent.control.Send(&computerv1alpha1.ControlRequest{Id: 2, Request: &computerv1alpha1.ControlRequest_Halt{
		Halt: &computerv1alpha1.Halt{Scope: computerv1alpha1.Scope_SCOPE_COMPUTER, Role: computerv1alpha1.Role_ROLE_AGENT},
	}}))
	assert.Equal(t, []string{"somebody halted the computer"}, p.noted(1))
	require.NoError(t, agent.control.Send(&computerv1alpha1.ControlRequest{Id: 3, Request: &computerv1alpha1.ControlRequest_Resume{
		Resume: &computerv1alpha1.Resume{Scope: computerv1alpha1.Scope_SCOPE_COMPUTER, Role: computerv1alpha1.Role_ROLE_AGENT},
	}}))
	agent.told(func(e *computerv1alpha1.ControlEvent) bool {
		return e.GetState() != nil && e.GetState().GetHaltedBy() == 0
	})
	p.does(map[string]any{"do": "type", "text": "on"})
	x.shows("on")
}

// changing is a policy a test changes.
type changing struct {
	mu   sync.Mutex
	says map[computerapi.Action]computerfake.Decision
}

func (c *changing) set(says map[computerapi.Action]computerfake.Decision) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.says = says
}

func (c *changing) decide(a computerfake.Ask) computerfake.Decision {
	c.mu.Lock()
	defer c.mu.Unlock()
	if d, there := c.says[a.Action]; there && a.Caller.Actor == "" {
		return d
	}
	return computerfake.Allow
}

func TestTheSessionOutlivesAPolicyThatDoesNotAnswer(t *testing.T) {
	policy := &changing{}
	x := serve(t, computerfake.Options{Policy: policy.decide})
	p := x.open()
	p.picture()
	policy.set(map[computerapi.Action]computerfake.Decision{computerapi.ActionDescribe: computerfake.Unavailable})
	time.Sleep(4 * time.Second) // Once a renewal was asked for.
	policy.set(nil)
	p.does(map[string]any{"do": "type", "text": "on"})
	x.shows("on")
}

func TestARightThatIsTakenAwayEndsThePagesSession(t *testing.T) {
	policy := &changing{}
	x := serve(t, computerfake.Options{Policy: policy.decide})
	p := x.open()
	p.picture()
	policy.set(map[computerapi.Action]computerfake.Decision{computerapi.ActionDeviceControl: computerfake.Refuse})
	ctx, cancel := context.WithTimeout(t.Context(), wait)
	defer cancel()
	var err error
	for err == nil {
		_, _, err = p.ws.Read(ctx)
	}
	assert.ErrorContains(t, err, "a lease was lost: LEASE_LOST_REASON_FORBIDDEN")
}

func TestAMoveMakesTheOneBeforeItUseless(t *testing.T) {
	inputs := make(chan screen.Input, 8)
	for _, i := range []screen.Input{{Do: "move", X: 2}, {Do: "move", X: 3}, {Do: "press"}, {Do: "move", X: 4}} {
		inputs <- i
	}
	last, ahead := screen.Newest(screen.Input{Do: "move", X: 1}, inputs, nil)
	assert.Equal(t, screen.Input{Do: "move", X: 3}, last)
	assert.Equal(t, &screen.Input{Do: "press"}, ahead)
	press, ahead := screen.Newest(*ahead, inputs, nil)
	assert.Equal(t, screen.Input{Do: "press"}, press)
	assert.Nil(t, ahead)
	assert.Len(t, inputs, 1)
}
