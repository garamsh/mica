package identity

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"time"
)

// AuthorityYears is how long an authority's self-signed certificate is valid (naru ADR 0121).
const AuthorityYears = 10

// resigningSkew bounds how far before its signing a re-signing may start: the signer starts one a
// minute early, and a day allows for any signer's clock.
const resigningSkew = 24 * time.Hour

// Resigns reports whether c is a re-signing of an authority in trusted (naru ADR 0122 item 4): an
// authority's certificate, self-issued and signed by its own key, of the subject and key of one in
// trusted, living at most AuthorityYears and a day, and ending after every certificate of that
// subject and key there. A certificate of the authority's name and key that another key signed is
// a forged root, and is not one.
func Resigns(c *x509.Certificate, trusted []*x509.Certificate) bool {
	if !c.IsCA {
		return false
	}
	if !bytes.Equal(c.RawIssuer, c.RawSubject) || c.CheckSignature(c.SignatureAlgorithm, c.RawTBSCertificate, c.Signature) != nil {
		return false
	}
	if c.NotAfter.After(c.NotBefore.AddDate(AuthorityYears, 0, 0).Add(resigningSkew)) {
		return false
	}
	known := false
	for _, t := range trusted {
		if !bytes.Equal(t.RawSubject, c.RawSubject) || !bytes.Equal(t.RawSubjectPublicKeyInfo, c.RawSubjectPublicKeyInfo) {
			continue
		}
		if !c.NotAfter.After(t.NotAfter) {
			return false
		}
		known = true
	}
	return known
}

// Certificates parses every CERTIFICATE block in b, skipping what is not one.
func Certificates(b []byte) []*x509.Certificate {
	var out []*x509.Certificate
	for {
		var block *pem.Block
		block, b = pem.Decode(b)
		if block == nil {
			return out
		}
		if c, err := x509.ParseCertificate(block.Bytes); err == nil && block.Type == "CERTIFICATE" {
			out = append(out, c)
		}
	}
}
