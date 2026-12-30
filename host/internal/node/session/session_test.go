package session

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
)

const (
	reasonInvalid     = computerv1alpha1.RefusalReason_REFUSAL_REASON_INVALID
	reasonForbidden   = computerv1alpha1.RefusalReason_REFUSAL_REASON_FORBIDDEN
	reasonUnavailable = computerv1alpha1.RefusalReason_REFUSAL_REASON_POLICY_UNAVAILABLE
	reasonUnsupported = computerv1alpha1.RefusalReason_REFUSAL_REASON_UNSUPPORTED
	reasonGone        = computerv1alpha1.RefusalReason_REFUSAL_REASON_GONE
	reasonHalted      = computerv1alpha1.RefusalReason_REFUSAL_REASON_HALTED
	reasonLimit       = computerv1alpha1.RefusalReason_REFUSAL_REASON_LIMIT
	reasonExpired     = computerv1alpha1.RefusalReason_REFUSAL_REASON_CREDENTIAL_EXPIRED

	sessionScope  = computerv1alpha1.Scope_SCOPE_SESSION
	computerScope = computerv1alpha1.Scope_SCOPE_COMPUTER
)

var (
	anAgent = Principal{Name: "tool", Actor: "model"}
	aPerson = Principal{Name: "ada"}
)

// policy lets the person take either role and anyone else only the agent's, unless told otherwise.
type policy struct {
	mu sync.Mutex
	// answer, when set and it answers true, decides instead.
	answer func(context.Context, Principal, Ask) (Decision, bool)
}

func (p *policy) set(answer func(context.Context, Principal, Ask) (Decision, bool)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.answer = answer
}

func (p *policy) Decide(ctx context.Context, who Principal, a Ask) Decision {
	p.mu.Lock()
	answer := p.answer
	p.mu.Unlock()
	if answer != nil {
		if d, ok := answer(ctx, who, a); ok {
			return d
		}
	}
	if a.Action == computerapi.ActionRoleAssume && a.Role == rolePerson && who.caller() != aPerson.caller() {
		return Refuse
	}
	return Allow
}

// Renew takes a token "<name>" or "<name>/<actor>" that holds for an hour; "" keeps the credential.
func (p *policy) Renew(_ context.Context, who Principal, r Renewal) (Principal, error) {
	switch r.Token {
	case "":
		return who, nil
	case "other":
		return Principal{Name: "other"}, nil
	case "bad":
		return Principal{}, errors.New("no token")
	case "another actor":
		return Principal{Name: who.Name, Actor: "another"}, nil
	}
	who.Expires = time.Now().Add(time.Hour)
	return who, nil
}

type client struct {
	t *testing.T
	s *Session
	// events are the events received on the way to an answer.
	events []*computerv1alpha1.ControlEvent
	id     uint64
	role   computerv1alpha1.Role
}

// run is a test of one computer in a bubble, whose time passes only when every goroutine waits.
func run(t *testing.T, test func(t *testing.T, c *Computer, p *policy)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		p := &policy{}
		c, err := NewComputer(p, newCommands(), &memory{}, noWake, slog.New(slog.DiscardHandler))
		require.NoError(t, err)
		defer c.Close()
		c.Wake()
		test(t, c, p)
	})
}

// noWake is how a computer that nobody puts to sleep wakes.
func noWake(context.Context) error { return errors.New("nothing wakes this computer") }

func open(t *testing.T, c *Computer, who Principal) *client {
	t.Helper()
	s, err := c.Open(t.Context(), who, 0)
	require.NoError(t, err)
	cl := &client{t: t, s: s, role: roleAgent}
	if who.caller() == aPerson.caller() {
		cl.role = rolePerson
	}
	require.NotNil(t, cl.receive().GetWelcome())
	return cl
}

func (c *client) receive() *computerv1alpha1.ControlMessage {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(c.t.Context(), 30*time.Second)
	defer cancel()
	m, err := c.s.Receive(ctx)
	require.NoError(c.t, err)
	return m
}

func (c *client) send(r *computerv1alpha1.ControlRequest) uint64 {
	c.t.Helper()
	c.id++
	r.Id = c.id
	require.True(c.t, c.s.Handle(r))
	return c.id
}

