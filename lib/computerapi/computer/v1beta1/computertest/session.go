package computertest

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1beta1 "github.com/garamsh/mica/lib/computerapi/computer/v1beta1"
	"github.com/garamsh/mica/lib/computerapi/computer/v1beta1/internal/script"
	"github.com/garamsh/mica/lib/computerapi/dpop"
	keyboardv1beta1 "github.com/garamsh/mica/lib/computerapi/keyboard/v1beta1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

func sessionScenarios() []Scenario {
	return []Scenario{
		{Name: "Describe", Part: PartSession, Covers: []string{"CC-1", "CC-7"}, run: checkDescribe},
		{Name: "DescribeDoesNotWake", Part: PartSession, Covers: []string{"CC-8"}, run: checkDescribeAsleep},
		{Name: "Upgrade", Part: PartSession, Covers: []string{"CC-3"}, run: checkUpgrade},
		{Name: "UnknownToken", Part: PartSession, Covers: []string{"CC-3"}, Policy: true, run: checkUnknownToken},
		{Name: "UnsupportedCapability", Part: PartSession, Covers: []string{"CC-7"}, run: checkUnsupported},
		{Name: "UnknownFields", Part: PartSession, Covers: []string{"CC-2"}, Needs: needsKeyboard, run: checkUnknownFields},
		{Name: "Bounds", Part: PartSession, Covers: []string{"CC-4"}, run: checkBounds},
		{Name: "BoundToken", Part: PartSession, Covers: []string{"CC-5"}, Policy: true, run: checkBoundToken},
		{Name: "BoundTokenElsewhere", Part: PartSession, Covers: []string{"CC-5"}, Binding: wire.BindingWebSocket, Policy: true, run: checkBoundTokenElsewhere},
		{Name: "Origin", Part: PartSession, Covers: []string{"CC-43"}, run: checkOrigin},
		{Name: "MediaConnection", Part: PartSession, Covers: []string{"CC-6"}, Needs: needsKeyboard, run: checkMediaConnection},
		{Name: "Roles", Part: PartSession, Covers: []string{"CC-9"}, Needs: needsKeyboard, run: checkRoles},
		{Name: "RightRevoked", Part: PartSession, Covers: []string{"CC-10"}, Needs: needsPointer, Policy: true, run: checkRevoked},
		{Name: "RoleRevoked", Part: PartSession, Covers: []string{"CC-10"}, Needs: needsKeyboard, run: checkRoleRevoked},
		{Name: "RefusalBesideNoAnswer", Part: PartSession, Covers: []string{"CC-10", "CC-44"}, Needs: needsPointer, Policy: true, run: checkRefusalFirst},
		{Name: "RightOfEachRequest", Part: PartSession, Covers: []string{"CC-9"}, Needs: needsProcess, Policy: true, run: checkRights},
		{Name: "PolicyDown", Part: PartSession, Covers: []string{"CC-10"}, Needs: needsKeyboard, Policy: true, run: checkPolicyDown},
		{Name: "RenewalNamesTheCaller", Part: PartSession, Covers: []string{"CC-10"}, Needs: needsKeyboard, Policy: true, run: checkRenewalCaller},
		{Name: "SessionNotRenewed", Part: PartSession, Covers: []string{"CC-44"}, run: checkNotRenewed},
		{Name: "SessionRightRevoked", Part: PartSession, Covers: []string{"CC-44"}, run: checkSessionRevoked},
		{Name: "NamedRoleRevoked", Part: PartSession, Covers: []string{"CC-44"}, run: checkNamedRevoked},
		{Name: "CredentialExpired", Part: PartSession, Covers: []string{"CC-45"}, Needs: needsKeyboard, Policy: true, run: checkCredentialExpired},
		{Name: "CredentialExpiredOnMedia", Part: PartSession, Covers: []string{"CC-45"}, Needs: needsProcess, Policy: true, run: checkMediaExpired},
		{Name: "OneRole", Part: PartSession, Covers: []string{"CC-46"}, Needs: needsKeyboard, run: checkOneRole},
		{Name: "RoleAtTheUpgrade", Part: PartSession, Covers: []string{"CC-46"}, Needs: needsKeyboard, run: checkNamedRole},
		{Name: "LeaseOfTheOtherRole", Part: PartSession, Covers: []string{"CC-12"}, Needs: needsKeyboard, run: checkOtherLease},
		{Name: "SessionEnd", Part: PartSession, Covers: []string{"CC-11"}, Needs: needsKeyboard, run: checkSessionEnd},
		{Name: "LeaseExpiry", Part: PartSession, Covers: []string{"CC-12"}, Needs: needsKeyboard, run: checkLeaseExpiry},
		{Name: "LeaseRelease", Part: PartSession, Covers: []string{"CC-12"}, Needs: needsKeyboard, run: checkLeaseRelease},
	}
}

