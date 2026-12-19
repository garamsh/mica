package identity

import (
	"crypto"
	"crypto/x509"
	"encoding/json"
	"time"

	"github.com/garamsh/mvmd/lib/identity/internal/signedrequest"
)

// The form of a signed request is internal/signedrequest's.
var (
	// ErrRequestAction is returned when a request was signed for another action.
	ErrRequestAction = signedrequest.ErrAction
	// ErrRequestExpired is returned when a request is past its expiry.
	ErrRequestExpired = signedrequest.ErrExpired
	// ErrRequestSignature is returned when a request's signature does not verify.
	ErrRequestSignature = signedrequest.ErrSignature
)

// ActionIssueOperator is the action of a request for a person's certificate.
const ActionIssueOperator = "issue-operator"

// PersonRenewWindow is the end of a person's certificate's life in which the person may renew it.
// A person runs mvmctl now and then, not daily, so the window is wide, and every command that
// opens the person's file warns within it (naru ADR 0124).
const PersonRenewWindow = 90 * 24 * time.Hour

// SignRequest signs body for action with the caller's ECDSA key and attaches the caller's
// certificate. The signature is over the request JSON, which binds the action, the expiry and
// the body.
func SignRequest(action string, body any, expiresAt time.Time, key crypto.Signer, cert *x509.Certificate) ([]byte, error) {
	return signedrequest.Sign(action, body, expiresAt, key, cert)
}

// VerifyRequest checks that the attached certificate chains to roots for client authentication,
// is not on crl, and signed a request for action that has not expired at now. It returns the
// signer's Identity and the body, which the caller decodes and whose role it checks.
func VerifyRequest(data []byte, action string, roots *x509.CertPool, crl *CRL, now time.Time) (Identity, json.RawMessage, error) {
	chains, body, err := signedrequest.Open(data, action, roots, now)
	if err != nil {
		return Identity{}, nil, err
	}
	id, err := Authenticate(chains, crl)
	if err != nil {
		return Identity{}, nil, err
	}
	return id, body, nil
}