func (c *client) answer(id uint64) *computerv1alpha1.Answer {
	c.t.Helper()
	for {
		m := c.receive()
		if a := m.GetAnswer(); a != nil && a.GetId() == id {
			return a
		}
		if e := m.GetEvent(); e != nil {
			c.events = append(c.events, e)
		}
	}
}

// next is the next event that is kind.
func (c *client) next(kind func(*computerv1alpha1.ControlEvent) bool) *computerv1alpha1.ControlEvent {
	c.t.Helper()
	for {
		for i, e := range c.events {
			if kind(e) {
				c.events = c.events[i+1:]
				return e
			}
		}
		m := c.receive()
		if e := m.GetEvent(); e != nil {
			c.events = append(c.events, e)
		}
	}
}

func (c *client) ask(r *computerv1alpha1.ControlRequest) *computerv1alpha1.Answer {
	c.t.Helper()
	return c.answer(c.send(r))
}

func (c *client) must(r *computerv1alpha1.ControlRequest) *computerv1alpha1.Answer {
	c.t.Helper()
	a := c.ask(r)
	require.Nil(c.t, a.GetRefusal())
	return a
}

func (c *client) refused(reason computerv1alpha1.RefusalReason, r *computerv1alpha1.ControlRequest) {
	c.t.Helper()
	assert.Equal(c.t, reason.String(), c.ask(r).GetRefusal().GetReason().String())
}

func (c *client) lease(ttl time.Duration) string {
	c.t.Helper()
	r := acquire(c.role)
	if ttl != 0 {
		r.GetAcquire().Ttl = durationpb.New(ttl)
	}
	return c.must(r).GetAcquired().GetLease()
}

func (c *client) ended() bool {
	c.s.c.mu.Lock()
	defer c.s.c.mu.Unlock()
	return c.s.ended
}

func acquire(role computerv1alpha1.Role) *computerv1alpha1.ControlRequest {
	return &computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Acquire{
		Acquire: &computerv1alpha1.Acquire{Capability: computerapi.CapabilityProcess, Role: role},
	}}
}

func renew(token string) *computerv1alpha1.ControlRequest {
	return &computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Renew{Renew: &computerv1alpha1.Renew{Token: token}}}
}

func release(lease string) *computerv1alpha1.ControlRequest {
	return &computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_ReleaseLease{
		ReleaseLease: &computerv1alpha1.ReleaseLease{Lease: lease},
	}}
}

func halt(scope computerv1alpha1.Scope, role computerv1alpha1.Role) *computerv1alpha1.ControlRequest {
	return &computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Halt{Halt: &computerv1alpha1.Halt{Scope: scope, Role: role}}}
}

func resume(scope computerv1alpha1.Scope, role computerv1alpha1.Role) *computerv1alpha1.ControlRequest {
	return &computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Resume{Resume: &computerv1alpha1.Resume{Scope: scope, Role: role}}}
}

func lost(e *computerv1alpha1.ControlEvent) bool   { return e.GetLeaseLost() != nil }
func stated(e *computerv1alpha1.ControlEvent) bool { return e.GetState() != nil }
func raised(e *computerv1alpha1.ControlEvent) bool { return e.GetEpochRaised() != nil }

// hang answers no question of who until the test ends the asking.
func hang(who Principal) func(context.Context, Principal, Ask) (Decision, bool) {
	return func(ctx context.Context, p Principal, _ Ask) (Decision, bool) {
		if p.caller() != who.caller() {
			return Refuse, false
		}
		<-ctx.Done()
		return Unavailable, true
	}
}

// Whatever an agent does, a person can still come and stop the computer at once.
func TestAnAgentCannotKeepAPersonFromHalting(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		// Agents of many actors take every session they can, and fill each with leases and requests.
		var agents []*client
		for n := 0; ; n++ {
			s, err := c.Open(t.Context(), Principal{Name: "tool", Actor: strconv.Itoa(n / sessionsPerCaller)}, 0)
			if err != nil {
				require.ErrorIs(t, err, ErrLimit)
				break
			}
			a := &client{t: t, s: s, role: roleAgent}
			a.receive()
			for range leasesPerSession {
				a.lease(0)
			}
			a.refused(reasonLimit, acquire(roleAgent))
			agents = append(agents, a)
		}
		require.Len(t, agents, allSessions)
		p.set(hang(Principal{Name: "tool", Actor: "0"}))
		busy := agents[0]
		for range waitingRequests + 1 {
			busy.send(acquire(roleAgent))
		}
		busy.refused(reasonLimit, acquire(roleAgent))

		start := time.Now()
		person := openAs(t, c, aPerson, rolePerson)
		person.must(halt(computerScope, rolePerson))
		assert.Zero(t, time.Since(start), "a person's halt waits for nothing of an agent's")
		agents[1].next(raised)
		// A halt is taken from a session whose requests all wait, too.
		assert.NotNil(t, busy.ask(halt(sessionScope, 0)).GetHalted())
	})
}

