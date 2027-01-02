package signatures_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"oras.land/oras-go/v2/errdef"
	"sigs.k8s.io/agent-sandbox/api/v1beta1"

	"github.com/garamsh/mica/host/internal/node/oci"
	"github.com/garamsh/mica/host/internal/onehost/admission"
	"github.com/garamsh/mica/host/internal/onehost/signatures"
	"github.com/garamsh/mica/lib/trust"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// registry answers the signatures of each repository, or its error, and counts
// what it is asked.
type registry struct {
	held  map[string][]trust.Signature
	fails map[string]error
	asked []string
}

func (r *registry) Signatures(ctx context.Context, repository string, _ trust.Digest) ([]trust.Signature, error) {
	if _, limited := ctx.Deadline(); !limited {
		return nil, errors.New("a registry that never answers would hold the caller for good")
	}
	r.asked = append(r.asked, repository)
	return r.held[repository], r.fails[repository]
}

var manifest = []byte(`{"schemaVersion":2}`)

func pinned(repository string) string {
	sum := sha256.Sum256(manifest)
	return repository + ":v1@sha256:" + hex.EncodeToString(sum[:])
}

// signer answers a key's public half in PEM, and its signature of manifest in
// the bundle that cosign attaches.
func signer(t *testing.T) (string, trust.Signature) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	public, err := x509.MarshalPKIXPublicKey(key.Public())
	require.NoError(t, err)
	sum := sha256.Sum256(manifest)
	signed, err := ecdsa.SignASN1(rand.Reader, key, sum[:])
	require.NoError(t, err)
	bundle, err := json.Marshal(map[string]any{
		"mediaType":            "application/vnd.dev.sigstore.bundle.v0.3+json",
		"verificationMaterial": map[string]any{"publicKey": map[string]any{"hint": "test"}},
		"messageSignature":     map[string]any{"messageDigest": map[string]any{"algorithm": "SHA2_256", "digest": sum[:]}, "signature": signed},
	})
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: public})), trust.Signature{MediaType: trust.MediaTypeSigstoreBundle, Content: bundle}
}

func sandboxOf(images ...string) *v1beta1.Sandbox {
	sandbox := &v1beta1.Sandbox{}
	for _, image := range images {
		sandbox.Spec.PodTemplate.Spec.Containers = append(sandbox.Spec.PodTemplate.Spec.Containers, corev1.Container{Image: pinned(image)})
	}
	return sandbox
}

func TestCheck_RefusesEachImageThatNoTrustedSignerSigned(t *testing.T) {
	trusted, good := signer(t)
	_, other := signer(t)
	r := &registry{
		held: map[string][]trust.Signature{"r.test/good": {other, good}, "r.test/other": {other}, "r.test/tools": {other}},
		fails: map[string]error{
			"r.test/gone": fmt.Errorf("resolve: %w", errdef.ErrNotFound),
			"short":       fmt.Errorf("%w: no registry", errdef.ErrInvalidReference),
		},
	}
	checker, err := signatures.NewChecker(workspaceapi.TrustPolicySpec{RequireSignature: true, Cosign: workspaceapi.CosignTrust{PublicKeys: []string{trusted}}}, r)
	require.NoError(t, err)

	sandbox := sandboxOf("r.test/good", "r.test/other", "r.test/none", "r.test/gone", "short", "r.test/other")
	sandbox.Spec.PodTemplate.Spec.InitContainers = []corev1.Container{{Image: pinned("r.test/none")}}
	sandbox.Spec.PodTemplate.Spec.Volumes = []corev1.Volume{{Name: "work"}, {Name: "tools", VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{Reference: pinned("r.test/tools")}}}}
	refusals, err := checker.Check(t.Context(), sandbox)
	require.NoError(t, err)
	const pod = "spec.podTemplate.spec."
	said := map[string]string{}
	for _, refusal := range refusals {
		said[refusal.Field] = refusal.Reason
	}
	for field, want := range map[string]string{
		pod + "initContainers[0].image":    "the image has none",
		pod + "containers[1].image":        "no trusted signer signed the image",
		pod + "containers[2].image":        "the image has none",
		pod + "containers[3].image":        "the registry has no such image",
		pod + "containers[4].image":        "does not name its registry",
		pod + "containers[5].image":        "no trusted signer signed the image",
		pod + "volumes[1].image.reference": "no trusted signer signed the image",
	} {
		assert.Contains(t, said[field], want, field)
		delete(said, field)
	}
	assert.Empty(t, said)
	assert.Len(t, r.asked, 6, "an image is read once")

	refusals, err = checker.Check(t.Context(), sandboxOf("r.test/good"))
	require.NoError(t, err)
	assert.Empty(t, refusals, "the control")
}

func TestCheck_TellsAnImageTheRegistryLacksFromOneThePolicyRefuses(t *testing.T) {
	r := &registry{fails: map[string]error{"r.test/gone": fmt.Errorf("resolve: %w", errdef.ErrNotFound)}}
	checker, err := signatures.NewChecker(workspaceapi.TrustPolicySpec{RequireSignature: true}, r)
	require.NoError(t, err)
	_, err = checker.Check(t.Context(), sandboxOf("r.test/gone", "r.test/gone"))
	missing, ok := errors.AsType[*signatures.MissingError](err)
	require.True(t, ok, "%v", err)
	assert.Len(t, missing.Missing, 2)
	assert.ErrorContains(t, err, "spec.podTemplate.spec.containers[1].image: a signature is required, and the registry has no such image")

	refusals, err := checker.Check(t.Context(), sandboxOf("r.test/gone", "r.test/none"))
	require.NoError(t, err, "the control")
	assert.Len(t, refusals, 2)
}

func TestCheck_SaysThatARegistryDidNot(t *testing.T) {
	down := errors.New("no route")
	r := &registry{fails: map[string]error{"r.test/a": down}}
	checker, err := signatures.NewChecker(workspaceapi.TrustPolicySpec{RequireSignature: true}, r)
	require.NoError(t, err)
	_, err = checker.Check(t.Context(), sandboxOf("r.test/b", "r.test/a"))
	require.ErrorIs(t, err, down)
	assert.ErrorContains(t, err, "spec.podTemplate.spec.containers[1].image")
}

func TestCheck_AsksNothingWhereNoSignatureIsRequired(t *testing.T) {
	trusted, _ := signer(t)
	r := &registry{}
	checker, err := signatures.NewChecker(workspaceapi.TrustPolicySpec{Cosign: workspaceapi.CosignTrust{PublicKeys: []string{trusted}}}, r)
	require.NoError(t, err)
	refusals, err := checker.Check(t.Context(), sandboxOf("r.test/none"))
	require.NoError(t, err)
	assert.Empty(t, refusals)
	assert.Empty(t, r.asked)
}

func TestCheck_KnowsANameWithNoRegistryFromTheRegistrysOwnClient(t *testing.T) {
	checker, err := signatures.NewChecker(workspaceapi.TrustPolicySpec{RequireSignature: true}, oci.New(&http.Client{}))
	require.NoError(t, err)
	refusals, err := checker.Check(t.Context(), sandboxOf("alpine"))
	require.NoError(t, err)
	assert.Equal(t, []admission.Refusal{{Field: "spec.podTemplate.spec.containers[0].image", Reason: "a signature is required, and the image does not name its registry"}}, refusals)
}
