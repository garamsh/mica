package dpop

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newKey(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	thumbprint, err := Thumbprint(&priv.PublicKey)
	require.NoError(t, err)
	return priv, thumbprint
}

func sign(t *testing.T, priv *ecdsa.PrivateKey, r Request) string {
	t.Helper()
	proof, err := Sign(priv, r)
	require.NoError(t, err)
	return proof
}

var request = Request{Method: "GET", URL: "https://node:7443/c/session", Token: "token", Nonce: "n1"}

func TestVerify(t *testing.T) {
	priv, thumbprint := newKey(t)
	_, another := newKey(t)
	proof := sign(t, priv, request)

	// A refused proof is not a used one.
	v := NewFirstVerifier()
	assert.Error(t, v.Verify(proof, another, request), "another key")
	for what, change := range map[string]func(*Request){
		"another method": func(r *Request) { r.Method = "POST" },
		"another path":   func(r *Request) { r.URL += "/x" },
		"another host":   func(r *Request) { r.URL = "https://other:7443/c/session" },
		"another port":   func(r *Request) { r.URL = "https://node/c/session" },
		"another scheme": func(r *Request) { r.URL = "http://node:7443/c/session" },
		"another token":  func(r *Request) { r.Token = "token2" },
		"another nonce":  func(r *Request) { r.Nonce = "n2" },
		"no nonce":       func(r *Request) { r.Nonce = "" },
	} {
		r := request
		change(&r)
		assert.Error(t, v.Verify(proof, thumbprint, r), what)
	}
	last := "A"
	if proof[len(proof)-2:len(proof)-1] == last {
		last = "B"
	}
	assert.Error(t, v.Verify(proof[:len(proof)-2]+last+proof[len(proof)-1:], thumbprint, request), "another signature")
	assert.Error(t, v.Verify("", thumbprint, request), "no proof")
	assert.Error(t, v.Verify("..", thumbprint, request), "an empty proof")
	require.NoError(t, v.Verify(proof, thumbprint, request))
}

func TestVerify_TakesAProofOnce(t *testing.T) {
	priv, thumbprint := newKey(t)
	v := NewFirstVerifier()
	first := sign(t, priv, request)
	require.NoError(t, v.Verify(first, thumbprint, request))
	assert.Error(t, v.Verify(first, thumbprint, request), "a used proof")
	assert.NoError(t, v.Verify(sign(t, priv, request), thumbprint, request), "a new proof for the same request")
}

func TestVerify_ByTheClock(t *testing.T) {
	priv, thumbprint := newKey(t)
	start := time.Now().Truncate(time.Second)
	at := func(since, now time.Duration) error {
		clock := start.Add(since)
		v := newVerifier(func() time.Time { return clock })
		clock = start.Add(now)
		return v.Verify(sign(t, priv, request), thumbprint, request)
	}
	assert.NoError(t, at(-time.Hour, 0))
	assert.NoError(t, at(-time.Hour, 50*time.Second))
	assert.NoError(t, at(-time.Hour, -3*time.Second), "a proof whose maker's clock is a little ahead")
	assert.Error(t, at(-time.Hour, 70*time.Second), "an old proof")
	assert.Error(t, at(-time.Hour, -7*time.Second), "a proof of later")
	assert.NoError(t, at(-7*time.Second, 0), "a proof no earlier program could have taken")
	assert.Error(t, at(0, 0), "a proof made in the second the program started")
}

// Whatever an earlier Verifier took, up to the moment the next one was made, that one refuses.
func TestVerify_TakesAProofOnceOverARestart(t *testing.T) {
	priv, thumbprint := newKey(t)
	made := time.Now()
	for ahead := -leeway; ahead <= early+time.Second; ahead += 500 * time.Millisecond {
		proof := sign(t, priv, request)
		clock := made.Add(-ahead)
		now := func() time.Time { return clock }
		before := newVerifier(now)
		before.after = time.Time{}
		if before.Verify(proof, thumbprint, request) != nil {
			continue
		}
		after := newVerifier(now)
		for range 80 {
			require.Error(t, after.Verify(proof, thumbprint, request), "%s ahead, %s after the start", ahead, clock.Sub(made.Add(-ahead)))
			clock = clock.Add(time.Second)
		}
	}
}