func TestSessionsAreCountedByCaller(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		var first *client
		for range sessionsPerCaller {
			s := open(t, c, anAgent)
			if first == nil {
				first = s
			}
		}
		_, err := c.Open(t.Context(), anAgent, 0)
		require.ErrorIs(t, err, ErrLimit)
		open(t, c, Principal{Name: "tool"})
		first.s.Close()
		open(t, c, anAgent)
	})
}

func openAs(t *testing.T, c *Computer, who Principal, role computerv1alpha1.Role) *client {
	t.Helper()
	s, err := c.Open(t.Context(), who, role)
	require.NoError(t, err)
	cl := &client{t: t, s: s, role: role}
	require.NotNil(t, cl.receive().GetWelcome())
	return cl
}

func endedFor(c *client) computerv1alpha1.SessionEndReason {
	c.t.Helper()
	return c.next(func(e *computerv1alpha1.ControlEvent) bool { return e.GetSessionEnded() != nil }).GetSessionEnded().GetReason()
}

// A program under the person's own credential that takes every session the person may have does
// not keep the person from a session that halts.
func TestARoomIsKeptForAPersonWhoNamesTheRole(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		for range sessionsPerCaller {
			openAs(t, c, aPerson, roleAgent)
		}
		_, err := c.Open(t.Context(), aPerson, 0)
		require.ErrorIs(t, err, ErrLimit)
		_, err = c.Open(t.Context(), aPerson, roleAgent)
		require.ErrorIs(t, err, ErrLimit)

		kept := openAs(t, c, aPerson, rolePerson)
		kept.must(halt(computerScope, rolePerson))
		// The newest gets the place.
		again := openAs(t, c, aPerson, rolePerson)
		assert.Equal(t, computerv1alpha1.SessionEndReason_SESSION_END_REASON_REPLACED, endedFor(kept))
		again.must(resume(computerScope, rolePerson))
	})
}

// The place that is kept is each caller's own: one person does not replace another.
func TestAPersonDoesNotReplaceAnothersKeptSession(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		p.set(func(context.Context, Principal, Ask) (Decision, bool) { return Allow, true })
		for n := range allSessions {
			open(t, c, Principal{Name: strconv.Itoa(n)})
		}
		first := openAs(t, c, aPerson, rolePerson)
		openAs(t, c, Principal{Name: "another person"}, rolePerson)
		synctest.Wait()
		assert.False(t, first.s.ended)
		first.must(halt(computerScope, rolePerson))
	})
}

// Every place of every caller is taken, and a person still comes in; one the policy does not make a
// person gets no place.
func TestTheRoomThatIsKeptIsBeyondEveryBound(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		for n := range allSessions {
			open(t, c, Principal{Name: strconv.Itoa(n)})
		}
		_, err := c.Open(t.Context(), Principal{Name: "script"}, 0)
		require.ErrorIs(t, err, ErrLimit)
		_, err = c.Open(t.Context(), anAgent, rolePerson)
		require.ErrorIs(t, err, ErrForbidden)
		openAs(t, c, aPerson, rolePerson).must(halt(computerScope, rolePerson))
	})
}

func TestTheRoleOfTheUpgradeIsTheSessions(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		s := openAs(t, c, aPerson, rolePerson)
		s.refused(reasonInvalid, acquire(roleAgent))
		_, err := c.Open(t.Context(), aPerson, 9)
		require.ErrorIs(t, err, ErrRole)

		p.set(func(_ context.Context, _ Principal, a Ask) (Decision, bool) {
			return Refuse, a.Action == computerapi.ActionRoleAssume
		})
		s.send(renew(""))
		synctest.Wait()
		assert.Equal(t, computerv1alpha1.SessionEndReason_SESSION_END_REASON_FORBIDDEN, endedFor(s))
		_, err = s.s.Receive(t.Context())
		require.ErrorIs(t, err, ErrEnded)
	})
}

