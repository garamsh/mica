package computertest

import (
	"net/http"
	"strings"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/computer/v1alpha1/internal/script"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

const (
	reasonLimit = computerv1alpha1.RefusalReason_REFUSAL_REASON_LIMIT
	// unbounded is where the suite stops counting: a computer that allows as many has no bound.
	unbounded = 1024
)

func limitScenarios() []Scenario {
	return []Scenario{
		{Name: "SessionLimit", Part: PartSession, Covers: []string{"CC-42"}, run: checkSessionLimit},
		{Name: "RoomForAPerson", Part: PartSession, Covers: []string{"CC-42"}, run: checkRoom},
		{Name: "LeaseLimit", Part: PartSession, Covers: []string{"CC-42"}, Needs: needsProcess, run: checkLeaseLimit},
		{Name: "ProcessLimit", Part: PartSession, Covers: []string{"CC-42"}, Needs: needsProcess, run: checkProcessLimit},
		{Name: "ProcessLimitOfEachRole", Part: PartSession, Covers: []string{"CC-42"}, Needs: needsProcess, run: checkRolesProcesses},
		{Name: "PoolLimit", Part: PartSession, Covers: []string{"CC-42"}, Needs: needsMonitor, Binding: wire.BindingUnix, run: checkPoolLimit},
		{Name: "PoolsThatClosed", Part: PartSession, Covers: []string{"CC-42"}, Needs: needsMonitor, Binding: wire.BindingUnix, run: checkClosedPools},
		{Name: "PoolOfAnExpiredLease", Part: PartSession, Covers: []string{"CC-42"}, Needs: needsMonitor, Binding: wire.BindingUnix, run: checkExpiredPools},
		{Name: "KeptPoolsHaveABound", Part: PartSession, Covers: []string{"CC-42"}, Needs: needsMonitor, Binding: wire.BindingUnix, run: checkKeptPools},
		{Name: "RequestLimit", Part: PartSession, Covers: []string{"CC-42"}, Needs: needsProcess, run: checkRequestLimit},
		{Name: "ClientThatDoesNotRead", Part: PartSession, Covers: []string{"CC-42"}, Needs: needsProcess, run: checkUnread},
		{Name: "KeyLength", Part: PartSession, Covers: []string{"CC-42"}, Needs: needsKeyboard, run: checkKeyLength},
	}
}

// fill opens sessions of a caller until one is refused.
func (s *suite) fill(cred Credential) []*wire.Conn {
	s.Helper()
	var open []*wire.Conn
	for {
		conn, err := s.dial(cred, computerapi.PathControl, wire.MaxControl)
		if err != nil {
			s.isRefusal(err, http.StatusTooManyRequests, "/"+computerapi.ProblemLimit)
			return open
		}
		s.Cleanup(func() { _ = conn.Close() })
		open = append(open, conn)
		require.Less(s, len(open), unbounded, "a computer bounds its sessions")
	}
}

func checkRoom(s *suite) {
	s.fill(s.Agent)
	s.fill(s.OtherAgent)
	// A person's own scripts are callers as the person is.
	s.fill(s.Person)
	// The person comes again while the computer still takes the lost connection for theirs.
	lost := s.openAt(s.Person, asPerson)
	header := s.header(s.Person, asPerson)
	header.Set("Origin", "https://page.example")
	_, err := s.Endpoint.Dial(s.Context(), asPerson, header, wire.MaxControl)
	s.isRefusal(err, http.StatusForbidden, "/"+computerapi.ProblemOrigin)
	s.need(s.Revoke != nil, "Revoke")
	restore := s.Revoke(Right{Action: computerapi.ActionRoleAssume, Role: person, Person: true})
	_, err = s.dial(s.Person, asPerson, wire.MaxControl)
	s.isRefusal(err, http.StatusForbidden, "")
	restore()
	lost.renew()
	p := s.openAt(s.Person, asPerson)
	lost.toldWhy(computerv1alpha1.SessionEndReason_SESSION_END_REASON_REPLACED)
	p.halt(ofComputer, person)
	assert.Equal(s, person.String(), s.describe(s.Person).GetState().GetHaltedBy().String())
	p.resume(ofComputer, person)
}

func checkSessionLimit(s *suite) {
	open := s.fill(s.Agent)
	require.GreaterOrEqual(s, len(open), 8)
	// Upgrades that come at once are counted as those that come one after another.
	conns := make(chan *wire.Conn)
	for range 2 * len(open) {
		go func() {
			conn, _ := s.dial(s.OtherAgent, computerapi.PathControl, wire.MaxControl)
			conns <- conn
		}()
	}
	var others []*wire.Conn
	for range 2 * len(open) {
		if conn := <-conns; conn != nil {
			others = append(others, conn)
		}
	}
	assert.GreaterOrEqual(s, len(others), 8, "one caller does not use up another's sessions")
	assert.LessOrEqual(s, len(others), len(open), "a computer lets in no more at once than one after another")
	for _, conn := range others {
		require.NoError(s, conn.Close())
	}
	require.NoError(s, open[0].Close())
	s.eventually("room for a session", func() bool {
		conn, err := s.dial(s.Agent, computerapi.PathControl, wire.MaxControl)
		if err == nil {
			_ = conn.Close()
		}
		return err == nil
	})
}

// until asks until it is refused for a limit, and answers how often it was not.
func (c *session) until(most int, ask func() *computerv1alpha1.ControlRequest) int {
	c.Helper()
	for n := 0; ; n++ {
		if refused := c.ask(ask()).GetRefusal(); refused != nil {
			require.Equal(c, reasonLimit.String(), refused.GetReason().String())
			return n
		}
		require.Less(c, n, most, "a computer bounds what a client can make it keep")
	}
}

func checkLeaseLimit(s *suite) {
	c, first := s.runs(s.Agent, agent)
	more := func() *computerv1alpha1.ControlRequest { return acquire(computerapi.CapabilityProcess, agent, 0) }
	assert.GreaterOrEqual(s, 1+c.until(unbounded, more), 16)
	c.release(first)
	c.must(more())
}

func checkProcessLimit(s *suite) {
	c, lease := s.runs(s.Agent, agent)
	first := c.start(lease, script.Wait(), withLease).GetProcess()
	more := func() *computerv1alpha1.ControlRequest { return c.starting(lease, script.Wait(), withLease) }
	assert.GreaterOrEqual(s, 1+c.until(unbounded, more), 64)
	// One caller takes no room from another, and agents together none from a person.
	o, others := s.runs(s.OtherAgent, agent)
	assert.GreaterOrEqual(s, o.until(unbounded, func() *computerv1alpha1.ControlRequest { return o.starting(others, script.Wait(), withLease) }), 64)
	p, persons := s.runs(s.Person, person)
	p.start(persons, script.Wait(), withLease)
	c.must(signalling(lease, first, 9))
	c.exit(first)
	c.must(more())
}

func checkRolesProcesses(s *suite) {
	scripts, lease := s.runs(s.Person, agent)
	assert.GreaterOrEqual(s, scripts.until(unbounded, func() *computerv1alpha1.ControlRequest {
		return scripts.starting(lease, script.Wait(), withLease)
	}), 64)
	p, own := s.runs(s.Person, person)
	p.start(own, script.Wait(), withLease)
}

func checkPoolLimit(s *suite) {
	most := s.capability(computerapi.CapabilityMonitor).GetMonitor().GetMaxReaders()
	first := s.open(s.Agent)
	first.openMedia()
	kept := first.acquire(computerapi.CapabilityMonitor, agent, watching).GetLease()
	for range 3 {
		// Four pools for one reader each are the least a caller may have.
		first.acquire(computerapi.CapabilityMonitor, agent, watching)
	}

	// A session may have 16 leases and a caller 8 sessions, so neither bound is met before the pools'.
	full := false
	for range 7 {
		c := s.open(s.Agent)
		for range 16 {
			refused := c.ask(acquire(computerapi.CapabilityMonitor, agent, watching, readers(most))).GetRefusal()
			if refused != nil {
				require.Equal(s, reasonLimit.String(), refused.GetReason().String())
				full = true
				break
			}
		}
		if full {
			// What is left is less than one more pool.
			c.until(16, func() *computerv1alpha1.ControlRequest {
				return acquire(computerapi.CapabilityMonitor, agent, watching)
			})
			break
		}
	}
	require.True(s, full, "a computer bounds the memory of its pools")
	s.open(s.OtherAgent).acquire(computerapi.CapabilityMonitor, agent, watching)
	// A person's own scripts used up their share.
	s.open(s.Person).until(64, func() *computerv1alpha1.ControlRequest {
		return acquire(computerapi.CapabilityMonitor, agent, watching)
	})
	s.openAt(s.Person, asPerson).acquire(computerapi.CapabilityMonitor, person, watching)
	if most < 4 {
		return
	}
	old := first.pool(0).GetPool()
	first.refused(reasonLimit, &computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_SetReaders{SetReaders: &computerv1alpha1.SetReaders{Lease: kept, Readers: most}}})
	first.renew()
	first.mu.Lock()
	defer first.mu.Unlock()
	for _, m := range first.media.messages {
		assert.NotEqual(s, old, m.GetPoolClosed().GetPool(), "SetReaders that is refused keeps the pool")
	}
}

