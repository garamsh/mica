package trust

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/notaryproject/notation-core-go/signature"
	_ "github.com/notaryproject/notation-core-go/signature/cose"
	_ "github.com/notaryproject/notation-core-go/signature/jws"
	nx509 "github.com/notaryproject/notation-core-go/x509"

	"github.com/garamsh/mica/lib/workspaceapi"
)

// mediaTypeNotationPayload is the payload a Notation signature signs: the target's descriptor.
const mediaTypeNotationPayload = "application/vnd.cncf.notary.payload.v1+json"

// notationTrust checks a Notation signature of the notary.x509 scheme, as a Notation trust policy
// at the strict level does, but for revocation, which needs the network.
type notationTrust struct {
	roots []*x509.Certificate
	// anyIdentity trusts every signing certificate a root issued.
	anyIdentity bool
	identities  []distinguishedName
}

// distinguishedName is a subject's attributes by their short name (C, ST, L, O, OU, CN) or, for
// another attribute, by its dotted object identifier.
type distinguishedName map[string]string

func newNotationTrust(spec workspaceapi.NotationTrust) (notationTrust, error) {
	var t notationTrust
	for i, p := range spec.Certificates {
		c, err := parseCertificate([]byte(p))
		if err != nil {
			return notationTrust{}, fmt.Errorf("certificate %d: %w", i, err)
		}
		t.roots = append(t.roots, c)
	}
	for i, id := range spec.Identities {
		if id == "*" {
			t.anyIdentity = true
			continue
		}
		dn, err := parseIdentity(id)
		if err != nil {
			return notationTrust{}, fmt.Errorf("identity %d: %w", i, err)
		}
		t.identities = append(t.identities, dn)
	}
	if (len(t.roots) == 0) != (len(spec.Identities) == 0) {
		return notationTrust{}, errors.New("certificates and identities are given together")
	}
	return t, nil
}

func parseCertificate(p []byte) (*x509.Certificate, error) {
	b, rest := pem.Decode(p)
	if b == nil || b.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("not one PEM certificate")
	}
	return x509.ParseCertificate(b.Bytes)
}

// parseIdentity reads "x509.subject: C=US, O=Example, CN=Builder". A value holding a comma, an
// equals sign or a backslash is refused rather than unescaped.
func parseIdentity(id string) (distinguishedName, error) {
	dn, ok := strings.CutPrefix(id, "x509.subject:")
	if !ok {
		return nil, fmt.Errorf("%q is neither * nor x509.subject: <distinguished name>", id)
	}
	if strings.Contains(dn, `\`) {
		return nil, fmt.Errorf("%q has an escaped character, which is not read", id)
	}
	out := distinguishedName{}
	for part := range strings.SplitSeq(dn, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok || k == "" || v == "" || strings.Contains(v, "=") {
			return nil, fmt.Errorf("%q: %q is not an attribute=value pair", id, part)
		}
		k = strings.ToUpper(k)
		if _, dup := out[k]; dup {
			return nil, fmt.Errorf("%q names %s twice", id, k)
		}
		out[k] = v
	}
	return out, nil
}

var attributeNames = map[string]string{
	"2.5.4.6": "C", "2.5.4.8": "ST", "2.5.4.7": "L", "2.5.4.10": "O", "2.5.4.11": "OU", "2.5.4.3": "CN",
}

// subjectOf is a certificate's subject attributes, keyed as distinguishedName keys them.
func subjectOf(c *x509.Certificate) distinguishedName {
	out := distinguishedName{}
	for _, a := range c.Subject.Names {
		key := a.Type.String()
		if short, ok := attributeNames[key]; ok {
			key = short
		}
		if v, ok := a.Value.(string); ok {
			out[key] = v
		}
	}
	return out
}

// heldBy is true when every attribute of id is in subject with the same value.
func (id distinguishedName) heldBy(subject distinguishedName) bool {
	for k, v := range id {
		if subject[k] != v {
			return false
		}
	}
	return true
}

// targetArtifact is the part of a Notation payload that names what was signed.
type targetArtifact struct {
	TargetArtifact struct {
		Digest string `json:"digest"`
	} `json:"targetArtifact"`
}

// verify names the trusted signer of the envelope raw over subject, or says why there is none.
func (t notationTrust) verify(subject Digest, mediaType string, raw []byte, now time.Time) (string, error) {
	if len(t.roots) == 0 {
		return "", errNoSigner
	}
	env, err := signature.ParseEnvelope(mediaType, raw)
	if err != nil {
		return "", fmt.Errorf("unreadable envelope: %w", err)
	}
	content, err := env.Verify()
	if err != nil {
		return "", fmt.Errorf("integrity: %w", err)
	}
	info := content.SignerInfo
	if s := info.SignedAttributes.SigningScheme; s != signature.SigningSchemeX509 {
		return "", fmt.Errorf("signing scheme %q is not notary.x509", s)
	}
	if err := nx509.ValidateCodeSigningCertChain(info.CertificateChain, &now); err != nil {
		return "", fmt.Errorf("certificate chain: %w", err)
	}
	if _, err := signature.VerifyAuthenticity(&info, t.roots); err != nil {
		return "", errors.New("no certificate of the chain is in the TrustPolicy's certificates")
	}
	leaf := subjectOf(info.CertificateChain[0])
	if !t.trusts(leaf) {
		return "", fmt.Errorf("signing certificate %q holds no trusted identity", info.CertificateChain[0].Subject)
	}
	if exp := info.SignedAttributes.Expiry; !exp.IsZero() && !now.Before(exp) {
		return "", fmt.Errorf("the signature expired at %s", exp.UTC().Format(time.RFC3339))
	}
	if content.Payload.ContentType != mediaTypeNotationPayload {
		return "", fmt.Errorf("payload type %q is not %s", content.Payload.ContentType, mediaTypeNotationPayload)
	}
	var p targetArtifact
	if err := json.Unmarshal(content.Payload.Content, &p); err != nil {
		return "", fmt.Errorf("unreadable payload: %w", err)
	}
	if p.TargetArtifact.Digest != subject.String() {
		return "", fmt.Errorf("signs %s, not %s", p.TargetArtifact.Digest, subject)
	}
	return "notation " + info.CertificateChain[0].Subject.String(), nil
}

func (t notationTrust) trusts(subject distinguishedName) bool {
	if t.anyIdentity {
		return true
	}
	for _, id := range t.identities {
		if id.heldBy(subject) {
			return true
		}
	}
	return false
}
