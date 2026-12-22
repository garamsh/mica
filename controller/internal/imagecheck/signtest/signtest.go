// Package signtest makes the cosign signatures mica-controller's tests verify: a key made for the
// test alone, and Sigstore bundles it signs, as cosign attaches them to an image.
package signtest

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/sign"
	"github.com/stretchr/testify/require"
)

// Key is a cosign signing key that lives as long as its test.
type Key struct {
	keypair *sign.EphemeralKeypair
	// PEM is the public key, as a TrustPolicy's cosign.publicKeys holds it.
	PEM string
}

// NewKey makes a key.
func NewKey(t *testing.T) Key {
	t.Helper()
	kp, err := sign.NewEphemeralKeypair(nil)
	require.NoError(t, err)
	p, err := kp.GetPublicKeyPem()
	require.NoError(t, err)
	return Key{keypair: kp, PEM: p}
}

// Bundle is a Sigstore bundle in JSON signing manifest, whose digest is the signature's subject.
func (k Key) Bundle(t *testing.T, manifest []byte) []byte {
	t.Helper()
	pb, err := sign.Bundle(&sign.PlainData{Data: manifest}, k.keypair, sign.BundleOptions{})
	require.NoError(t, err)
	b, err := bundle.NewBundle(pb)
	require.NoError(t, err)
	raw, err := b.MarshalJSON()
	require.NoError(t, err)
	return raw
}

// Digest is manifest's sha256 digest, "sha256:<hex>".
func Digest(manifest []byte) string {
	sum := sha256.Sum256(manifest)
	return "sha256:" + hex.EncodeToString(sum[:])
}
