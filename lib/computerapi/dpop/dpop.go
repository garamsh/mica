// Package dpop makes and checks the DPoP proofs (RFC 9449) that come with a token bound to a key, as
// the Computer contract has them. It knows ES256 alone.
package dpop

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// leeway is how long a proof holds after its time, and early how far its time may be ahead of the
	// checker's.
	leeway = time.Minute
	early  = 5 * time.Second
)

var b64 = base64.RawURLEncoding

type key struct {
	Crv string `json:"crv"`
	Kty string `json:"kty"`
	X   string `json:"x"`
	Y   string `json:"y"`
	// D is the private key, which no proof carries.
	D json.RawMessage `json:"d,omitempty"`
}

type header struct {
	Typ string `json:"typ"`
	Alg string `json:"alg"`
	JWK key    `json:"jwk"`
	// Crit names what a reader has to understand, and there is nothing it could name.
	Crit json.RawMessage `json:"crit,omitempty"`
}

type claims struct {
	JTI   string `json:"jti"`
	HTM   string `json:"htm"`
	HTU   string `json:"htu"`
	IAT   int64  `json:"iat"`
	ATH   string `json:"ath"`
	Nonce string `json:"nonce,omitempty"`
}

func keyOf(pub *ecdsa.PublicKey) (key, error) {
	raw, err := pub.Bytes()
	if err != nil {
		return key{}, fmt.Errorf("encode the key: %w", err)
	}
	return key{Crv: "P-256", Kty: "EC", X: b64.EncodeToString(raw[1:33]), Y: b64.EncodeToString(raw[33:])}, nil
}

// Thumbprint is the RFC 7638 thumbprint of pub, a token's cnf.jkt.
func Thumbprint(pub *ecdsa.PublicKey) (string, error) {
	k, err := keyOf(pub)
	if err != nil {
		return "", err
	}
	return k.thumbprint()
}

func (k key) thumbprint() (string, error) {
	// The members of key are in the order RFC 7638 asks for.
	data, err := json.Marshal(k)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return b64.EncodeToString(sum[:]), nil
}

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return b64.EncodeToString(sum[:])
}

// Sign answers a new proof by priv for r.
func Sign(priv *ecdsa.PrivateKey, r Request) (string, error) {
	k, err := keyOf(&priv.PublicKey)
	if err != nil {
		return "", err
	}
	return signAs(priv, header{Typ: "dpop+jwt", Alg: "ES256", JWK: k}, r)
}

func signAs(priv *ecdsa.PrivateKey, as header, r Request) (string, error) {
	h, err := json.Marshal(as)
	if err != nil {
		return "", err
	}
	c, err := json.Marshal(claims{JTI: rand.Text(), HTM: r.Method, HTU: r.URL, IAT: time.Now().Unix(), ATH: tokenHash(r.Token), Nonce: r.Nonce})
	if err != nil {
		return "", err
	}
	signed := b64.EncodeToString(h) + "." + b64.EncodeToString(c)
	sum := sha256.Sum256([]byte(signed))
	sr, ss, err := ecdsa.Sign(rand.Reader, priv, sum[:])
	if err != nil {
		return "", fmt.Errorf("sign the proof: %w", err)
	}
	sig := make([]byte, 64)
	sr.FillBytes(sig[:32])
	ss.FillBytes(sig[32:])
	return signed + "." + b64.EncodeToString(sig), nil
}

// Request is what a proof is for. Nonce is the challenge that was given for it, empty where none was.
type Request struct {
	Method, URL, Token, Nonce string
}

// Verifier checks proofs and takes each of them once. The zero value is not ready.
type Verifier struct {
	now func() time.Time
	// after is the latest time of a proof that an earlier Verifier may have taken.
	after time.Time

	mu sync.Mutex
	// used are the proofs taken of each key, by the digest of their jti, until they are too old to be
	// taken again.
	used  map[string]map[[sha256.Size]byte]time.Time
	swept time.Time
}

// proofsPerKey bounds the proofs of one key that are remembered at a time. A key that proves more
// often is refused until its earlier proofs are too old.
const proofsPerKey = 4096

// NewVerifier makes the Verifier of a program that may have run before. It refuses each proof that an
// earlier Verifier may have taken, which it does not know, so for the first seconds nearly all.
func NewVerifier() *Verifier { return newVerifier(time.Now) }

// NewFirstVerifier makes a Verifier that no other came before.
func NewFirstVerifier() *Verifier {
	v := newVerifier(time.Now)
	v.after = time.Time{}
	return v
}

func newVerifier(now func() time.Time) *Verifier {
	at := now()
	return &Verifier{now: now, after: at.Add(early), used: map[string]map[[sha256.Size]byte]time.Time{}, swept: at}
}

var errNotNow = errors.New("the proof is not of now")

