// Package sealed seals a secret's value to a gateway key, and opens it, as ADR 0104 has it: HPKE
// in base mode (RFC 9180) with DHKEM(X25519, HKDF-SHA256), HKDF-SHA256 and ChaCha20-Poly1305, its
// info binding every field of the secret but the value.
package sealed

import (
	"crypto/ecdh"
	"crypto/hpke"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
)

// Algorithm names the HPKE suite a gateway key is used with, as the Machine API answers it.
const Algorithm = "hpke-x25519-hkdf-sha256-chacha20poly1305"

// Overhead is how many bytes a sealed value holds beyond its plaintext: the 32-byte encapsulated
// key and the 16-byte tag.
const Overhead = 32 + 16

var (
	kem  = hpke.DHKEM(ecdh.X25519())
	kdf  = hpke.HKDFSHA256()
	aead = hpke.ChaCha20Poly1305()
)

// KeyID is the ID of the X25519 public key pub, its 32 bytes: their SHA-256 in lowercase
// hexadecimal.
func KeyID(pub []byte) string {
	h := sha256.Sum256(pub)
	return hex.EncodeToString(h[:])
}

// IsKeyID reports whether id is a key ID's form: 64 lowercase hexadecimal digits.
func IsKeyID(id string) bool {
	if len(id) != 2*sha256.Size {
		return false
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// ParsePublicKey reads an X25519 public key from PEM as openssl pkey -pubout writes it, a PUBLIC
// KEY block of PKIX, and returns its 32 bytes.
func ParsePublicKey(b []byte) ([]byte, error) {
	block, _ := pem.Decode(b)
	if block == nil || block.Type != "PUBLIC KEY" {
		return nil, errors.New("holds no PEM block of type PUBLIC KEY")
	}
	k, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("is no PKIX public key: %w", err)
	}
	pub, ok := k.(*ecdh.PublicKey)
	if !ok || pub.Curve() != ecdh.X25519() {
		return nil, errors.New("is not an X25519 public key")
	}
	return pub.Bytes(), nil
}

// ParsePrivateKey reads an X25519 private key from PEM as openssl genpkey -algorithm X25519
// writes it, a PRIVATE KEY block of PKCS #8.
func ParsePrivateKey(b []byte) (*ecdh.PrivateKey, error) {
	block, _ := pem.Decode(b)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, errors.New("holds no PEM block of type PRIVATE KEY")
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("is no PKCS #8 private key")
	}
	priv, ok := k.(*ecdh.PrivateKey)
	if !ok || priv.Curve() != ecdh.X25519() {
		return nil, errors.New("is not an X25519 private key")
	}
	return priv, nil
}

// Seal seals plaintext to the X25519 public key pub, its 32 bytes, under info, and returns the
// encapsulated key followed by the ciphertext, in standard base64.
func Seal(pub, info, plaintext []byte) (string, error) {
	pk, err := kem.NewPublicKey(pub)
	if err != nil {
		return "", fmt.Errorf("the public key: %w", err)
	}
	out, err := hpke.Seal(pk, kdf, aead, info, plaintext)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(out), nil
}

// ErrNotOpened is the failure of Open to open a sealed value: one sealed to another key, under
// another info, or changed since.
var ErrNotOpened = errors.New("the sealed value does not open with the gateway key and the secret's fields")

// Open opens sealed, as Seal returns it, with priv under info. A value that does not open is
// ErrNotOpened, whatever HPKE found wrong, so no failure says more about the value.
func Open(priv *ecdh.PrivateKey, info []byte, sealed string) ([]byte, error) {
	b, err := decode(sealed)
	if err != nil || len(b) < Overhead {
		return nil, ErrNotOpened
	}
	k, err := hpke.NewDHKEMPrivateKey(priv)
	if err != nil {
		return nil, ErrNotOpened
	}
	plain, err := hpke.Open(k, kdf, aead, info, b)
	if err != nil {
		return nil, ErrNotOpened
	}
	return plain, nil
}

// decode decodes sealed as standard base64 in its one canonical form: padded, with no newline,
// which Go's decoder would otherwise skip, so that the same seal has one spelling only.
func decode(sealed string) ([]byte, error) {
	if strings.ContainsAny(sealed, "\r\n") {
		return nil, errors.New("a newline")
	}
	return base64.StdEncoding.Strict().DecodeString(sealed)
}

// CheckForm refuses sealed when it is not standard base64 of a sealed plaintext of 1 to max bytes.
// It says nothing of whether the value opens, which only the private key can.
func CheckForm(sealed string, max int) error {
	b, err := decode(sealed)
	switch {
	case err != nil:
		return errors.New("is not standard base64")
	case len(b) <= Overhead:
		return fmt.Errorf("is shorter than a sealed value of one byte, %d bytes", Overhead+1)
	case len(b) > Overhead+max:
		return fmt.Errorf("seals more than %d bytes", max)
	}
	return nil
}
