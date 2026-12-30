package session_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/garamsh/mica/host/internal/node/session"
	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/computer/v1alpha1/computertest"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

const keptBytes = 1 << 20

// hostCommands runs the commands as processes of the machine the test runs on, each in a process
// group of its own.
type hostCommands struct {
	mu  sync.Mutex
	run map[string]*hostCommand
}

type hostCommand struct {
	group int
	stdin io.WriteCloser
	// writing is held by the one write of input under way.
	writing chan struct{}

	mu      sync.Mutex
	changed chan struct{}
	pieces  []hostPiece
	base    uint64
	next    uint64
	taken   uint64
	end     *computerv1alpha1.ProcessEnd
}

type hostPiece struct {
	offset uint64
	output computerv1alpha1.Output
	data   []byte
}

type hostOutput struct {
	c      *hostCommand
	output computerv1alpha1.Output
}

func (o hostOutput) Write(data []byte) (int, error) {
	c := o.c
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pieces = append(c.pieces, hostPiece{offset: c.next, output: o.output, data: slices.Clone(data)})
	c.next += uint64(len(data))
	for len(c.pieces) > 1 && c.next-c.pieces[1].offset >= keptBytes {
		c.pieces = c.pieces[1:]
		c.base = c.pieces[0].offset
	}
	close(c.changed)
	c.changed = make(chan struct{})
	return len(data), nil
}