var capabilityName = regexp.MustCompile(`^[a-z][a-z-]*/v[1-9][0-9]*((alpha|beta)[1-9][0-9]*)?$`)

func checkDescribe(s *suite) {
	d := s.describe(s.Agent)
	assert.NotEmpty(s, d.GetId())
	assert.Equal(s, computerv1beta1.Power_POWER_RUNNING.String(), d.GetState().GetPower().String())
	assert.NotZero(s, d.GetState().GetGeneration())
	seen := map[string]bool{}
	for _, c := range d.GetCapabilities() {
		assert.Regexp(s, capabilityName, c.GetName())
		assert.False(s, seen[c.GetName()], "%s is named twice", c.GetName())
		seen[c.GetName()] = true
		switch c.GetName() {
		case computerapi.CapabilityProcess:
			assert.NotZero(s, c.GetProcess().GetKeptOutputBytes())
		case computerapi.CapabilityMonitor:
			assert.NotZero(s, c.GetMonitor().GetSize().GetWidth())
			assert.NotEmpty(s, c.GetMonitor().GetFormats())
		case computerapi.CapabilityPointer:
			assert.Contains(s, c.GetPointer().GetButtons(), uint32(leftButton))
		case computerapi.CapabilityKeyboard:
			assert.NotZero(s, c.GetKeyboard().GetMaxTextBytes())
		case computerapi.CapabilitySpeaker:
			assert.NotEmpty(s, c.GetSpeaker().GetFormats())
		case computerapi.CapabilityMicrophone:
			assert.NotEmpty(s, c.GetMicrophone().GetFormats())
			assert.NotZero(s, c.GetMicrophone().GetMaxAhead())
		case computerapi.CapabilityElements:
			assert.NotZero(s, c.GetElements().GetMaxNodes())
		}
	}
	assert.Equal(s, d.GetId(), s.describe(s.Person).GetId(), "the identifier is the computer's")
	s.need(s.Outsider != (Credential{}), "Outsider")
	s.problem(s.Outsider, http.MethodGet, computerapi.PathDescribe, "", http.StatusForbidden, "forbidden")
}

func checkUnknownToken(s *suite) {
	unknown := Credential{Token: "not-a-token"}
	s.problem(unknown, http.MethodGet, computerapi.PathDescribe, "", http.StatusUnauthorized, "unauthenticated")
	s.upgradeRefused(unknown, http.StatusUnauthorized)
}

func checkDescribeAsleep(s *suite) {
	s.power("pause", "Paused")
	for range 2 {
		assert.Equal(s, computerv1beta1.Power_POWER_ASLEEP.String(), s.describe(s.Agent).GetState().GetPower().String())
	}
	s.power("wake", "Running")
}

func (s *suite) upgradeRefused(cred Credential, status int) {
	s.Helper()
	_, err := s.dial(cred, computerapi.PathControl, wire.MaxControl)
	s.isRefusal(err, status, "")
}

// isRefusal checks that an upgrade was refused with status, and with the problem if one is named.
func (s *suite) isRefusal(err error, status int, problem string) {
	s.Helper()
	refused, ok := errors.AsType[*wire.RefusedError](err)
	require.True(s, ok, "the upgrade gave %v", err)
	assert.Equal(s, status, refused.Status)
	assert.Contains(s, string(refused.Problem), problem)
}