func TestASessionIsToldWhyItEnded(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s := open(t, c, anAgent)
		time.Sleep(sessionTTL)
		assert.Equal(t, computerv1alpha1.SessionEndReason_SESSION_END_REASON_NOT_RENEWED, endedFor(s))
		other := open(t, c, anAgent)
		c.Close()
		assert.Equal(t, computerv1alpha1.SessionEndReason_SESSION_END_REASON_COMPUTER_GONE, endedFor(other))
	})
}

// What was refused ends at once, also while another question has no answer (CC-10, CC-44).
func TestARefusalIsNotHiddenByAQuestionWithNoAnswer(t *testing.T) {
	for name, refused := range map[string]computerapi.Action{"the session": computerapi.ActionDescribe, "a lease": computerapi.ActionProcess} {
		t.Run(name, func(t *testing.T) {
			run(t, func(t *testing.T, c *Computer, p *policy) {
				s := open(t, c, anAgent)
				lease := s.lease(time.Minute)
				p.set(func(_ context.Context, _ Principal, a Ask) (Decision, bool) {
					if a.Action == refused {
						return Refuse, true
					}
					return Unavailable, a.Action == computerapi.ActionDescribe || a.Action == computerapi.ActionProcess
				})
				if refused == computerapi.ActionDescribe {
					s.send(renew(""))
					synctest.Wait()
					assert.True(t, s.ended())
					return
				}
				s.refused(reasonUnavailable, renew(""))
				assert.Equal(t, lease, s.next(lost).GetLeaseLost().GetLease())
			})
		})
	}
}

// A computer's Resume does not undo a halt another session sent after it.
func TestAResumeDoesNotUndoAnotherSessionsLaterHalt(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		a, b := open(t, c, aPerson), open(t, c, aPerson)
		a.must(halt(computerScope, rolePerson))
		gate := make(chan struct{})
		p.set(func(_ context.Context, _ Principal, k Ask) (Decision, bool) {
			if k.Action == computerapi.ActionResume {
				<-gate
			}
			return Allow, true
		})
		id := a.send(resume(computerScope, rolePerson))
		synctest.Wait()
		b.must(halt(computerScope, rolePerson))
		close(gate)
		assert.Equal(t, reasonHalted, a.answer(id).GetRefusal().GetReason())
		assert.Equal(t, rolePerson, c.state().GetHaltedBy())
	})
}

// A halt that was sent is done, also when its session ends before the policy answers.
func TestAHaltOfASessionThatEndsIsDone(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		s := open(t, c, aPerson)
		p.set(func(ctx context.Context, _ Principal, _ Ask) (Decision, bool) {
			select {
			case <-time.After(time.Second):
				return Allow, true
			case <-ctx.Done():
				return Unavailable, true
			}
		})
		s.send(halt(computerScope, rolePerson))
		s.s.Close()
		time.Sleep(3 * time.Second)
		synctest.Wait()
		assert.Equal(t, rolePerson, c.state().GetHaltedBy())
	})
}

// A halt of the computer that the policy does not answer keeps no halt of the session waiting.
func TestAHaltThatWaitsForThePolicyKeepsNoOtherWaiting(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		s := open(t, c, aPerson)
		p.set(hang(aPerson))
		start := time.Now()
		computer := s.send(halt(computerScope, rolePerson))
		s.must(halt(sessionScope, 0))
		assert.Zero(t, time.Since(start))
		assert.Equal(t, reasonUnavailable, s.answer(computer).GetRefusal().GetReason())
		assert.Equal(t, haltAskTimeout, time.Since(start))
	})
}

// A Resume sent right after a halt of the computer is done after it, and is not refused for it.
func TestAResumeFollowsTheHaltSentBeforeIt(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		s := open(t, c, aPerson)
		p.set(func(_ context.Context, _ Principal, k Ask) (Decision, bool) {
			if k.Action == computerapi.ActionHalt {
				time.Sleep(time.Second)
			}
			return Allow, true
		})
		s.send(halt(computerScope, rolePerson))
		s.must(resume(computerScope, rolePerson))
		assert.Zero(t, c.state().GetHaltedBy())
	})
}

