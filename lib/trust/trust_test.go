package trust_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	"github.com/notaryproject/notation-core-go/signature"
	"github.com/notaryproject/notation-core-go/signature/jws"
	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/sign"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/trust"
	"github.com/garamsh/mica/lib/workspaceapi"
)

var now = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

// artifact is a manifest and its digest, the subject of a signature.
type artifact struct {
	manifest []byte
	digest   trust.Digest
}

func newArtifact(t *testing.T, manifest string) artifact {
	t.Helper()
	sum := sha256.Sum256([]byte(manifest))
	d, err := trust.ParseDigest("sha256:" + hexOf(sum[:]))
	require.NoError(t, err)
	return artifact{manifest: []byte(manifest), digest: d}
}

func hexOf(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, 2*len(b))
	for _, c := range b {
		out = append(out, digits[c>>4], digits[c&0xf])
	}
	return string(out)
}

// cosignKey is a cosign signing key and its PEM public key.
type cosignKey struct {
	keypair *sign.EphemeralKeypair
	pem     string
}

func newCosignKey(t *testing.T) cosignKey {
	t.Helper()
	kp, err := sign.NewEphemeralKeypair(nil)
	require.NoError(t, err)
	p, err := kp.GetPublicKeyPem()
	require.NoError(t, err)
	return cosignKey{keypair: kp, pem: p}
}

// bundleOver is a Sigstore bundle, as cosign attaches, signing the manifest with the key.
func (k cosignKey) bundleOver(t *testing.T, manifest []byte) trust.Signature {
	t.Helper()
	pb, err := sign.Bundle(&sign.PlainData{Data: manifest}, k.keypair, sign.BundleOptions{})
	require.NoError(t, err)
	b, err := bundle.NewBundle(pb)
	require.NoError(t, err)
	raw, err := b.MarshalJSON()
	require.NoError(t, err)
	return trust.Signature{MediaType: trust.MediaTypeSigstoreBundle, Content: raw}
}

// notationSigner is a root certificate and a code signing certificate it issued.
type notationSigner struct {
	root    *x509.Certificate
	rootPEM string
	chain   []*x509.Certificate
	key     *ecdsa.PrivateKey
}

func newNotationSigner(t *testing.T, cn string) notationSigner {
	t.Helper()
	rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	rootTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{Country: []string{"KR"}, Organization: []string{"Example"}, CommonName: "Example Root"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign}
	rootDER, err := x509.CreateCertificate(rand.Reader, rootTmpl, rootTmpl, &rootKey.PublicKey, rootKey)
	require.NoError(t, err)
	root, err := x509.ParseCertificate(rootDER)
	require.NoError(t, err)
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	leafTmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{Country: []string{"KR"}, Organization: []string{"Example"}, CommonName: cn},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, root, &leafKey.PublicKey, rootKey)
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(leafDER)
	require.NoError(t, err)
	return notationSigner{root: root, rootPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDER})),
		chain: []*x509.Certificate{leaf, root}, key: leafKey}
}

// envelopeOver is a Notation JWS signature over the descriptor of digest, expiring at expiry
// unless it is zero.
func (s notationSigner) envelopeOver(t *testing.T, digest trust.Digest, expiry time.Time) trust.Signature {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"targetArtifact": map[string]any{
		"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": digest.String(), "size": 10}})
	require.NoError(t, err)
	signer, err := signature.NewLocalSigner(s.chain, s.key)
	require.NoError(t, err)
	env, err := signature.NewEnvelope(jws.MediaTypeEnvelope)
	require.NoError(t, err)
	raw, err := env.Sign(&signature.SignRequest{
		Payload: signature.Payload{ContentType: "application/vnd.cncf.notary.payload.v1+json", Content: payload},
		Signer:  signer, SigningTime: now.Add(-time.Minute), Expiry: expiry,
		SigningScheme: signature.SigningSchemeX509, SigningAgent: "trust_test"})
	require.NoError(t, err)
	return trust.Signature{MediaType: trust.MediaTypeNotationJWS, Content: raw}
}

func newPolicy(t *testing.T, spec workspaceapi.TrustPolicySpec) trust.Policy {
	t.Helper()
	p, err := trust.NewPolicy(spec)
	require.NoError(t, err)
	return p
}