func (h *hostCommands) Start(_ context.Context, ref session.ProcessRef, spec *computerv1alpha1.StartProcess) error {
	cmd := exec.Command(spec.GetCommand()[0], spec.GetCommand()[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c := &hostCommand{changed: make(chan struct{}), writing: make(chan struct{}, 1)}
	cmd.Stdout = hostOutput{c, computerv1alpha1.Output_OUTPUT_STDOUT}
	cmd.Stderr = hostOutput{c, computerv1alpha1.Output_OUTPUT_STDERR}
	if spec.GetTakesInput() {
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return errors.Join(session.ErrNotStarted, err)
		}
		c.stdin = stdin
	}
	if err := cmd.Start(); err != nil {
		return errors.Join(session.ErrNotStarted, err)
	}
	c.group = cmd.Process.Pid
	h.mu.Lock()
	h.run[ref.ID] = c
	h.mu.Unlock()
	go func() {
		// Wait answers an error for a command that did not exit with 0, which the state tells.
		_ = cmd.Wait()
		status := cmd.ProcessState.Sys().(syscall.WaitStatus)
		end := &computerv1alpha1.ProcessEnd{Code: int32(status.ExitStatus())}
		if status.Signaled() {
			end.Signal = int32(status.Signal())
			end.Code = 128 + end.Signal
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		end.EndOffset = c.next
		c.end = end
		close(c.changed)
		c.changed = make(chan struct{})
	}()
	return nil
}

func (h *hostCommands) command(ref session.ProcessRef) *hostCommand {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.run[ref.ID]
}

func (h *hostCommands) Signal(_ context.Context, ref session.ProcessRef, signal int32) error {
	c := h.command(ref)
	if c == nil {
		return session.ErrNoProcess
	}
	err := syscall.Kill(-c.group, syscall.Signal(signal))
	if errors.Is(err, syscall.ESRCH) {
		return session.ErrNoProcess
	}
	return err
}

func (h *hostCommands) WriteInput(ctx context.Context, ref session.ProcessRef, offset uint64, data []byte, end bool) (uint64, error) {
	c := h.command(ref)
	if c == nil || c.stdin == nil {
		return 0, session.ErrNoProcess
	}
	select {
	case c.writing <- struct{}{}:
	case <-ctx.Done():
		return c.takenNow(), ctx.Err()
	}
	done := make(chan error, 1)
	go func() {
		defer func() { <-c.writing }()
		rest := data[min(c.takenNow()-offset, uint64(len(data))):]
		for len(rest) > 0 && ctx.Err() == nil {
			// A piece at most as large as a pipe's atomic write, so that what was taken is known.
			n, err := c.stdin.Write(rest[:min(len(rest), 4096)])
			c.mu.Lock()
			c.taken += uint64(n)
			c.mu.Unlock()
			if err != nil {
				done <- err
				return
			}
			rest = rest[n:]
		}
		if end && ctx.Err() == nil {
			done <- c.stdin.Close()
			return
		}
		done <- ctx.Err()
	}()
	select {
	case err := <-done:
		return c.takenNow(), err
	case <-ctx.Done():
		return c.takenNow(), ctx.Err()
	}
}

func (c *hostCommand) takenNow() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.taken
}

func (h *hostCommands) Output(ctx context.Context, ref session.ProcessRef, from uint64, fn func(uint64, computerv1alpha1.Output, []byte) error) (*computerv1alpha1.ProcessEnd, error) {
	c := h.command(ref)
	if c == nil {
		return nil, session.ErrNoProcess
	}
	for {
		c.mu.Lock()
		if from < c.base {
			defer c.mu.Unlock()
			return nil, &session.NotKeptError{Earliest: c.base}
		}
		var found *hostPiece
		for _, p := range c.pieces {
			if from < p.offset+uint64(len(p.data)) {
				found = &p
				break
			}
		}
		end, changed := c.end, c.changed
		c.mu.Unlock()
		switch {
		case found != nil:
			data := found.data[from-found.offset:]
			if err := fn(from, found.output, data); err != nil {
				return nil, err
			}
			from += uint64(len(data))
		case end != nil:
			return end, nil
		default:
			select {
			case <-changed:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
}

func (h *hostCommands) Adopt(session.ProcessRef) {}

func (h *hostCommands) InputTaken(_ context.Context, ref session.ProcessRef) (uint64, bool, error) {
	c := h.command(ref)
	if c == nil {
		return 0, false, session.ErrNoProcess
	}
	return c.takenNow(), false, nil
}

func (h *hostCommands) KeptBytes() uint64 { return keptBytes }

func (h *hostCommands) MainContainer(context.Context) (string, error) { return "main", nil }

func (h *hostCommands) killAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, c := range h.run {
		_ = syscall.Kill(-c.group, syscall.SIGKILL)
	}
}

// policy is what the suite's callers may do: an outsider nothing, and a caller with an actor all but
// take the role person.
type policy struct {
	mu      sync.Mutex
	down    bool
	expired bool
	// revoked and undecided are what the agent "alice" with the actor "bot", or the person "alice", may
	// not do and is given no answer for.
	revoked, undecided []computertest.Right
	// delayed is what the answer about a right of one of these two waits for.
	delayed map[computertest.Right]chan struct{}
}

func (p *policy) Decide(_ context.Context, who session.Principal, a session.Ask) session.Decision {
	asked := computertest.Right{Action: a.Action, Role: a.Role, Device: a.Device, Person: who.Actor == ""}
	p.mu.Lock()
	wait := p.delayed[asked]
	p.mu.Unlock()
	if wait != nil && (who.Actor == "" || who.Actor == "bot") {
		<-wait
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case p.down:
		return session.Unavailable
	case who.Name == "outsider":
		return session.Refuse
	case a.Action == computerapi.ActionRoleAssume && a.Role == computerv1alpha1.Role_ROLE_PERSON && who.Actor != "":
		return session.Refuse
	case who.Actor != "" && who.Actor != "bot":
		return session.Allow
	case slices.Contains(p.revoked, asked):
		return session.Refuse
	case slices.Contains(p.undecided, asked):
		return session.Unavailable
	}
	return session.Allow
}

var callers = map[string]session.Principal{
	"agent":    {Name: "alice", Actor: "bot"},
	"other":    {Name: "alice", Actor: "other-bot"},
	"person":   {Name: "alice"},
	"outsider": {Name: "outsider"},
}

func (p *policy) Renew(_ context.Context, who session.Principal, r session.Renewal) (session.Principal, error) {
	p.mu.Lock()
	expired := p.expired && r.Token == "agent"
	p.mu.Unlock()
	if expired {
		return session.Principal{}, errors.New("the token expired")
	}
	if r.Token == "" {
		return who, nil
	}
	next, ok := callers[r.Token]
	if !ok {
		return session.Principal{}, errors.New("the token does not verify")
	}
	return next, nil
}

// delay keeps the answer about a right back until what it answers is called.
func (p *policy) delay(r computertest.Right) func() {
	p.mu.Lock()
	defer p.mu.Unlock()
	wait := make(chan struct{})
	p.delayed = map[computertest.Right]chan struct{}{r: wait}
	return sync.OnceFunc(func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.delayed = nil
		close(wait)
	})
}

// change changes the policy, and answers what puts it back.
func (p *policy) change(to func()) func() {
	p.mu.Lock()
	defer p.mu.Unlock()
	down, expired, revoked, undecided := p.down, p.expired, p.revoked, p.undecided
	to()
	return func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.down, p.expired, p.revoked, p.undecided = down, expired, revoked, undecided
	}
}

func (p *policy) authenticate(r *http.Request) (session.Principal, bool) {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	who, ok := callers[token]
	p.mu.Lock()
	defer p.mu.Unlock()
	return who, ok && !(p.expired && token == "agent")
}

// handler serves describe and the session's two connections as a binding's caller does.
func handler(c *session.Computer, p *policy) http.Handler {
	mux := http.NewServeMux()
	refuse := func(w http.ResponseWriter, status int, name string) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "tag:sandbox.garam.sh,2026:node-api/" + name, "title": name, "status": status})
	}
	answer := func(w http.ResponseWriter, err error) {
		switch {
		case err == nil, errors.Is(err, session.ErrUpgrade):
		case errors.Is(err, session.ErrOrigin):
			refuse(w, http.StatusForbidden, computerapi.ProblemOrigin)
		case errors.Is(err, session.ErrForbidden):
			refuse(w, http.StatusForbidden, "forbidden")
		case errors.Is(err, session.ErrPolicyUnavailable):
			refuse(w, http.StatusServiceUnavailable, "authorization-unavailable")
		case errors.Is(err, session.ErrLimit):
			refuse(w, http.StatusTooManyRequests, computerapi.ProblemLimit)
		default:
			refuse(w, http.StatusBadRequest, "invalid-request")
		}
	}
	handle := func(path string, serve func(http.ResponseWriter, *http.Request, session.Principal)) {
		mux.HandleFunc("GET /"+path, func(w http.ResponseWriter, r *http.Request) {
			who, ok := p.authenticate(r)
			if !ok {
				refuse(w, http.StatusUnauthorized, "unauthenticated")
				return
			}
			serve(w, r, who)
		})
	}
	handle(computerapi.PathDescribe, func(w http.ResponseWriter, r *http.Request, who session.Principal) {
		switch p.Decide(r.Context(), who, session.Ask{Action: computerapi.ActionDescribe}) {
		case session.Allow:
		case session.Unavailable:
			answer(w, session.ErrPolicyUnavailable)
			return
		default:
			answer(w, session.ErrForbidden)
			return
		}
		data, err := protojson.Marshal(c.Description("computer", nil, wire.OnSocket(r)))
		if err != nil {
			refuse(w, http.StatusBadGateway, "runtime-failed")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	})
	handle(computerapi.PathControl, func(w http.ResponseWriter, r *http.Request, who session.Principal) {
		answer(w, c.ServeControl(w, r, who, nil))
	})
	handle(computerapi.PathMedia, func(w http.ResponseWriter, r *http.Request, who session.Principal) {
		answer(w, c.ServeMedia(w, r, who, nil))
	})
	return mux
}