func checkOrigin(s *suite) {
	own, err := url.Parse(s.Endpoint.URL)
	require.NoError(s, err)
	for _, origin := range []string{"https://page.example", own.Scheme + "://" + own.Host, "null"} {
		for path, limit := range map[string]int{computerapi.PathControl: wire.MaxControl, computerapi.PathMedia: wire.MaxMedia} {
			header := s.header(s.Agent, path)
			header.Set("Origin", origin)
			conn, err := s.at(s.Agent).Dial(s.Context(), path, header, limit)
			if err == nil {
				_ = conn.Close()
			}
			s.isRefusal(err, http.StatusForbidden, "/"+computerapi.ProblemOrigin)
		}
	}
}

func checkNotRenewed(s *suite) {
	c := s.open(s.Agent)
	ttl := c.welcome.GetSessionTtl().AsDuration()
	require.Positive(s, ttl)
	require.LessOrEqual(s, ttl, time.Minute)
	for range 3 {
		s.sleep(ttl / 2)
		c.renew()
	}
	require.False(s, c.isOver(), "a session that is renewed goes on, with no lease too")
	s.sleep(ttl)
	c.toldWhy(computerv1beta1.SessionEndReason_SESSION_END_REASON_NOT_RENEWED)
}

func checkSessionRevoked(s *suite) {
	s.need(s.Revoke != nil, "Revoke")
	c := s.open(s.Agent)
	c.renew()
	defer s.Revoke(Right{Action: computerapi.ActionDescribe})()
	c.send(c.renewal())
	c.toldWhy(computerv1beta1.SessionEndReason_SESSION_END_REASON_FORBIDDEN)
}

func checkNamedRevoked(s *suite) {
	s.need(s.Revoke != nil, "Revoke")
	c := s.openAt(s.Agent, computerapi.PathControl+"?"+computerapi.QueryRole+"="+computerapi.RoleAgent)
	c.renew()
	defer s.Revoke(Right{Action: computerapi.ActionRoleAssume, Role: agent})()
	c.send(c.renewal())
	c.toldWhy(computerv1beta1.SessionEndReason_SESSION_END_REASON_FORBIDDEN)
}

// toldWhy waits for the end of the session, whose last message has to say why.
func (c *session) toldWhy(want computerv1beta1.SessionEndReason) {
	c.Helper()
	c.eventually("the session to end", c.isOver)
	c.mu.Lock()
	defer c.mu.Unlock()
	require.NotEmpty(c, c.events, "nothing said why the session ended")
	require.Equal(c, want.String(), c.events[len(c.events)-1].GetSessionEnded().GetReason().String())
}

const asPerson = computerapi.PathControl + "?" + computerapi.QueryRole + "=" + computerapi.RolePerson

func checkNamedRole(s *suite) {
	_, err := s.dial(s.Agent, asPerson, wire.MaxControl)
	s.isRefusal(err, http.StatusForbidden, "")
	c := s.openAt(s.Person, asPerson)
	c.refused(computerv1beta1.RefusalReason_REFUSAL_REASON_INVALID, acquire(computerapi.CapabilityKeyboard, agent, controlling))
	c.acquire(computerapi.CapabilityKeyboard, person, controlling)
	c.renew()
}

// holdsBoth presses the second key and sees that the first is held still.
func (c *session) holdsBoth(lease string) {
	c.Helper()
	from := c.mark()
	c.done(c.act(lease, pressingKey(keyB)))
	c.event("both keys to be held", from, func(e *computerv1beta1.ControlEvent) bool {
		held := e.GetKeyboard().GetHeld()
		return slices.Contains(held, keyA) && slices.Contains(held, keyB)
	})
}

func checkOtherLease(s *suite) {
	// Each holds the first key, sees the other's lease end, and still holds it with the second.
	c, p := s.open(s.Agent), s.open(s.Person)
	agents := c.acquire(computerapi.CapabilityKeyboard, agent, controlling).GetLease()
	c.done(c.act(agents, pressing()))
	p.release(p.acquire(computerapi.CapabilityKeyboard, person, controlling).GetLease())
	c.holdsBoth(agents)

	persons := p.acquire(computerapi.CapabilityKeyboard, person, controlling).GetLease()
	p.done(p.act(persons, pressing()))
	c.release(agents)
	p.holdsBoth(persons)
}

