package trust

import (
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/verify"
	"github.com/sigstore/sigstore/pkg/cryptoutils"
	"github.com/sigstore/sigstore/pkg/signature"

	"github.com/garamsh/mica/lib/workspaceapi"
)

// publicGoodRoot is the public-good Sigstore trusted root, as the TUF client of sigstore-go v1.3.0
// served it on 2026-11-21; a TrustPolicy's trustedRoot replaces it.
//
//go:embed sigstore_trusted_root.json
var publicGoodRoot []byte

// cosignTrust checks a Sigstore bundle against the trusted keys, each alone, and the trusted
// keyless identities.
type cosignTrust struct {
	keys []*verify.Verifier
	// keyless is nil when no identity is trusted.
	keyless    *verify.Verifier
	identities []verify.CertificateIdentity
	// parse reads a bundle; a test replaces it.
	parse func(raw []byte) (verify.SignedEntity, error)
}

func newCosignTrust(spec workspaceapi.CosignTrust) (cosignTrust, error) {
	t := cosignTrust{parse: parseBundle}
	for i, p := range spec.PublicKeys {
		v, err := keyVerifier([]byte(p))
		if err != nil {
			return cosignTrust{}, fmt.Errorf("public key %d: %w", i, err)
		}
		t.keys = append(t.keys, v)
	}
	if len(spec.Identities) == 0 {
		return t, nil
	}
	for i, id := range spec.Identities {
		ci, err := verify.NewShortCertificateIdentity(id.Issuer, id.IssuerRegExp, id.Subject, id.SubjectRegExp)
		if err != nil {
			return cosignTrust{}, fmt.Errorf("identity %d: %w", i, err)
		}
		t.identities = append(t.identities, ci)
	}
	rootJSON := publicGoodRoot
	if spec.TrustedRoot != "" {
		rootJSON = []byte(spec.TrustedRoot)
	}
	tm, err := root.NewTrustedRootFromJSON(rootJSON)
	if err != nil {
		return cosignTrust{}, fmt.Errorf("trusted root: %w", err)
	}
	t.keyless, err = newKeylessVerifier(tm)
	return t, err
}

// newKeylessVerifier checks a Fulcio certificate's chain at the time a transparency log or a
// timestamp authority observed, and the certificate's own transparency log timestamp.
func newKeylessVerifier(tm root.TrustedMaterial) (*verify.Verifier, error) {
	v, err := verify.NewVerifier(tm, verify.WithTransparencyLog(1), verify.WithObserverTimestamps(1),
		verify.WithSignedCertificateTimestamps(1))
	if err != nil {
		return nil, fmt.Errorf("trusted root: %w", err)
	}
	return v, nil
}

// keyVerifier checks a bundle signed with the PEM public key p. A key has no validity window, so a
// bundle needs no timestamp.
func keyVerifier(p []byte) (*verify.Verifier, error) {
	pub, err := cryptoutils.UnmarshalPEMToPublicKey(p)
	if err != nil {
		return nil, err
	}
	sv, err := signature.LoadDefaultVerifier(pub)
	if err != nil {
		return nil, err
	}
	key := root.NewExpiringKey(sv, time.Time{}, time.Time{})
	tm := root.NewTrustedPublicKeyMaterial(func(string) (root.TimeConstrainedVerifier, error) { return key, nil })
	return verify.NewVerifier(tm, verify.WithNoObserverTimestamps())
}

func parseBundle(raw []byte) (verify.SignedEntity, error) {
	var b bundle.Bundle
	if err := b.UnmarshalJSON(raw); err != nil {
		return nil, err
	}
	return &b, nil
}

// verify names the trusted signer of the bundle raw over subject, or says why there is none.
func (t cosignTrust) verify(subject Digest, raw []byte) (string, error) {
	if len(t.keys) == 0 && t.keyless == nil {
		return "", errNoSigner
	}
	e, err := t.parse(raw)
	if err != nil {
		return "", fmt.Errorf("unreadable bundle: %w", err)
	}
	artifact := verify.WithArtifactDigest("sha256", subject.sum)
	vc, err := e.VerificationContent()
	if err != nil {
		return "", fmt.Errorf("unreadable bundle: %w", err)
	}
	if vc.Certificate() == nil {
		return t.verifyKey(e, artifact)
	}
	if t.keyless == nil {
		return "", errors.New("signed with a certificate, and the TrustPolicy trusts no keyless identity")
	}
	opts := []verify.PolicyOption{}
	for _, id := range t.identities {
		opts = append(opts, verify.WithCertificateIdentity(id))
	}
	res, err := t.keyless.Verify(e, verify.NewPolicy(artifact, opts...))
	if err != nil {
		return "", err
	}
	c := res.Signature.Certificate
	return fmt.Sprintf("cosign keyless %s %s", c.Issuer, c.SubjectAlternativeName), nil
}

func (t cosignTrust) verifyKey(e verify.SignedEntity, artifact verify.ArtifactPolicyOption) (string, error) {
	if len(t.keys) == 0 {
		return "", errors.New("signed with a key, and the TrustPolicy trusts no cosign key")
	}
	var errs []error
	for i, v := range t.keys {
		_, err := v.Verify(e, verify.NewPolicy(artifact, verify.WithKey()))
		if err == nil {
			return fmt.Sprintf("cosign public key %d", i), nil
		}
		errs = append(errs, fmt.Errorf("public key %d: %w", i, err))
	}
	return "", errors.Join(errs...)
}