// next opens a session once the one it opened before is over, with its pools: one session alone controls
// the monitor.
func (s *suite) next(cred Credential, path string, role computerv1alpha1.Role) *session {
	s.Helper()
	c := s.openAt(cred, path)
	s.eventually("the session before to end", func() bool {
		refused := c.ask(acquire(computerapi.CapabilityMonitor, role, controlling)).GetRefusal()
		if refused != nil {
			require.Equal(s, reasonHeld.String(), refused.GetReason().String())
		}
		return refused == nil
	})
	return c
}

// checkClosedPools has pools closed that a client may still hold, in one session after another.
func checkClosedPools(s *suite) {
	more := func() *computerv1alpha1.ControlRequest {
		return acquire(computerapi.CapabilityMonitor, agent, watching)
	}
	for n := range 64 {
		c := s.next(s.Agent, computerapi.PathControl, agent)
		var refused *computerv1alpha1.Refusal
		for opened := range 64 {
			got := c.ask(more())
			if refused = got.GetRefusal(); refused != nil {
				if opened == 0 {
					require.Positive(s, n, "a session may have a pool")
					s.open(s.OtherAgent).must(more())
					return
				}
				break
			}
			c.release(got.GetAcquired().GetLease())
		}
		require.Equal(s, reasonLimit.String(), refused.GetReason().String(), "a pool that closed counts while its session goes on")
		require.NoError(s, c.conn.Close())
	}
	require.Fail(s, "sessions that end let a caller open pools without a bound")
}