// signatureCase is one kind of signature an artifact may carry, made for a policy that trusts
// the trusted signer.
type signatureCase struct {
	name       string
	signatures func(t *testing.T, a artifact) []trust.Signature
	outcome    trust.Outcome
}

// matrix runs every signature case under a policy that requires a signature and one that does
// not: a Verified artifact is allowed either way, and any other only when none is required.
func matrix(t *testing.T, spec workspaceapi.TrustPolicySpec, cases []signatureCase) {
	t.Helper()
	a := newArtifact(t, `{"schemaVersion":2}`)
	for _, required := range []bool{false, true} {
		spec.RequireSignature = required
		p := newPolicy(t, spec)
		for _, c := range cases {
			name := c.name + "/required=" + map[bool]string{false: "off", true: "on"}[required]
			t.Run(name, func(t *testing.T) {
				v := p.Verify(a.digest, c.signatures(t, a), now)
				assert.Equal(t, c.outcome, v.Outcome, "reason: %v", v.Reason)
				assert.Equal(t, c.outcome == trust.Verified || !required, v.Allowed)
				if c.outcome == trust.Untrusted {
					assert.Error(t, v.Reason)
				}
			})
		}
	}
}

func TestVerify_CosignKey(t *testing.T) {
	trusted, other := newCosignKey(t), newCosignKey(t)
	matrix(t, workspaceapi.TrustPolicySpec{Cosign: workspaceapi.CosignTrust{PublicKeys: []string{trusted.pem}}}, []signatureCase{
		{"a trusted key signed the digest", func(t *testing.T, a artifact) []trust.Signature {
			return []trust.Signature{trusted.bundleOver(t, a.manifest)}
		}, trust.Verified},
		{"a trusted key signed another digest", func(t *testing.T, a artifact) []trust.Signature {
			return []trust.Signature{trusted.bundleOver(t, []byte("another manifest"))}
		}, trust.Untrusted},
		{"another key signed the digest", func(t *testing.T, a artifact) []trust.Signature {
			return []trust.Signature{other.bundleOver(t, a.manifest)}
		}, trust.Untrusted},
		{"a bad signature beside the trusted one", func(t *testing.T, a artifact) []trust.Signature {
			return []trust.Signature{other.bundleOver(t, a.manifest), trusted.bundleOver(t, a.manifest)}
		}, trust.Verified},
		{"no signature", func(*testing.T, artifact) []trust.Signature { return nil }, trust.Unsigned},
		{"only a blob of another media type", func(t *testing.T, a artifact) []trust.Signature {
			return []trust.Signature{{MediaType: "application/vnd.example.sbom+json", Content: []byte("{}")}}
		}, trust.Unsigned},
	})
}

func TestVerify_Notation(t *testing.T) {
	trusted, other := newNotationSigner(t, "Builder"), newNotationSigner(t, "Builder")
	matrix(t, workspaceapi.TrustPolicySpec{Notation: workspaceapi.NotationTrust{Certificates: []string{trusted.rootPEM},
		Identities: []string{"x509.subject: C=KR, O=Example, CN=Builder"}}}, []signatureCase{
		{"a trusted certificate signed the digest", func(t *testing.T, a artifact) []trust.Signature {
			return []trust.Signature{trusted.envelopeOver(t, a.digest, time.Time{})}
		}, trust.Verified},
		{"a trusted certificate signed another digest", func(t *testing.T, a artifact) []trust.Signature {
			return []trust.Signature{trusted.envelopeOver(t, newArtifact(t, "another").digest, time.Time{})}
		}, trust.Untrusted},
		{"a certificate of another root signed the digest", func(t *testing.T, a artifact) []trust.Signature {
			return []trust.Signature{other.envelopeOver(t, a.digest, time.Time{})}
		}, trust.Untrusted},
		{"a trusted certificate's signature expired", func(t *testing.T, a artifact) []trust.Signature {
			return []trust.Signature{trusted.envelopeOver(t, a.digest, now)}
		}, trust.Untrusted},
		{"a tampered envelope", func(t *testing.T, a artifact) []trust.Signature {
			s := trusted.envelopeOver(t, a.digest, time.Time{})
			s.Content[len(s.Content)/2] ^= 1
			return []trust.Signature{s}
		}, trust.Untrusted},
		{"no signature", func(*testing.T, artifact) []trust.Signature { return nil }, trust.Unsigned},
	})
}