func checkCredentialExpired(s *suite) {
	const expired = computerv1beta1.RefusalReason_REFUSAL_REASON_CREDENTIAL_EXPIRED
	s.need(s.Expire != nil, "Expire")
	c := s.open(s.Agent)
	lease := c.acquire(computerapi.CapabilityKeyboard, agent, controlling).GetLease()
	fresh := s.Expire()
	c.refused(expired, acting(c.act(lease, typing("a"))))
	c.refused(expired, acquire(computerapi.CapabilityKeyboard, agent, controlling))
	c.refused(expired, halting(computerv1beta1.Scope_SCOPE_COMPUTER, agent))
	c.refused(computerv1beta1.RefusalReason_REFUSAL_REASON_FORBIDDEN, c.renewal())
	// What ends something is still done.
	c.halt(computerv1beta1.Scope_SCOPE_SESSION, 0)
	c.refused(computerv1beta1.RefusalReason_REFUSAL_REASON_GONE, cancelling("none"))
	c.release(lease)
	c.refused(expired, resuming(computerv1beta1.Scope_SCOPE_SESSION, 0))
	c.cred = fresh()
	c.renew()
	c.resume(computerv1beta1.Scope_SCOPE_SESSION, 0)
	c.done(c.act(c.acquire(computerapi.CapabilityKeyboard, agent, controlling).GetLease(), typing("a")))
}

func checkMediaExpired(s *suite) {
	expired := computerv1beta1.RefusalReason_REFUSAL_REASON_CREDENTIAL_EXPIRED.String()
	s.need(s.Expire != nil, "Expire")
	c, lease := s.runs(s.Agent, agent)
	id := c.start(lease, script.Copy(), withLease).GetProcess()
	fresh := s.Expire()
	c.read(70, lease, id, 0)
	assert.Equal(s, expired, c.refusal(70).GetReason().String())
	c.input(71, lease, id, 0, []byte("no"), false)
	assert.Equal(s, expired, c.refusal(71).GetReason().String())
	c.cred = fresh()
	c.renew()
	c.input(72, lease, id, 0, []byte("yes"), false)
	c.printed(lease, id, 0, "yes")
}

func checkOneRole(s *suite) {
	const invalid = computerv1beta1.RefusalReason_REFUSAL_REASON_INVALID
	c := s.open(s.Person)
	c.acquire(computerapi.CapabilityKeyboard, agent, controlling)
	c.refused(invalid, acquire(computerapi.CapabilityKeyboard, person, controlling))
	c.refused(invalid, halting(computerv1beta1.Scope_SCOPE_COMPUTER, person))
	c.refused(invalid, resuming(computerv1beta1.Scope_SCOPE_COMPUTER, person))
	s.open(s.Person).acquire(computerapi.CapabilityKeyboard, person, controlling)
}

func checkUpgrade(s *suite) {
	c := s.open(s.Agent)
	assert.NotEmpty(s, c.welcome.GetSession())
	assert.NotEmpty(s, c.welcome.GetMediaToken())
	assert.NotZero(s, c.welcome.GetEpoch())
	assert.NotZero(s, c.welcome.GetNowNs())
	assert.NotZero(s, c.welcome.GetState().GetGeneration())
	s.need(s.Outsider != (Credential{}), "Outsider")
	s.upgradeRefused(s.Outsider, http.StatusForbidden)
	// A request that asks for no upgrade gets none.
	status, _, _ := s.request(s.Agent, http.MethodGet, computerapi.PathControl, nil)
	assert.GreaterOrEqual(s, status, 400)
	assert.Less(s, status, 500)
}

func checkUnsupported(s *suite) {
	c := s.open(s.Agent)
	has := s.capabilities()
	for _, name := range []string{
		computerapi.CapabilityMonitor, computerapi.CapabilityPointer, computerapi.CapabilityKeyboard,
		computerapi.CapabilitySpeaker, computerapi.CapabilityMicrophone, computerapi.CapabilityElements,
		"keyboard/v99", "teleporter/v1",
	} {
		if !slices.Contains(has, name) {
			c.refused(computerv1beta1.RefusalReason_REFUSAL_REASON_UNSUPPORTED, acquire(name, agent, controlling))
		}
	}
}

// unknown is a field no message of the contract has.
func unknown() []byte {
	return protowire.AppendVarint(protowire.AppendTag(nil, 1999, protowire.VarintType), 1)
}