func TestVerify_RemembersAProofForAsLongAsItHolds(t *testing.T) {
	priv, thumbprint := newKey(t)
	// Its maker's clock is ahead.
	clock := time.Now().Add(-3 * time.Second)
	v := newVerifier(func() time.Time { return clock })
	v.after = time.Time{}
	proof := sign(t, priv, request)
	require.NoError(t, v.Verify(proof, thumbprint, request))
	for range 11 {
		clock = clock.Add(5 * time.Second)
		require.ErrorContains(t, v.Verify(proof, thumbprint, request), "used before")
	}
	clock = clock.Add(2 * leeway)
	assert.ErrorContains(t, v.Verify(proof, thumbprint, request), "not of now")
	v.sweep(clock)
	assert.Empty(t, v.used, "what cannot be taken again is forgotten")
}

// Another call may forget old proofs between the check of one and the look at those that were used.
func TestVerify_ReadsTheClockAgainWithTheUsedProofs(t *testing.T) {
	priv, thumbprint := newKey(t)
	clock, reads := time.Now(), 0
	v := newVerifier(func() time.Time {
		if reads++; reads == 5 {
			clock = clock.Add(2 * leeway)
		}
		return clock
	})
	v.after = time.Time{}
	proof := sign(t, priv, request)
	require.NoError(t, v.Verify(proof, thumbprint, request))
	reads = 3
	assert.ErrorContains(t, v.Verify(proof, thumbprint, request), "not of now")
}

func TestVerify_BoundsWhatAKeyMakesItRemember(t *testing.T) {
	priv, thumbprint := newKey(t)
	other, another := newKey(t)
	v := NewFirstVerifier()
	v.used[thumbprint] = map[[sha256.Size]byte]time.Time{}
	for range proofsPerKey {
		v.used[thumbprint][sha256.Sum256([]byte(rand.Text()))] = time.Now().Add(time.Minute)
	}
	assert.Error(t, v.Verify(sign(t, priv, request), thumbprint, request))
	assert.NoError(t, v.Verify(sign(t, other, request), another, request), "another key has its own room")
}

func TestVerify_RefusesAHeaderItDoesNotUnderstand(t *testing.T) {
	priv, thumbprint := newKey(t)
	k, err := keyOf(&priv.PublicKey)
	require.NoError(t, err)
	for what, h := range map[string]header{
		"no DPoP proof":  {Typ: "JWT", Alg: "ES256", JWK: k},
		"no signature":   {Typ: "dpop+jwt", Alg: "none", JWK: k},
		"a critical one": {Typ: "dpop+jwt", Alg: "ES256", JWK: k, Crit: json.RawMessage(`["b64"]`)},
	} {
		proof, err := signAs(priv, h, request)
		require.NoError(t, err)
		assert.ErrorContains(t, NewFirstVerifier().Verify(proof, thumbprint, request), "no dpop+jwt", what)
	}
	private := k
	private.D = json.RawMessage(`"AA"`)
	proof, err := signAs(priv, header{Typ: "dpop+jwt", Alg: "ES256", JWK: private}, request)
	require.NoError(t, err)
	require.ErrorContains(t, NewFirstVerifier().Verify(proof, thumbprint, request), "private key")
	proof, err = signAs(priv, header{Typ: "dpop+jwt", Alg: "ES256", JWK: k}, request)
	require.NoError(t, err)
	assert.NoError(t, NewFirstVerifier().Verify(proof, thumbprint, request))
}

func TestSameURL(t *testing.T) {
	const at = "https://node.example/v1/a%2Fb"
	for _, same := range []string{at, "https://node.example:443/v1/a%2Fb", "HTTPS://Node.Example/v1/a%2Fb", at + "?role=person", at + "#x"} {
		assert.True(t, sameURL(at, same), same)
	}
	for _, other := range []string{"", "/v1/a%2Fb", "https://node.example/v1/a/b", "https://node.example/v1/a%2Fb/", "https://node.example:7443/v1/a%2Fb", "https://me@node.example/v1/a%2Fb"} {
		assert.False(t, sameURL(at, other), other)
	}
}

func TestRequestOf(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/a%2Fb/exec?container=ws", nil)
	r.Host = "node:7443"
	assert.Equal(t, Request{Method: "POST", URL: "http://node:7443/v1/a%2Fb/exec"}, RequestOf(r))
	r.TLS = &tls.ConnectionState{}
	r.URL.Path = "/exec"
	assert.Equal(t, "https://node:7443/v1/a%2Fb/exec", RequestOf(r).URL, "the path that was sent")
	assert.Equal(t, "https://node/v1/exec", RequestOf(httptest.NewRequest(http.MethodGet, "https://node/v1/exec", nil)).URL, "a target that names its host")
}
