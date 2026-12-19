package signedrequest_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/identity/internal/signedrequest"
)

// The envelope here is written from docs/architecture/naru/machines.md MA-40, not with Sign, so a change
// of the form Open takes fails until the document changes too.
func TestOpen_TakesAnEnvelopeWrittenAsTheSpecificationSays(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "garam"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		IsCA:        true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	roots.AddCert(cert)

	// The spaces show that the signature is over the bytes as they stand.
	request := `{ "action": "renew-caller", "expiresAt": "` + now.Add(time.Minute).UTC().Format(time.RFC3339) + `", "body": {"csr": "Y3Ny"} }`
	sum := sha256.Sum256([]byte(request))
	sig, err := ecdsa.SignASN1(rand.Reader, key, sum[:])
	require.NoError(t, err)
	envelope := `{"request":` + request + `,"signature":"` + base64.StdEncoding.EncodeToString(sig) +
		`","certificate":"` + base64.StdEncoding.EncodeToString(der) + `"}`

	_, body, err := signedrequest.Open([]byte(envelope), "renew-caller", roots, now)
	require.NoError(t, err)
	assert.JSONEq(t, `{"csr":"Y3Ny"}`, string(body))
}