// Verify checks that proof is one for r by the key of thumbprint, which was not used before.
func (v *Verifier) Verify(proof, thumbprint string, r Request) error {
	c, err := check(proof, thumbprint, r, v.now())
	if err != nil {
		return err
	}
	made := time.Unix(c.IAT, 0)
	if !made.After(v.after) {
		return errors.New("the proof may have been used before the program that checks it started")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	// The clock is read again: another call may have forgotten the proofs that were too old meanwhile.
	now := v.now()
	if now.After(made.Add(leeway)) {
		return errNotNow
	}
	if now.Sub(v.swept) >= leeway {
		v.sweep(now)
	}
	used := v.used[thumbprint]
	jti := sha256.Sum256([]byte(c.JTI))
	if _, ok := used[jti]; ok {
		return errors.New("the proof was used before")
	}
	if len(used) >= proofsPerKey {
		return errors.New("the key made too many proofs")
	}
	if used == nil {
		used = map[[sha256.Size]byte]time.Time{}
		v.used[thumbprint] = used
	}
	used[jti] = made.Add(leeway)
	return nil
}

// sweep forgets the proofs that are too old to be taken. It is called with mu.
func (v *Verifier) sweep(now time.Time) {
	v.swept = now
	for thumbprint, used := range v.used {
		maps.DeleteFunc(used, func(_ [sha256.Size]byte, until time.Time) bool { return now.After(until) })
		if len(used) == 0 {
			delete(v.used, thumbprint)
		}
	}
}

// check answers the claims of proof once they are of r, by the key of thumbprint and of now.
func check(proof, thumbprint string, r Request, now time.Time) (claims, error) {
	parts := strings.Split(proof, ".")
	if len(parts) != 3 {
		return claims{}, errors.New("the proof is no compact JWS")
	}
	var h header
	var c claims
	for i, into := range []any{&h, &c} {
		data, err := b64.DecodeString(parts[i])
		if err != nil {
			return claims{}, fmt.Errorf("decode the proof: %w", err)
		}
		if err := json.Unmarshal(data, into); err != nil {
			return claims{}, fmt.Errorf("decode the proof: %w", err)
		}
	}
	if h.Typ != "dpop+jwt" || h.Alg != "ES256" || h.JWK.Kty != "EC" || h.JWK.Crv != "P-256" || h.Crit != nil {
		return claims{}, errors.New("the proof is no dpop+jwt signed with ES256")
	}
	if h.JWK.D != nil {
		return claims{}, errors.New("the proof carries a private key")
	}
	got, err := h.JWK.thumbprint()
	if err != nil {
		return claims{}, err
	}
	if got != thumbprint {
		return claims{}, errors.New("the proof is by another key than the token's")
	}
	pub, err := h.JWK.public()
	if err != nil {
		return claims{}, err
	}
	sig, err := b64.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		return claims{}, errors.New("the proof's signature is not 64 bytes")
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(pub, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		return claims{}, errors.New("the proof's signature does not verify")
	}
	switch age := now.Sub(time.Unix(c.IAT, 0)); {
	case c.JTI == "":
		return claims{}, errors.New("the proof has no jti")
	case c.HTM != r.Method || !sameURL(c.HTU, r.URL):
		return claims{}, errors.New("the proof is for another request")
	case c.ATH != tokenHash(r.Token):
		return claims{}, errors.New("the proof is for another token")
	case c.Nonce != r.Nonce:
		return claims{}, errors.New("the proof carries another nonce")
	case age > leeway || age < -early:
		return claims{}, errNotNow
	}
	return c, nil
}

func (k key) public() (*ecdsa.PublicKey, error) {
	x, xerr := b64.DecodeString(k.X)
	y, yerr := b64.DecodeString(k.Y)
	if xerr != nil || yerr != nil || len(x) != 32 || len(y) != 32 {
		return nil, errors.New("the proof's key is no P-256 point")
	}
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), slices.Concat([]byte{4}, x, y))
	if err != nil {
		return nil, fmt.Errorf("the proof's key: %w", err)
	}
	return pub, nil
}

// sameURL answers whether two URLs name one place, whatever their query and fragment, the case of
// their host and a port that is the scheme's own (RFC 9449 section 4.3).
func sameURL(a, b string) bool {
	x, xok := place(a)
	y, yok := place(b)
	return xok && yok && x == y
}

type urlPlace struct{ scheme, host, port, path string }

func place(raw string) (urlPlace, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return urlPlace{}, false
	}
	p := urlPlace{scheme: strings.ToLower(u.Scheme), host: strings.ToLower(u.Hostname()), port: u.Port(), path: u.EscapedPath()}
	if p.port == map[string]string{"https": "443", "http": "80"}[p.scheme] {
		p.port = ""
	}
	if p.path == "" {
		p.path = "/"
	}
	return p, true
}

// RequestOf answers what a proof given with r is for, but for its token and its nonce. The host is the
// one r names.
func RequestOf(r *http.Request) Request {
	scheme, path := "http", ""
	if r.TLS != nil {
		scheme = "https"
	}
	// The path is the one that was sent, whatever a handler made of the request since.
	if target, err := url.ParseRequestURI(r.RequestURI); err == nil {
		path = target.EscapedPath()
	}
	return Request{Method: r.Method, URL: scheme + "://" + r.Host + path}
}