func TestVerify_NotationRefusesASigningCertificateOutsideTheIdentities(t *testing.T) {
	s := newNotationSigner(t, "Someone Else")
	a := newArtifact(t, "manifest")
	trustedRoot := workspaceapi.NotationTrust{Certificates: []string{s.rootPEM}}
	named := trustedRoot
	named.Identities = []string{"x509.subject: C=KR, O=Example, CN=Builder"}
	anyone := trustedRoot
	anyone.Identities = []string{"*"}

	refused := newPolicy(t, workspaceapi.TrustPolicySpec{Notation: named}).Verify(a.digest, []trust.Signature{s.envelopeOver(t, a.digest, time.Time{})}, now)
	control := newPolicy(t, workspaceapi.TrustPolicySpec{Notation: anyone}).Verify(a.digest, []trust.Signature{s.envelopeOver(t, a.digest, time.Time{})}, now)

	assert.Equal(t, trust.Untrusted, refused.Outcome)
	assert.ErrorContains(t, refused.Reason, "holds no trusted identity")
	assert.Equal(t, trust.Verified, control.Outcome, "reason: %v", control.Reason)
}

func TestVerify_ASignatureOfAKindNoSignerIsTrustedForIsUntrusted(t *testing.T) {
	k := newCosignKey(t)
	a := newArtifact(t, "manifest")
	p := newPolicy(t, workspaceapi.TrustPolicySpec{})
	v := p.Verify(a.digest, []trust.Signature{k.bundleOver(t, a.manifest)}, now)
	assert.Equal(t, trust.Untrusted, v.Outcome)
	assert.True(t, v.Allowed)
}

func TestNewPolicy_RefusesWhatItCannotRead(t *testing.T) {
	tests := []struct {
		name string
		spec workspaceapi.TrustPolicySpec
	}{
		{"a public key that is not PEM", workspaceapi.TrustPolicySpec{Cosign: workspaceapi.CosignTrust{PublicKeys: []string{"not a key"}}}},
		{"an identity with neither issuer form", workspaceapi.TrustPolicySpec{Cosign: workspaceapi.CosignTrust{
			Identities: []workspaceapi.CosignIdentity{{Subject: "someone@example.com"}}}}},
		{"an identity's regular expression that does not compile", workspaceapi.TrustPolicySpec{Cosign: workspaceapi.CosignTrust{
			Identities: []workspaceapi.CosignIdentity{{Issuer: "https://issuer.example", SubjectRegExp: "("}}}}},
		{"a trusted root that is not one", workspaceapi.TrustPolicySpec{Cosign: workspaceapi.CosignTrust{TrustedRoot: "{}",
			Identities: []workspaceapi.CosignIdentity{{Issuer: "https://issuer.example", Subject: "someone@example.com"}}}}},
		{"a certificate that is not PEM", workspaceapi.TrustPolicySpec{Notation: workspaceapi.NotationTrust{
			Certificates: []string{"not a certificate"}, Identities: []string{"*"}}}},
		{"a Notation identity of another form", workspaceapi.TrustPolicySpec{Notation: workspaceapi.NotationTrust{
			Certificates: []string{newNotationSigner(t, "Builder").rootPEM}, Identities: []string{"CN=Builder"}}}},
		{"Notation identities without certificates", workspaceapi.TrustPolicySpec{Notation: workspaceapi.NotationTrust{
			Identities: []string{"*"}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := trust.NewPolicy(tt.spec)
			assert.Error(t, err)
		})
	}
	_, err := trust.NewPolicy(workspaceapi.TrustPolicySpec{Cosign: workspaceapi.CosignTrust{
		Identities: []workspaceapi.CosignIdentity{{Issuer: "https://issuer.example", Subject: "someone@example.com"}}}})
	assert.NoError(t, err, "control: an identity checked against the public-good root")
}

func TestParseDigest(t *testing.T) {
	valid := "sha256:" + hexOf(make([]byte, 32))
	d, err := trust.ParseDigest(valid)
	require.NoError(t, err)
	assert.Equal(t, valid, d.String())
	for _, s := range []string{"sha512:" + hexOf(make([]byte, 32)), "sha256:abc", "sha256:" + hexOf(make([]byte, 32))[:62] + "AA"} {
		_, err := trust.ParseDigest(s)
		assert.Error(t, err, s)
	}
}