func checkUnknownFields(s *suite) {
	const reason = computerv1beta1.RefusalReason_REFUSAL_REASON_UNKNOWN_FIELD
	c := s.open(s.Agent)
	r := acquire(computerapi.CapabilityKeyboard, agent, controlling)
	r.GetAcquire().ProtoReflect().SetUnknown(unknown())
	c.refused(reason, r)
	lease := c.acquire(computerapi.CapabilityKeyboard, agent, controlling).GetLease()

	deep := c.act(lease, typing("a"))
	deep.GetKeyboard().GetType().ProtoReflect().SetUnknown(unknown())
	c.refused(reason, acting(deep))
	// Nothing was done, so its key is still free.
	plain := c.act(lease, typing("a"))
	plain.Key = deep.GetKey()
	assert.False(s, c.must(acting(plain)).GetAccepted().GetRepeated())
	c.ended(plain.GetKey(), computerv1beta1.Outcome_OUTCOME_DONE)

	top := &computerv1beta1.ControlRequest{}
	top.ProtoReflect().SetUnknown(unknown())
	c.refused(reason, top)
}

func checkBounds(s *suite) {
	// But for its length it would be refused as the one at the end is.
	ask := acquire(strings.Repeat("a", wire.MaxControl), agent, controlling)
	ask.Id = 1
	long, err := proto.Marshal(ask)
	require.NoError(s, err)
	for what, data := range map[string][]byte{"a message above the bound": long, "bytes that are no message": {0xff, 0xff}} {
		c := s.open(s.Agent)
		// The computer may end the connection before it took all of it.
		_ = c.conn.SendBytes(data)
		c.eventually("the connection to end after "+what, c.isOver)
	}
	// A message at the bound is only an answer like any other.
	c := s.open(s.Agent)
	c.refused(computerv1beta1.RefusalReason_REFUSAL_REASON_UNSUPPORTED, acquire(strings.Repeat("a", wire.MaxControl-1000), agent, controlling))

	// A message repeated reads as the one message, so only its length tells these from an opening.
	one, err := proto.Marshal(&computerv1beta1.MediaRequest{Id: 1, Request: &computerv1beta1.MediaRequest_OpenMedia{
		OpenMedia: &computerv1beta1.OpenMedia{Session: c.welcome.GetSession(), MediaToken: c.welcome.GetMediaToken()},
	}})
	require.NoError(s, err)
	within := wire.MaxMediaOpening / len(one)
	for times, opens := range map[int]bool{within: true, within + 1: false} {
		conn, err := s.dial(s.Agent, computerapi.PathMedia, wire.MaxMedia)
		require.NoError(s, err)
		s.Cleanup(func() { _ = conn.Close() })
		// The computer may end the connection before it took all of it.
		_ = conn.SendBytes(bytes.Repeat(one, times))
		answer := &computerv1beta1.MediaMessage{}
		received := make(chan error, 1)
		go func() {
			_, err := conn.Receive(answer)
			received <- err
		}()
		select {
		case err := <-received:
			if opens {
				require.NoError(s, err)
				require.NotNil(s, answer.GetMediaOpened())
			} else {
				require.Error(s, err, "a first message above its bound was answered: %v", answer)
			}
		case <-time.After(s.wait()):
			require.FailNow(s, "no answer and no end", "a first message of %d bytes", times*len(one))
		}
	}
}