// noWake is how a computer that nobody puts to sleep wakes.
func noWake(context.Context) error { return errors.New("nothing wakes this computer") }

func serve(t *testing.T, onSocket bool, set ...func(*session.Computer)) computertest.Config {
	t.Helper()
	return serveOn(t, onSocket, func(l net.Listener) net.Listener { return l }, set...)
}

// serveOn is serve with its listener wrapped.
func serveOn(t *testing.T, onSocket bool, wrap func(net.Listener) net.Listener, set ...func(*session.Computer)) computertest.Config {
	t.Helper()
	commands := &hostCommands{run: map[string]*hostCommand{}}
	p := &policy{}
	c, err := session.NewComputer(p, commands, session.NewFileStore(filepath.Join(t.TempDir(), "computer.json")), noWake, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	c.Wake()
	for _, s := range set {
		s(c)
	}
	t.Cleanup(commands.killAll)
	srv := httptest.NewUnstartedServer(http.StripPrefix("/computer", handler(c, p)))
	cfg := computertest.Config{
		Agent: computertest.Credential{Token: "agent"}, OtherAgent: computertest.Credential{Token: "other"},
		Person: computertest.Credential{Token: "person"}, Outsider: computertest.Credential{Token: "outsider"},
		Revoke: func(r computertest.Right) func() {
			return p.change(func() { p.revoked = append(slices.Clone(p.revoked), r) })
		},
		Undecided: func(r computertest.Right) func() {
			return p.change(func() { p.undecided = append(slices.Clone(p.undecided), r) })
		},
		PolicyDown: func() func() { return p.change(func() { p.down = true }) },
		Delayed:    p.delay,
		Expire: func() func() computertest.Credential {
			restore := p.change(func() { p.expired = true })
			c.Expire("alice", "bot")
			return func() computertest.Credential {
				restore()
				return computertest.Credential{Token: "agent"}
			}
		},
	}
	if onSocket {
		require.NoError(t, srv.Listener.Close())
		path := filepath.Join(t.TempDir(), "s")
		var err error
		srv.Listener, err = net.Listen("unix", path)
		require.NoError(t, err)
		srv.Listener = wrap(srv.Listener)
		srv.Config.Protocols = new(http.Protocols)
		srv.Config.Protocols.SetHTTP1(true)
		srv.Config.Protocols.SetUnencryptedHTTP2(true)
		srv.Start()
		cfg.Endpoint = wire.Endpoint{URL: "http://computer/computer", Socket: path}
	} else {
		srv.EnableHTTP2 = true
		srv.Listener = wrap(srv.Listener)
		srv.StartTLS()
		cfg.Endpoint = wire.Endpoint{URL: srv.URL + "/computer", TLS: srv.Client().Transport.(*http.Transport).TLSClientConfig}
	}
	t.Cleanup(srv.Close)
	// The sessions end first, so that no connection is left to the server.
	t.Cleanup(c.Close)
	return cfg
}

// needBaseCalls are the scenarios that make a base call, which the node API serves.
var needBaseCalls = []string{"DescribeDoesNotWake", "HaltOutlivesSleep", "HaltOfASleepingComputer", "ProcessesOverASleep", "SleepAndWake", "ComputerHaltOfBaseCalls"}

// TestTheSessionsPassTheComputerContract runs, over both bindings, the scenarios of the contract's
// suite that need no device and no base call.
func TestTheSessionsPassTheComputerContract(t *testing.T) {
	capabilities := []string{computerapi.CapabilitySession, computerapi.CapabilityProcess}
	for name, onSocket := range map[string]bool{"unix": true, "websocket": false} {
		for _, s := range computertest.Scenarios(computertest.PartSession) {
			t.Run(name+"/"+s.Name, func(t *testing.T) {
				t.Parallel()
				if slices.Contains(needBaseCalls, s.Name) {
					t.Skip("it makes a base call")
				}
				if strings.HasPrefix(s.Name, "BoundToken") {
					t.Skip("it needs what verifies a token, which is the node API's")
				}
				cfg := serve(t, onSocket)
				if !s.Applies(cfg, capabilities) {
					t.Skipf("it needs what the sessions do not serve: %v", s.Needs)
				}
				s.Check(t, cfg)
			})
		}
	}
}

func dial(t *testing.T, cfg computertest.Config, token, path string, limit int) *wire.Conn {
	t.Helper()
	conn, err := cfg.Endpoint.Dial(t.Context(), path, http.Header{"Authorization": {"Bearer " + token}}, limit)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func welcomed(t *testing.T, cfg computertest.Config, token string) (*wire.Conn, *computerv1alpha1.Welcome) {
	t.Helper()
	conn := dial(t, cfg, token, computerapi.PathControl, wire.MaxControl)
	first := &computerv1alpha1.ControlMessage{}
	_, err := conn.Receive(first)
	require.NoError(t, err)
	require.NotNil(t, first.GetWelcome())
	return conn, first.GetWelcome()
}

// The suite's scenarios of the media connection and of unknown fields need a keyboard.
func TestAMediaConnectionIsItsSessionsCallersOnly(t *testing.T) {
	for name, onSocket := range map[string]bool{"unix": true, "websocket": false} {
		t.Run(name, func(t *testing.T) {
			cfg := serve(t, onSocket)
			_, welcome := welcomed(t, cfg, "agent")
			opening := func(token, secret string) *computerv1alpha1.MediaMessage {
				conn := dial(t, cfg, token, computerapi.PathMedia, wire.MaxMedia)
				require.NoError(t, conn.Send(&computerv1alpha1.MediaRequest{Id: 1, Request: &computerv1alpha1.MediaRequest_OpenMedia{
					OpenMedia: &computerv1alpha1.OpenMedia{Session: welcome.GetSession(), MediaToken: secret},
				}}))
				answer := &computerv1alpha1.MediaMessage{}
				_, err := conn.Receive(answer)
				require.NoError(t, err)
				return answer
			}
			const gone = computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE
			require.Equal(t, gone, opening("agent", "not the token").GetMediaRefused().GetRefusal().GetReason())
			require.Equal(t, gone, opening("other", welcome.GetMediaToken()).GetMediaRefused().GetRefusal().GetReason())
			require.NotNil(t, opening("agent", welcome.GetMediaToken()).GetMediaOpened())
		})
	}
}

// unknownField is field 2000, a varint of 1, which no message of the contract has.
var unknownField = protoreflect.RawFields{0x80, 0x7d, 0x01}

func TestARequestWithAFieldTheComputerDoesNotKnowIsRefused(t *testing.T) {
	cfg := serve(t, false)
	conn, welcome := welcomed(t, cfg, "agent")
	halt := func(id uint64, unknown protoreflect.RawFields) computerv1alpha1.RefusalReason {
		asked := &computerv1alpha1.Halt{Scope: computerv1alpha1.Scope_SCOPE_SESSION}
		asked.ProtoReflect().SetUnknown(unknown)
		require.NoError(t, conn.Send(&computerv1alpha1.ControlRequest{Id: id, Request: &computerv1alpha1.ControlRequest_Halt{Halt: asked}}))
		for {
			m := &computerv1alpha1.ControlMessage{}
			_, err := conn.Receive(m)
			require.NoError(t, err)
			if a := m.GetAnswer(); a.GetId() == id {
				return a.GetRefusal().GetReason()
			}
		}
	}
	require.Equal(t, computerv1alpha1.RefusalReason_REFUSAL_REASON_UNSPECIFIED, halt(1, nil))
	require.Equal(t, computerv1alpha1.RefusalReason_REFUSAL_REASON_UNKNOWN_FIELD, halt(2, unknownField))

	media := dial(t, cfg, "agent", computerapi.PathMedia, wire.MaxMedia)
	send := func(req *computerv1alpha1.MediaRequest) *computerv1alpha1.MediaMessage {
		require.NoError(t, media.Send(req))
		m := &computerv1alpha1.MediaMessage{}
		_, err := media.Receive(m)
		require.NoError(t, err)
		return m
	}
	require.NotNil(t, send(&computerv1alpha1.MediaRequest{Id: 1, Request: &computerv1alpha1.MediaRequest_OpenMedia{
		OpenMedia: &computerv1alpha1.OpenMedia{Session: welcome.GetSession(), MediaToken: welcome.GetMediaToken()},
	}}).GetMediaOpened())
	odd := &computerv1alpha1.MediaRequest{Id: 2, Request: &computerv1alpha1.MediaRequest_ReadProcess{ReadProcess: &computerv1alpha1.ReadProcess{}}}
	odd.ProtoReflect().SetUnknown(unknownField)
	require.Equal(t, computerv1alpha1.RefusalReason_REFUSAL_REASON_UNKNOWN_FIELD, send(odd).GetMediaRefused().GetRefusal().GetReason())
}
