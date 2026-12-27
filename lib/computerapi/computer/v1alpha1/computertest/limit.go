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
		{Name: "PoolLimit", Part: PartSession, Covers: []string{"CC-42"}, Needs: needsMonitor, Binding: wire.BindingUnix, run: checkPoolLimit},
		{Name: "PoolsThatClosed", Part: PartSession, Covers: []string{"CC-42"}, Needs: needsMonitor, Binding: wire.BindingUnix, run: checkClosedPools},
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
	other, err := s.dial(s.OtherAgent, computerapi.PathControl, wire.MaxControl)
	require.NoError(s, err, "one caller does not use up another's sessions")
	require.NoError(s, other.Close())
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
	c.must(signalling(lease, first, 9))
	c.exit(first)
	c.must(more())
}

func checkPoolLimit(s *suite) {
	most := s.capability(computerapi.CapabilityMonitor).GetMonitor().GetMaxReaders()
	first := s.open(s.Agent)
	first.openMedia()
	kept := first.acquire(computerapi.CapabilityMonitor, agent, watching).GetLease()
	first.acquire(computerapi.CapabilityMonitor, agent, watching)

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

// checkClosedPools has pools closed that a client may still hold, in one session after another.
func checkClosedPools(s *suite) {
	more := func() *computerv1alpha1.ControlRequest {
		return acquire(computerapi.CapabilityMonitor, agent, watching)
	}
	for range 64 {
		c := s.open(s.Agent)
		var refused *computerv1alpha1.Refusal
		for range 64 {
			got := c.ask(more())
			if refused = got.GetRefusal(); refused != nil {
				break
			}
			c.release(got.GetAcquired().GetLease())
		}
		require.Equal(s, reasonLimit.String(), refused.GetReason().String(), "a pool that closed counts while its session goes on")
		require.NoError(s, c.conn.Close())
		// The pools of the session stop counting once the computer saw it end.
		s.sleep(200 * time.Millisecond)
		next := s.open(s.Agent)
		if next.ask(more()).GetRefusal() != nil {
			s.open(s.OtherAgent).must(more())
			return
		}
		require.NoError(s, next.conn.Close())
	}
	require.Fail(s, "sessions that end let a caller open pools without a bound")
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
		for id := uint64(2); id < 4100; id++ {
			if id >= 4000 {
				// All was sent; the end of the connection may be seen a little later.
				time.Sleep(10 * time.Millisecond)
			}
			r := listing(mine)
			r.Id = id
			if conn.Send(r) != nil {
				return
			}
		}
		assert.Fail(s, "the connection of a client that does not read goes on")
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
