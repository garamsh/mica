// Package dpop makes and checks the DPoP proofs (RFC 9449) the Computer contract asks of a token
// bound to a key, for the fake computer and the conformance suite. It knows ES256 alone and keeps no
// record of the proofs it saw.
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
	"math/big"
	"strings"
	"time"
)

// leeway is how far a proof's time may be from the checker's.
const leeway = time.Minute

var b64 = base64.RawURLEncoding

type key struct {
	Crv string `json:"crv"`
	Kty string `json:"kty"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

type header struct {
	Typ string `json:"typ"`
	Alg string `json:"alg"`
	JWK key    `json:"jwk"`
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

// Sign answers a proof by priv for a request of method to url with token; nonce is empty where none
// was given.
func Sign(priv *ecdsa.PrivateKey, method, url, token, nonce string) (string, error) {
	k, err := keyOf(&priv.PublicKey)
	if err != nil {
		return "", err
	}
	h, err := json.Marshal(header{Typ: "dpop+jwt", Alg: "ES256", JWK: k})
	if err != nil {
		return "", err
	}
	c, err := json.Marshal(claims{JTI: rand.Text(), HTM: method, HTU: url, IAT: time.Now().Unix(), ATH: tokenHash(token), Nonce: nonce})
	if err != nil {
		return "", err
	}
	signed := b64.EncodeToString(h) + "." + b64.EncodeToString(c)
	sum := sha256.Sum256([]byte(signed))
	r, s, err := ecdsa.Sign(rand.Reader, priv, sum[:])
	if err != nil {
		return "", fmt.Errorf("sign the proof: %w", err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signed + "." + b64.EncodeToString(sig), nil
}

// Verify checks that proof is one for a request of method to url with token and nonce, by the key of
// thumbprint.
func Verify(proof, thumbprint, method, url, token, nonce string) error {
	parts := strings.Split(proof, ".")
	if len(parts) != 3 {
		return errors.New("the proof is no compact JWS")
	}
	var h header
	var c claims
	for i, into := range []any{&h, &c} {
		data, err := b64.DecodeString(parts[i])
		if err != nil {
			return fmt.Errorf("decode the proof: %w", err)
		}
		if err := json.Unmarshal(data, into); err != nil {
			return fmt.Errorf("decode the proof: %w", err)
		}
	}
	if h.Typ != "dpop+jwt" || h.Alg != "ES256" || h.JWK.Kty != "EC" || h.JWK.Crv != "P-256" {
		return errors.New("the proof is no dpop+jwt signed with ES256")
	}
	got, err := h.JWK.thumbprint()
	if err != nil {
		return err
	}
	if got != thumbprint {
		return errors.New("the proof is by another key than the token's")
	}
	x, xerr := b64.DecodeString(h.JWK.X)
	y, yerr := b64.DecodeString(h.JWK.Y)
	if xerr != nil || yerr != nil || len(x) != 32 || len(y) != 32 {
		return errors.New("the proof's key is no P-256 point")
	}
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append(append([]byte{4}, x...), y...))
	if err != nil {
		return fmt.Errorf("the proof's key: %w", err)
	}
	sig, err := b64.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		return errors.New("the proof's signature is not 64 bytes")
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(pub, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		return errors.New("the proof's signature does not verify")
	}
	switch age := time.Since(time.Unix(c.IAT, 0)); {
	case c.JTI == "":
		return errors.New("the proof has no jti")
	case c.HTM != method || c.HTU != url:
		return errors.New("the proof is for another request")
	case c.ATH != tokenHash(token):
		return errors.New("the proof is for another token")
	case c.Nonce != nonce:
		return errors.New("the proof carries another nonce")
	case age > leeway || age < -leeway:
		return errors.New("the proof is not of now")
	}
	return nil
}