// A halt and a resume of the computer need the role and the action, and a role that is refused
// stays refused (CC-9, CC-28).
func TestAHaltAndAResumeNeedBothRights(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		person, agent := open(t, c, aPerson), open(t, c, anAgent)
		person.must(halt(computerScope, rolePerson))
		agent.refused(reasonForbidden, resume(computerScope, rolePerson))
		agent.refused(reasonForbidden, halt(computerScope, rolePerson))
		for _, action := range []computerapi.Action{computerapi.ActionHalt, computerapi.ActionResume} {
			p.set(func(_ context.Context, _ Principal, k Ask) (Decision, bool) { return Refuse, k.Action == action })
			r := halt(computerScope, rolePerson)
			if action == computerapi.ActionResume {
				r = resume(computerScope, rolePerson)
			}
			person.refused(reasonForbidden, r)
		}
		assert.Equal(t, rolePerson, c.state().GetHaltedBy())
	})
}

func TestAPersonsHaltAfterAnAgentsIsAPersons(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		person, agent := open(t, c, aPerson), open(t, c, anAgent)
		agent.must(halt(computerScope, roleAgent))
		person.must(halt(computerScope, rolePerson))
		agent.refused(reasonForbidden, resume(computerScope, roleAgent))
		assert.Equal(t, rolePerson, c.state().GetHaltedBy())
	})
}

// A halt of the computer says the session's role (CC-46).
func TestAHaltSetsTheSessionsRole(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s := open(t, c, aPerson)
		s.must(halt(computerScope, roleAgent))
		s.refused(reasonInvalid, acquire(rolePerson))
	})
}

func TestARenewalKeepsTheActorAndChangesTheNonce(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s := open(t, c, anAgent)
		first := s.must(renew("")).GetRenewed().GetNonce()
		assert.NotEqual(t, first, s.must(renew("")).GetRenewed().GetNonce())
		s.refused(reasonForbidden, renew("another actor"))
	})
}

func TestACredentialThatExpiredWhileARequestWaitedIsRefused(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		who := anAgent
		who.Expires = time.Now().Add(10 * time.Second)
		s := open(t, c, who)
		gate := make(chan struct{})
		p.set(func(context.Context, Principal, Ask) (Decision, bool) { <-gate; return Allow, true })
		s.send(acquire(roleAgent))
		waiting := s.send(acquire(roleAgent))
		time.Sleep(10 * time.Second)
		close(gate)
		assert.Equal(t, reasonExpired, s.answer(waiting).GetRefusal().GetReason())
	})
}

func TestAnIDThatStillWaitsIsRefused(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		s := open(t, c, anAgent)
		p.set(hang(anAgent))
		id := s.send(acquire(roleAgent))
		require.True(t, s.s.Handle(&computerv1alpha1.ControlRequest{Id: id}))
		assert.Equal(t, reasonInvalid, s.answer(id).GetRefusal().GetReason())
	})
}

func TestOpenAsksThePolicy(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		for decision, want := range map[Decision]error{Refuse: ErrForbidden, Unavailable: ErrPolicyUnavailable} {
			p.set(func(context.Context, Principal, Ask) (Decision, bool) { return decision, true })
			_, err := c.Open(t.Context(), aPerson, 0)
			require.ErrorIs(t, err, want)
		}
	})
}

func TestLeases(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		s := open(t, c, anAgent)
		for asked, given := range map[time.Duration]time.Duration{0: defaultTTL, time.Millisecond: minTTL, time.Hour: maxTTL} {
			r := acquire(roleAgent)
			if asked != 0 {
				r.GetAcquire().Ttl = durationpb.New(asked)
			}
			got := s.must(r).GetAcquired()
			assert.Equal(t, given, got.GetTtl().AsDuration())
			s.must(release(got.GetLease()))
		}
		s.refused(reasonGone, release("lease-1"))

		short := s.lease(2 * time.Second)
		for range 3 {
			time.Sleep(time.Second)
			assert.Equal(t, []string{short}, s.must(renew("")).GetRenewed().GetLeases())
		}
		started := time.Now()
		e := s.next(lost)
		assert.Equal(t, 2*time.Second, time.Since(started))
		assert.Equal(t, computerv1alpha1.LeaseLostReason_LEASE_LOST_REASON_EXPIRED, e.GetLeaseLost().GetReason())
		s.refused(reasonGone, release(short))
	})
}