func checkBoundToken(s *suite) {
	s.need(s.Bound.Key != nil, "Bound")
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(s, err)
	for _, wrong := range []Credential{{Token: s.Bound.Token}, {Token: s.Bound.Token, Key: key}} {
		s.upgradeRefused(wrong, http.StatusUnauthorized)
		s.problem(wrong, http.MethodGet, computerapi.PathDescribe, "", http.StatusUnauthorized, "unauthenticated")
	}
	s.describe(s.Bound)
	get := func(header http.Header) int {
		req, err := http.NewRequestWithContext(s.Context(), http.MethodGet, s.Endpoint.Path(computerapi.PathDescribe), nil)
		require.NoError(s, err)
		req.Header = header.Clone()
		return s.send(s.Endpoint, req).StatusCode
	}
	bearer := s.header(s.Bound, computerapi.PathDescribe)
	bearer.Set("Authorization", "Bearer "+s.Bound.Token)
	assert.Equal(s, http.StatusUnauthorized, get(bearer), "a bound token is no bearer token")
	header := s.header(s.Bound, computerapi.PathDescribe)
	for _, status := range []int{http.StatusOK, http.StatusUnauthorized} {
		assert.Equal(s, status, get(header), "a proof is taken once")
	}

	const forbidden = computerv1beta1.RefusalReason_REFUSAL_REASON_FORBIDDEN
	s.need(s.PolicyDown != nil, "PolicyDown")
	c := s.open(s.Bound)
	first := c.renewal()
	c.renew()
	// The proof answers a challenge that is over.
	c.refused(forbidden, first)
	missing := c.renewal()
	missing.GetRenew().Proof = ""
	c.refused(forbidden, missing)
	another := c.renewal()
	another.GetRenew().Proof = c.proof(Credential{Token: s.Bound.Token, Key: key}, http.MethodGet, computerapi.PathControl, c.nonce)
	c.refused(forbidden, another)
	// A renewal that got no decision leaves the challenge, and still used its proof up.
	used := c.renewal()
	restore := s.PolicyDown()
	c.refused(computerv1beta1.RefusalReason_REFUSAL_REASON_POLICY_UNAVAILABLE, used)
	restore()
	c.refused(forbidden, used)
	c.renew()
}

func checkBoundTokenElsewhere(s *suite) {
	s.need(s.Bound.Key != nil, "Bound")
	at, err := url.Parse(s.Endpoint.Path(computerapi.PathDescribe))
	require.NoError(s, err)
	for host, status := range map[string]int{at.Host: http.StatusOK, "another.example": http.StatusUnauthorized} {
		at.Host = host
		proof, err := dpop.Sign(s.Bound.Key, dpop.Request{Method: http.MethodGet, URL: at.String(), Token: s.Bound.Token})
		require.NoError(s, err)
		req, err := http.NewRequestWithContext(s.Context(), http.MethodGet, s.Endpoint.Path(computerapi.PathDescribe), nil)
		require.NoError(s, err)
		req.Host, req.Header = host, http.Header{"Authorization": {"DPoP " + s.Bound.Token}, "Dpop": {proof}}
		assert.Equal(s, status, s.send(s.Endpoint, req).StatusCode, "a call and its proof that name the host %s", host)
	}
}

func checkMediaConnection(s *suite) {
	c := s.open(s.Agent)
	lease := c.acquire(computerapi.CapabilityKeyboard, agent, controlling).GetLease()
	assert.Nil(s, c.dialMedia(s.Agent, c.welcome.GetSession(), "wrong"), "a wrong secret opens nothing")
	assert.Nil(s, c.dialMedia(s.Agent, "no-such-session", c.welcome.GetMediaToken()))
	assert.Nil(s, c.dialMedia(s.Person, c.welcome.GetSession(), c.welcome.GetMediaToken()), "another caller opens nothing")
	first := c.openMedia()
	second := c.openMedia()
	over := func(m *media) func() bool {
		return func() bool {
			c.mu.Lock()
			defer c.mu.Unlock()
			return m.over
		}
	}
	c.eventually("the first media connection to end", over(first))
	require.False(s, over(second)())
	require.NoError(s, second.conn.Close())
	c.done(c.act(lease, typing("a")))
}

func checkRoles(s *suite) {
	const forbidden = computerv1beta1.RefusalReason_REFUSAL_REASON_FORBIDDEN
	c := s.open(s.Agent)
	c.refused(forbidden, acquire(computerapi.CapabilityKeyboard, person, controlling))
	c.refused(forbidden, halting(computerv1beta1.Scope_SCOPE_COMPUTER, person))
	c.refused(computerv1beta1.RefusalReason_REFUSAL_REASON_INVALID, acquire(computerapi.CapabilityKeyboard, 0, controlling))
	c.acquire(computerapi.CapabilityKeyboard, agent, controlling)
	s.open(s.Person).acquire(computerapi.CapabilityKeyboard, person, controlling)
}