func checkExpiredPools(s *suite) {
	c := s.open(s.Agent)
	var leases []string
	for {
		got := c.ask(acquire(computerapi.CapabilityMonitor, agent, watching, ttl(time.Second)))
		if got.GetRefusal() != nil {
			require.Equal(s, reasonLimit.String(), got.GetRefusal().GetReason().String())
			break
		}
		leases = append(leases, got.GetAcquired().GetLease())
		require.Less(s, len(leases), 64, "a computer bounds the memory of its pools")
	}
	for _, lease := range leases {
		c.event("the lease to end", 0, lost(lease))
	}
	c.refused(reasonLimit, acquire(computerapi.CapabilityMonitor, agent, watching))
}

func checkKeptPools(s *suite) {
	// A person's own scripts use up their share, and keep it.
	s.open(s.Person).until(64, func() *computerv1alpha1.ControlRequest {
		return acquire(computerapi.CapabilityMonitor, agent, watching)
	})
	for n := range 64 {
		p := s.next(s.Person, asPerson, person)
		refused := p.ask(acquire(computerapi.CapabilityMonitor, person, watching)).GetRefusal()
		require.NoError(s, p.conn.Close())
		if refused != nil {
			assert.Equal(s, reasonLimit.String(), refused.GetReason().String())
			assert.GreaterOrEqual(s, n, 8)
			return
		}
	}
	require.Fail(s, "the room that is kept gives new pools without a bound")
}

func checkRequestLimit(s *suite) {
	s.need(s.Delayed != nil, "Delayed")
	c := s.open(s.Agent)
	answers := s.Delayed(Right{Action: computerapi.ActionProcess})
	s.Cleanup(answers)
	waits := c.send(acquire(computerapi.CapabilityProcess, agent, 0))
	var asked []uint64
	for range unbounded {
		asked = append(asked, c.send(listing("none")))
	}
	assert.Equal(s, reasonLimit.String(), c.answer(asked[len(asked)-1]).GetRefusal().GetReason().String())
	c.halt(ofSession, 0)
	answers()
	assert.Nil(s, c.answer(waits).GetRefusal())
	for _, id := range asked[:31] {
		assert.Equal(s, reasonGone.String(), c.answer(id).GetRefusal().GetReason().String(), "32 requests may wait")
	}
}

func checkUnread(s *suite) {
	c, lease := s.runs(s.Agent, agent)
	for range 60 {
		r := c.starting(lease, script.Wait(), withLease)
		r.GetStartProcess().Key += strings.Repeat("k", 128-len(r.GetStartProcess().GetKey()))
		c.must(r)
	}
	conn, err := s.dial(s.Agent, computerapi.PathControl, wire.MaxControl)
	require.NoError(s, err)
	s.Cleanup(func() { _ = conn.Close() })
	ask := acquire(computerapi.CapabilityProcess, agent, 0)
	ask.Id = 1
	require.NoError(s, conn.Send(ask))
	mine := ""
	for mine == "" {
		m := &computerv1alpha1.ControlMessage{}
		_, err := conn.Receive(m)
		require.NoError(s, err)
		mine = m.GetAnswer().GetAcquired().GetLease()
	}
	// Its answers are read by nobody from here on, and are far more than sockets hold.
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		for id := uint64(2); ; id++ {
			if id%16 == 0 {
				// Faster than they are done, most would be refused, and refusals are small.
				time.Sleep(5 * time.Millisecond)
			}
			r := listing(mine)
			r.Id = id
			if conn.Send(r) != nil {
				return
			}
		}
	}()
	s.eventually("the connection to end", func() bool {
		select {
		case <-ended:
			return true
		default:
			return false
		}
	})
	c.renew()
}

func checkKeyLength(s *suite) {
	c := s.open(s.Agent)
	a := c.act(c.acquire(computerapi.CapabilityKeyboard, agent, controlling).GetLease(), typing("a"))
	a.Key = strings.Repeat("k", 129)
	c.refused(reasonInvalid, acting(a))
	a.Key = a.GetKey()[1:]
	c.done(a)
}