func TestAcquireRefusals(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		s := open(t, c, aPerson)
		device := acquire(rolePerson)
		device.GetAcquire().Capability = computerapi.CapabilityMonitor
		s.refused(reasonUnsupported, device)
		s.refused(reasonInvalid, acquire(0))
		moded := acquire(rolePerson)
		moded.GetAcquire().Mode = computerv1alpha1.Mode_MODE_CONTROL
		s.refused(reasonInvalid, moded)
		p.set(func(context.Context, Principal, Ask) (Decision, bool) { return Unavailable, true })
		s.refused(reasonUnavailable, acquire(rolePerson))
		p.set(nil)

		s.must(acquire(roleAgent))
		s.refused(reasonInvalid, acquire(rolePerson))
		s.refused(reasonInvalid, halt(computerScope, rolePerson))
		s.refused(reasonInvalid, resume(computerScope, rolePerson))

		open(t, c, anAgent).refused(reasonForbidden, acquire(rolePerson))
	})
}

func TestRenewal(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		s := open(t, c, anAgent)
		lease := s.lease(30 * time.Second)
		s.refused(reasonForbidden, renew("bad"))
		s.refused(reasonForbidden, renew("other"))

		p.set(func(context.Context, Principal, Ask) (Decision, bool) { return Unavailable, true })
		s.refused(reasonUnavailable, renew(""))
		p.set(func(_ context.Context, _ Principal, a Ask) (Decision, bool) {
			assert.True(t, a.Fresh, "a renewal asks past any cached decision")
			return Refuse, a.Action == computerapi.ActionProcess
		})
		assert.Empty(t, s.must(renew("")).GetRenewed().GetLeases())
		e := s.next(lost)
		assert.Equal(t, lease, e.GetLeaseLost().GetLease())
		assert.Equal(t, computerv1alpha1.LeaseLostReason_LEASE_LOST_REASON_FORBIDDEN, e.GetLeaseLost().GetReason())

		p.set(func(_ context.Context, _ Principal, a Ask) (Decision, bool) {
			return Refuse, a.Action == computerapi.ActionDescribe
		})
		s.send(renew(""))
		synctest.Wait()
		assert.True(t, s.ended(), "a lost right to the computer ends the session")
	})
}

func TestASessionThatIsNotRenewedEnds(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s := open(t, c, anAgent)
		for range 3 {
			time.Sleep(sessionTTL / 2)
			s.must(renew(""))
		}
		time.Sleep(sessionTTL - time.Millisecond)
		synctest.Wait()
		require.False(t, s.ended())
		time.Sleep(time.Millisecond)
		synctest.Wait()
		require.True(t, s.ended())
		assert.Equal(t, computerv1alpha1.SessionEndReason_SESSION_END_REASON_NOT_RENEWED, endedFor(s))
		_, err := s.s.Receive(t.Context())
		require.ErrorIs(t, err, ErrEnded)
		assert.False(t, s.s.Handle(renew("")))
	})
}

func TestAnExpiredCredentialOnlyEndsThings(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		who := anAgent
		who.Expires = time.Now().Add(10 * time.Second)
		s := open(t, c, who)
		lease := s.lease(time.Minute)
		time.Sleep(10 * time.Second)
		s.refused(reasonExpired, acquire(roleAgent))
		s.refused(reasonExpired, halt(computerScope, roleAgent))
		s.must(halt(sessionScope, 0))
		s.must(release(lease))
		s.refused(reasonExpired, resume(sessionScope, 0))
		s.must(renew("fresh"))
		s.must(resume(sessionScope, 0))
	})
}

func TestSessionHalt(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		s := open(t, c, anAgent)
		p.set(func(context.Context, Principal, Ask) (Decision, bool) { return Refuse, true })
		assert.Equal(t, uint64(2), s.must(halt(sessionScope, 0)).GetHalted().GetEpoch(), "it needs no right but the session")
		assert.Equal(t, uint64(2), s.must(resume(sessionScope, 0)).GetResumed().GetEpoch())
		s.refused(reasonInvalid, halt(0, 0))
	})
}

