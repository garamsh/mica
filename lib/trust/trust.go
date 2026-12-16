// Package trust checks the cosign and Notation signatures of a plugin or an image against a
// cluster's TrustPolicy (ADR 0122 item 13, ADR 0149). It reaches no registry and no network: the
// caller fetches the signatures that refer to an artifact and hands them over with its digest.
package trust

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/garamsh/mvmd/lib/workspaceapi"
)

// Digest is an artifact's sha256 digest, the subject every signature has to sign.
type Digest struct {
	sum []byte
}

// ParseDigest reads "sha256:<64 hex digits>", the only algorithm accepted.
func ParseDigest(s string) (Digest, error) {
	hexSum, ok := strings.CutPrefix(s, "sha256:")
	if !ok {
		return Digest{}, fmt.Errorf("digest %q is not sha256", s)
	}
	sum, err := hex.DecodeString(hexSum)
	if err != nil || len(sum) != 32 || strings.ToLower(hexSum) != hexSum {
		return Digest{}, fmt.Errorf("digest %q is not 64 lowercase hex digits", s)
	}
	return Digest{sum: sum}, nil
}

// String is the digest as "sha256:<hex>".
func (d Digest) String() string { return "sha256:" + hex.EncodeToString(d.sum) }

// The media types of the signatures this package reads; any other is not a signature to it.
const (
	// MediaTypeSigstoreBundle is a cosign signature, a Sigstore bundle.
	MediaTypeSigstoreBundle = "application/vnd.dev.sigstore.bundle.v0.3+json"
	// MediaTypeNotationJWS is a Notation signature in a JWS envelope.
	MediaTypeNotationJWS = "application/jose+json"
	// MediaTypeNotationCOSE is a Notation signature in a COSE envelope.
	MediaTypeNotationCOSE = "application/cose"
)

// Signature is one signature blob that refers to the artifact, with the media type it came with.
type Signature struct {
	MediaType string
	Content   []byte
}

// Outcome is what the signatures of an artifact showed.
type Outcome int

const (
	// Unsigned is an artifact with no signature of a type this package reads.
	Unsigned Outcome = iota
	// Untrusted is an artifact whose signatures all failed: a trusted signer signed none of them
	// over this digest.
	Untrusted
	// Verified is an artifact a trusted signer signed.
	Verified
)

func (o Outcome) String() string {
	switch o {
	case Unsigned:
		return "Unsigned"
	case Untrusted:
		return "Untrusted"
	case Verified:
		return "Verified"
	default:
		return fmt.Sprintf("Outcome(%d)", int(o))
	}
}

// Verdict is the result of checking an artifact against a policy.
type Verdict struct {
	Outcome Outcome
	// Signer names the trusted signer of a Verified artifact.
	Signer string
	// Reason says why each signature failed, for an Untrusted artifact. It holds no key material.
	Reason error
	// Allowed is false only when the policy requires a signature and the artifact is not Verified.
	Allowed bool
}

// Policy is a TrustPolicy's spec, parsed. Its zero value trusts nothing and requires nothing, the
// policy of a cluster with no TrustPolicy.
type Policy struct {
	required bool
	cosign   cosignTrust
	notation notationTrust
}

// NewPolicy parses a TrustPolicy's spec, refusing a key, certificate, root, identity or regular
// expression it cannot read.
func NewPolicy(spec workspaceapi.TrustPolicySpec) (Policy, error) {
	c, err := newCosignTrust(spec.Cosign)
	if err != nil {
		return Policy{}, fmt.Errorf("cosign: %w", err)
	}
	n, err := newNotationTrust(spec.Notation)
	if err != nil {
		return Policy{}, fmt.Errorf("notation: %w", err)
	}
	return Policy{required: spec.RequireSignature, cosign: c, notation: n}, nil
}

// Verify checks the signatures that refer to subject, at the time now. One signature a trusted
// signer made over subject verifies it; signatures of other media types are skipped.
func (p Policy) Verify(subject Digest, signatures []Signature, now time.Time) Verdict {
	var reasons []error
	for i, s := range signatures {
		var signer string
		var err error
		switch s.MediaType {
		case MediaTypeSigstoreBundle:
			signer, err = p.cosign.verify(subject, s.Content)
		case MediaTypeNotationJWS, MediaTypeNotationCOSE:
			signer, err = p.notation.verify(subject, s.MediaType, s.Content, now)
		default:
			continue
		}
		if err == nil {
			return Verdict{Outcome: Verified, Signer: signer, Allowed: true}
		}
		reasons = append(reasons, fmt.Errorf("signature %d (%s): %w", i, s.MediaType, err))
	}
	if len(reasons) == 0 {
		return Verdict{Outcome: Unsigned, Allowed: !p.required}
	}
	return Verdict{Outcome: Untrusted, Reason: errors.Join(reasons...), Allowed: !p.required}
}

// errNoSigner is a signature of a kind the policy trusts no signer of.
var errNoSigner = errors.New("the TrustPolicy trusts no signer of this kind")