func lost(lease string) func(*computerv1beta1.ControlEvent) bool {
	return func(e *computerv1beta1.ControlEvent) bool { return e.GetLeaseLost().GetLease() == lease }
}

func checkRevoked(s *suite) {
	s.need(s.Revoke != nil, "Revoke")
	c := s.open(s.Agent)
	pointer := c.acquire(computerapi.CapabilityPointer, agent, controlling).GetLease()
	kept := c.acquire(computerapi.CapabilityMonitor, agent, watching).GetLease()
	assert.ElementsMatch(s, []string{pointer, kept}, c.renew().GetLeases())
	defer s.Revoke(controlsPointer)()
	assert.Equal(s, []string{kept}, c.renew().GetLeases())
	c.lostToThePolicy(pointer)
	c.refused(computerv1beta1.RefusalReason_REFUSAL_REASON_FORBIDDEN, acquire(computerapi.CapabilityPointer, agent, controlling))
}

var controlsPointer = Right{Action: computerapi.ActionDeviceControl, Device: "pointer"}

// lostToThePolicy waits for the end of a lease the policy refused.
func (c *session) lostToThePolicy(lease string) {
	c.Helper()
	e := c.event("the lease to be lost", 0, lost(lease))
	assert.Equal(c, computerv1beta1.LeaseLostReason_LEASE_LOST_REASON_FORBIDDEN.String(), e.GetLeaseLost().GetReason().String())
}

func checkRoleRevoked(s *suite) {
	s.need(s.Revoke != nil, "Revoke")
	c := s.open(s.Agent)
	lease := c.acquire(computerapi.CapabilityKeyboard, agent, controlling).GetLease()
	defer s.Revoke(Right{Action: computerapi.ActionRoleAssume, Role: agent})()
	assert.Empty(s, c.renew().GetLeases(), "the role is asked for again, and not only the device")
	c.lostToThePolicy(lease)
}

func checkRefusalFirst(s *suite) {
	s.need(s.Revoke != nil, "Revoke")
	s.need(s.Undecided != nil, "Undecided")
	const unavailable = computerv1beta1.RefusalReason_REFUSAL_REASON_POLICY_UNAVAILABLE
	c := s.open(s.Agent)
	pointer := c.acquire(computerapi.CapabilityPointer, agent, controlling).GetLease()
	kept := c.acquire(computerapi.CapabilityMonitor, agent, watching).GetLease()
	answers := s.Undecided(Right{Action: computerapi.ActionDeviceWatch, Device: "monitor"})
	restore := s.Revoke(controlsPointer)
	c.refused(unavailable, c.renewal())
	c.lostToThePolicy(pointer)
	restore()
	answers()
	assert.Equal(s, []string{kept}, c.renew().GetLeases(), "what got no answer keeps its time")

	defer s.Undecided(Right{Action: computerapi.ActionDeviceWatch, Device: "monitor"})()
	defer s.Revoke(Right{Action: computerapi.ActionDescribe})()
	c.send(c.renewal())
	c.toldWhy(computerv1beta1.SessionEndReason_SESSION_END_REASON_FORBIDDEN)
}

func checkRights(s *suite) {
	s.need(s.Revoke != nil, "Revoke")
	const forbidden = computerv1beta1.RefusalReason_REFUSAL_REASON_FORBIDDEN
	c := s.open(s.Agent)
	restore := s.Revoke(Right{Action: computerapi.ActionProcess})
	c.refused(forbidden, acquire(computerapi.CapabilityProcess, agent, 0))
	restore()
	restore = s.Revoke(Right{Action: computerapi.ActionHalt})
	c.refused(forbidden, halting(ofComputer, agent))
	assert.Zero(s, s.describe(s.Agent).GetState().GetHaltedBy())
	c.halt(ofSession, 0)
	c.resume(ofSession, 0)
	restore()
	c.halt(ofComputer, agent)
	restore = s.Revoke(Right{Action: computerapi.ActionResume})
	c.refused(forbidden, resuming(ofComputer, agent))
	assert.Equal(s, agent.String(), s.describe(s.Agent).GetState().GetHaltedBy().String())
	restore()
	c.resume(ofComputer, agent)
}

