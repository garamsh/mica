package trust

import (
	"crypto/sha256"
	"testing"
	"time"

	"github.com/sigstore/sigstore-go/pkg/testing/ca"
	"github.com/sigstore/sigstore-go/pkg/verify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/workspaceapi"
)

const issuer = "https://token.actions.githubusercontent.com"

// keylessPolicy trusts the identities against a test Sigstore, whose entities stand in for the
// bundles parse would read. The test Sigstore issues no SCT, so the check of one is left out.
func keylessPolicy(t *testing.T, vs *ca.VirtualSigstore, e verify.SignedEntity, required bool, ids ...workspaceapi.CosignIdentity) Policy {
	t.Helper()
	p, err := NewPolicy(workspaceapi.TrustPolicySpec{RequireSignature: required, Cosign: workspaceapi.CosignTrust{Identities: ids}})
	require.NoError(t, err)
	p.cosign.keyless, err = verify.NewVerifier(vs, verify.WithTransparencyLog(1), verify.WithObserverTimestamps(1))
	require.NoError(t, err)
	p.cosign.parse = func([]byte) (verify.SignedEntity, error) { return e, nil }
	return p
}

func TestVerify_CosignKeyless(t *testing.T) {
	vs, err := ca.NewVirtualSigstore()
	require.NoError(t, err)
	manifest := []byte(`{"schemaVersion":2}`)
	sum := sha256.Sum256(manifest)
	subject := Digest{sum: sum[:]}
	other := sha256.Sum256([]byte("another manifest"))
	workflow := "https://github.com/garamsh/plugins/.github/workflows/release.yml@refs/tags/v1"
	signed, err := vs.Sign(workflow, issuer, manifest)
	require.NoError(t, err)
	byOther, err := vs.Sign("https://github.com/someone/else/.github/workflows/release.yml@refs/heads/main", issuer, manifest)
	require.NoError(t, err)
	trusted := workspaceapi.CosignIdentity{Issuer: issuer, SubjectRegExp: `^https://github\.com/garamsh/plugins/`}
	bundle := []Signature{{MediaType: MediaTypeSigstoreBundle, Content: []byte("bundle")}}

	tests := []struct {
		name    string
		entity  verify.SignedEntity
		subject Digest
		outcome Outcome
	}{
		{"the trusted identity signed the digest", signed, subject, Verified},
		{"the trusted identity signed another digest", signed, Digest{sum: other[:]}, Untrusted},
		{"another identity signed the digest", byOther, subject, Untrusted},
	}
	for _, tt := range tests {
		for _, required := range []bool{false, true} {
			t.Run(tt.name, func(t *testing.T) {
				v := keylessPolicy(t, vs, tt.entity, required, trusted).Verify(tt.subject, bundle, time.Now())
				assert.Equal(t, tt.outcome, v.Outcome, "reason: %v", v.Reason)
				assert.Equal(t, tt.outcome == Verified || !required, v.Allowed)
			})
		}
	}
	v := keylessPolicy(t, vs, signed, true, trusted).Verify(subject, bundle, time.Now())
	assert.Equal(t, "cosign keyless "+issuer+" "+workflow, v.Signer)
}
