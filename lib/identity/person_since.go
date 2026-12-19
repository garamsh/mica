package identity

import (
	"crypto/x509"
	"fmt"
	"slices"
	"strings"
	"time"
)

// PersonSincePrefix starts the URI SAN that carries when a person certificate's lineage began
// (naru ADR 0124): root's issue sets it to the certificate's NotBefore, and a renewal copies it from the
// certificate it renews. The rest is the time in RFC 3339, UTC.
const PersonSincePrefix = "urn:naru:person-since:"

// PersonSince returns when cert's lineage began: the time of its one PersonSincePrefix URI SAN, or
// its NotBefore when it carries none, as a certificate issued before naru ADR 0124 does. Two such SANs,
// or one that does not parse, is ErrFormat.
func PersonSince(cert *x509.Certificate) (time.Time, error) {
	var found []string
	for _, u := range cert.URIs {
		if s := u.String(); strings.HasPrefix(s, PersonSincePrefix) {
			found = append(found, strings.TrimPrefix(s, PersonSincePrefix))
		}
	}
	switch len(found) {
	case 0:
		return cert.NotBefore, nil
	case 1:
		t, err := time.Parse(time.RFC3339, found[0])
		if err != nil {
			return time.Time{}, fmt.Errorf("%w: person since %q: %v", ErrFormat, found[0], err)
		}
		return t, nil
	}
	return time.Time{}, fmt.Errorf("%w: %d person-since names", ErrFormat, len(found))
}

// personRenewalNonce starts the nonce a person's renewal takes in the list (naru ADR 0124):
// renew-person:<the renewed serial>:<the new key's KeyThumbprint>.
const personRenewalNonce = "renew-person:"

// PersonRenewalConflicts returns, by serial, the thumbprints of each person certificate the list
// holds live renewals of for more than one key: two signers renewed it within the sync interval,
// which a copy of its file in another hand explains (naru ADR 0124). A nil list holds none.
func (c *CRL) PersonRenewalConflicts(now time.Time) map[string][]string {
	if c == nil {
		return nil
	}
	keys := map[string][]string{}
	for nonce, expiresAt := range c.Nonces {
		rest, ok := strings.CutPrefix(nonce, personRenewalNonce)
		if !ok || !now.Before(expiresAt) {
			continue
		}
		if serial, jkt, ok := strings.Cut(rest, ":"); ok {
			keys[serial] = append(keys[serial], jkt)
		}
	}
	out := map[string][]string{}
	for serial, jkts := range keys {
		if len(jkts) > 1 {
			slices.Sort(jkts)
			out[serial] = jkts
		}
	}
	return out
}