func checkPolicyDown(s *suite) {
	s.need(s.PolicyDown != nil, "PolicyDown")
	c := s.open(s.Agent)
	lease := c.acquire(computerapi.CapabilityKeyboard, agent, controlling).GetLease()
	restore := s.PolicyDown()
	c.refused(computerv1beta1.RefusalReason_REFUSAL_REASON_POLICY_UNAVAILABLE, c.renewal())
	c.done(c.act(lease, typing("a")))
	restore()
	assert.Equal(s, []string{lease}, c.renew().GetLeases(), "the client may ask again")
}

func checkRenewalCaller(s *suite) {
	c := s.open(s.Agent)
	c.acquire(computerapi.CapabilityKeyboard, agent, controlling)
	r := c.renewal()
	r.GetRenew().Token = s.OtherAgent.Token
	c.refused(computerv1beta1.RefusalReason_REFUSAL_REASON_FORBIDDEN, r)
	c.renew()
}

// held is the keys a session was last told are down.
func (c *session) held(from int) []uint32 {
	return c.event("the keyboard's state", from, func(e *computerv1beta1.ControlEvent) bool { return e.GetKeyboard() != nil }).GetKeyboard().GetHeld()
}

func checkSessionEnd(s *suite) {
	c := s.open(s.Agent)
	lease := c.acquire(computerapi.CapabilityKeyboard, agent, controlling).GetLease()
	c.done(c.act(lease, pressing()))
	other := s.open(s.OtherAgent)
	require.NoError(s, c.conn.Close())
	other.neutral(computerapi.CapabilityKeyboard, 0)
	// The device is free long before the lease would have ended by itself.
	var id uint64
	s.eventually("the device to be free", func() bool {
		id = other.send(acquire(computerapi.CapabilityKeyboard, agent, controlling))
		return other.answer(id).GetRefusal() == nil
	})
	assert.Empty(s, other.held(0))
}

func checkLeaseExpiry(s *suite) {
	c := s.open(s.Agent)
	got := c.acquire(computerapi.CapabilityKeyboard, agent, controlling, ttl(time.Second))
	assert.Equal(s, time.Second, got.GetTtl().AsDuration())
	c.done(c.act(got.GetLease(), pressing()))
	for range 3 {
		s.sleep(got.GetTtl().AsDuration() / 2)
		c.renew()
	}
	from := c.mark()
	e, _ := c.saw(0, lost(got.GetLease()))
	require.Nil(s, e, "a lease that is renewed goes on")
	e = c.event("the lease to end", 0, lost(got.GetLease()))
	assert.Equal(s, computerv1beta1.LeaseLostReason_LEASE_LOST_REASON_EXPIRED.String(), e.GetLeaseLost().GetReason().String())
	c.neutral(computerapi.CapabilityKeyboard, from)
	c.refused(computerv1beta1.RefusalReason_REFUSAL_REASON_GONE, acting(c.act(got.GetLease(), typing("a"))))
	from = c.mark()
	again := c.acquire(computerapi.CapabilityKeyboard, agent, controlling, ttl(time.Hour))
	assert.Equal(s, time.Minute, again.GetTtl().AsDuration(), "a ttl outside the range is given as the nearest end of it")
	assert.Empty(s, c.held(from), "no key is held after its lease")
}

func checkLeaseRelease(s *suite) {
	c := s.open(s.Agent)
	lease := c.acquire(computerapi.CapabilityKeyboard, agent, controlling).GetLease()
	c.done(c.act(lease, pressing()))
	c.event("the key to be held", 0, func(e *computerv1beta1.ControlEvent) bool {
		return slices.Contains(e.GetKeyboard().GetHeld(), keyA)
	})
	from := c.mark()
	c.release(lease)
	assert.True(s, c.neutral(computerapi.CapabilityKeyboard, from).GetConfirmed())
	from = c.mark()
	lease = c.acquire(computerapi.CapabilityKeyboard, agent, controlling).GetLease()
	assert.Empty(s, c.held(from), "no key is held after its lease")
	c.done(c.act(lease, pressing()))
	c.done(c.act(lease, &keyboardv1beta1.Action{Action: &keyboardv1beta1.Action_Release{Release: &keyboardv1beta1.Release{Code: keyA}}}))
}