// A resume that was sent before a halt, and still waits, does not undo the halt.
func TestAWaitingResumeDoesNotUndoALaterHalt(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		s := open(t, c, aPerson)
		gate := make(chan struct{})
		p.set(func(_ context.Context, _ Principal, a Ask) (Decision, bool) {
			if a.Action == computerapi.ActionProcess {
				<-gate
			}
			return Allow, true
		})
		s.send(acquire(rolePerson))
		waiting := s.send(resume(sessionScope, 0))
		s.send(halt(sessionScope, 0))
		close(gate)
		assert.Equal(t, reasonHalted, s.answer(waiting).GetRefusal().GetReason())
	})
}

// Each scope counts its own halts (CC-26).
func TestAResumeOfTheSessionIsNotUndoneByAHaltOfTheComputer(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		s := open(t, c, aPerson)
		gate := make(chan struct{})
		p.set(func(_ context.Context, _ Principal, a Ask) (Decision, bool) {
			if a.Action == computerapi.ActionProcess {
				<-gate
			}
			return Allow, true
		})
		s.send(acquire(rolePerson))
		s.must(halt(sessionScope, 0))
		waiting := s.send(resume(sessionScope, 0))
		s.send(halt(computerScope, rolePerson))
		close(gate)
		assert.NotNil(t, s.answer(waiting).GetResumed())
	})
}

func TestComputerHalt(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		agent, idle, person := open(t, c, anAgent), open(t, c, anAgent), open(t, c, aPerson)
		agent.lease(0)
		person.lease(0)
		other := open(t, c, Principal{Name: "other"})
		other.lease(0)

		agent.must(halt(computerScope, roleAgent))
		assert.Equal(t, roleAgent, person.next(stated).GetState().GetHaltedBy())
		assert.Equal(t, uint64(2), other.next(raised).GetEpochRaised().GetEpoch(), "every agent's session")
		assert.Equal(t, uint64(1), idle.s.epoch, "a session with no role is no agent's")
		assert.Equal(t, uint64(1), person.s.epoch, "a person's sessions go on")
		person.must(resume(computerScope, rolePerson))
		assert.Zero(t, agent.next(func(e *computerv1alpha1.ControlEvent) bool { return stated(e) && e.GetState().GetHaltedBy() == 0 }).GetState().GetHaltedBy())

		agent.must(halt(computerScope, roleAgent))
		other.must(resume(computerScope, roleAgent))
	})
}

func TestAPersonsHaltIsAPersonsToResume(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		agent, person := open(t, c, anAgent), open(t, c, aPerson)
		person.must(halt(computerScope, rolePerson))
		agent.refused(reasonForbidden, resume(computerScope, roleAgent))
		agent.must(halt(computerScope, roleAgent))
		agent.refused(reasonForbidden, resume(computerScope, roleAgent))
		assert.Equal(t, rolePerson, open(t, c, anAgent).s.c.state().GetHaltedBy())
		person.must(resume(computerScope, rolePerson))
		assert.Zero(t, c.state().GetHaltedBy())
	})
}

func TestAClientThatDoesNotReadLosesItsSession(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, _ *policy) {
		s := open(t, c, anAgent)
		for id := uint64(1); s.s.Handle(&computerv1alpha1.ControlRequest{Id: id}); id++ {
			synctest.Wait()
			require.Less(t, id, uint64(unreadBytes), "what waits to be sent is bounded")
		}
		assert.True(t, s.ended())
	})
}

func TestARenewalAsksEachQuestionOnce(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		cl := open(t, c, anAgent)
		var leases []string
		for range 8 {
			leases = append(leases, cl.lease(0))
		}
		// All of them end after ten seconds, and the policy takes one for each answer.
		asked := map[Ask]int{}
		p.set(func(_ context.Context, _ Principal, a Ask) (Decision, bool) {
			time.Sleep(time.Second)
			asked[a]++
			return Allow, true
		})
		assert.ElementsMatch(t, leases, cl.must(renew("")).GetRenewed().GetLeases())
		assert.Equal(t, map[Ask]int{
			{Action: computerapi.ActionDescribe, Fresh: true}: 1, {Action: computerapi.ActionRoleAssume, Role: roleAgent, Fresh: true}: 1,
			{Action: computerapi.ActionProcess, Fresh: true}: 1,
		}, asked)
	})
}
