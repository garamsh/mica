package webhook_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/garamsh/mica/controller/internal/imagecheck"
	"github.com/garamsh/mica/controller/internal/imagecheck/signtest"
	"github.com/garamsh/mica/controller/internal/podcheck"
	"github.com/garamsh/mica/controller/internal/webhook"
	"github.com/garamsh/mica/lib/trust"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// imageRegistry answers an artifact by the image's normalized name, or fails for every image when
// err is set, and counts its calls.
type imageRegistry struct {
	artifacts map[string]imagecheck.Artifact
	err       error
	calls     int
}

func (r *imageRegistry) Inspect(_ context.Context, ref imagecheck.Reference, _ imagecheck.Credentials) (imagecheck.Artifact, error) {
	r.calls++
	if r.err != nil {
		return imagecheck.Artifact{}, r.err
	}
	a, ok := r.artifacts[ref.String()]
	if !ok {
		return imagecheck.Artifact{}, errors.New("manifest unknown")
	}
	return a, nil
}

type trustPolicy struct {
	spec workspaceapi.TrustPolicySpec
	err  error
}

func (p trustPolicy) ReadTrustPolicy(context.Context) (workspaceapi.TrustPolicySpec, bool, error) {
	return p.spec, p.err == nil, p.err
}

type noSecrets struct{}

func (noSecrets) ReadPullSecrets(context.Context, string, []string) ([]*corev1.Secret, error) {
	return nil, nil
}

const sbomRef = "registry.example/bot@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

// images is a registry with registry.example/bot:1, signed by key and with an SBOM, and
// registry.example/bare:1, unsigned, each also by digest.
type images struct {
	key      signtest.Key
	registry *imageRegistry
	signed   string
	bare     string
}

func newImages(t *testing.T) images {
	t.Helper()
	key := signtest.NewKey(t)
	botManifest, bareManifest := []byte(`{"repo":"bot"}`), []byte(`{"repo":"bare"}`)
	bot := imagecheck.Artifact{
		Digest:     signtest.Digest(botManifest),
		Signatures: []trust.Signature{{MediaType: trust.MediaTypeSigstoreBundle, Content: key.Bundle(t, botManifest)}},
		SBOM:       sbomRef,
	}
	bare := imagecheck.Artifact{Digest: signtest.Digest(bareManifest)}
	return images{
		key: key,
		registry: &imageRegistry{artifacts: map[string]imagecheck.Artifact{
			"registry.example/bot:1":               bot,
			"registry.example/bot@" + bot.Digest:   bot,
			"registry.example/bare:1":              bare,
			"registry.example/bare@" + bare.Digest: bare,
		}},
		signed: bot.Digest,
		bare:   bare.Digest,
	}
}

func (i images) handlers(t *testing.T, policy trustPolicy) (pin, validate admission.Handler) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	decoder := admission.NewDecoder(scheme)
	classes := podcheck.NewChecker([]string{"mica-light"})
	checker := imagecheck.NewChecker(policy, noSecrets{}, i.registry, time.Second, time.Now)
	return webhook.NewImagePinHandler(classes, checker, decoder), webhook.NewImageHandler(classes, checker, decoder)
}

func (i images) policy(required bool) trustPolicy {
	return trustPolicy{spec: workspaceapi.TrustPolicySpec{
		RequireSignature: required,
		Cosign:           workspaceapi.CosignTrust{PublicKeys: []string{i.key.PEM}},
	}}
}

func imagePod(runtimeClass string, images ...string) *corev1.Pod {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "bot"}}
	p.Spec.RuntimeClassName = new(runtimeClass)
	for i, image := range images {
		p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: []string{"main", "side"}[i], Image: image})
	}
	return p
}

func updateRequest(t *testing.T, old, pod *corev1.Pod) admission.Request {
	t.Helper()
	req := podRequest(t, admissionv1.Update, pod)
	old.APIVersion, old.Kind = "v1", "Pod"
	raw, err := json.Marshal(old)
	require.NoError(t, err)
	req.OldObject = runtime.RawExtension{Raw: raw}
	return req
}

// patched is the Pod the response's patches make of pod.
func patched(t *testing.T, pod *corev1.Pod, response admission.Response) *corev1.Pod {
	t.Helper()
	require.True(t, response.Allowed, "%v", response.Result)
	original, err := json.Marshal(pod)
	require.NoError(t, err)
	ops, err := json.Marshal(response.Patches)
	require.NoError(t, err)
	out := original
	if len(response.Patches) > 0 {
		out = applyPatch(t, original, ops)
	}
	var p corev1.Pod
	require.NoError(t, json.Unmarshal(out, &p))
	return &p
}

func TestImagePinHandler_PinsASignedTagAndRecordsItsSBOM(t *testing.T) {
	imgs := newImages(t)
	pin, _ := imgs.handlers(t, imgs.policy(false))
	pod := imagePod("mica-light", "registry.example/bot:1", "registry.example/bare:1")
	pod.Annotations = map[string]string{webhook.AnnotationSBOM: `{"main":"forged"}`}

	got := patched(t, pod, pin.Handle(context.Background(), podRequest(t, admissionv1.Create, pod)))

	assert.Equal(t, "registry.example/bot:1@"+imgs.signed, got.Spec.Containers[0].Image)
	assert.Equal(t, "registry.example/bare:1", got.Spec.Containers[1].Image, "an unsigned tag is left as it is")
	assert.JSONEq(t, `{"main":"`+sbomRef+`"}`, got.Annotations[webhook.AnnotationSBOM])
}

func TestImagePinHandler_LeavesTheSBOMAnnotationEmptyWithoutOne(t *testing.T) {
	imgs := newImages(t)
	pin, _ := imgs.handlers(t, imgs.policy(true))
	pod := imagePod("mica-light", "registry.example/bare:1")

	got := patched(t, pod, pin.Handle(context.Background(), podRequest(t, admissionv1.Create, pod)))

	assert.Equal(t, "registry.example/bare:1", got.Spec.Containers[0].Image)
	v, ok := got.Annotations[webhook.AnnotationSBOM]
	assert.True(t, ok)
	assert.Empty(t, v)
}

func TestImagePinHandler_ChangesNothingWhenTheRegistryFails(t *testing.T) {
	imgs := newImages(t)
	imgs.registry.err = errors.New("connection refused")
	pin, _ := imgs.handlers(t, imgs.policy(true))
	pod := imagePod("mica-light", "registry.example/bot:1")

	got := patched(t, pod, pin.Handle(context.Background(), podRequest(t, admissionv1.Create, pod)))

	assert.Equal(t, "registry.example/bot:1", got.Spec.Containers[0].Image)
}

func TestImageHandlers_LeaveAPodOfAnotherRuntimeClassAlone(t *testing.T) {
	imgs := newImages(t)
	pin, validate := imgs.handlers(t, imgs.policy(true))
	pod := imagePod("runc", "registry.example/bare:1")

	pinned := pin.Handle(context.Background(), podRequest(t, admissionv1.Create, pod))
	validated := validate.Handle(context.Background(), podRequest(t, admissionv1.Create, pod))

	assert.True(t, pinned.Allowed)
	assert.Empty(t, pinned.Patches)
	assert.True(t, validated.Allowed)
	assert.Zero(t, imgs.registry.calls)
}

func TestImageHandler_RequiredSignatures(t *testing.T) {
	imgs := newImages(t)
	_, validate := imgs.handlers(t, imgs.policy(true))
	tests := []struct {
		name    string
		image   string
		refusal string
	}{
		{"allows a signed image pinned to its digest", "registry.example/bot:1@" + imgs.signed, ""},
		{"refuses a signed tag no webhook pinned", "registry.example/bot:1", "names no digest"},
		{"refuses an unsigned image", "registry.example/bare@" + imgs.bare, "no signature refers to"},
		{"refuses an image the registry does not have", "registry.example/gone:1", "could not be checked"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := validate.Handle(context.Background(), podRequest(t, admissionv1.Create, imagePod("mica-light", tt.image)))

			if tt.refusal == "" {
				assert.True(t, response.Allowed, "%v", response.Result)
				return
			}
			require.False(t, response.Allowed)
			assert.Equal(t, int32(http.StatusForbidden), response.Result.Code)
			assert.Contains(t, response.Result.Message, "spec.containers[0].image: ")
			assert.Contains(t, response.Result.Message, tt.refusal)
		})
	}
}

func TestImageHandler_WithoutTheRequirementAllowsAndWarns(t *testing.T) {
	imgs := newImages(t)
	_, validate := imgs.handlers(t, imgs.policy(false))

	unsigned := validate.Handle(context.Background(), podRequest(t, admissionv1.Create, imagePod("mica-light", "registry.example/bare:1")))
	imgs.registry.err = errors.New("connection refused")
	unreachable := validate.Handle(context.Background(), podRequest(t, admissionv1.Create, imagePod("mica-light", "registry.example/bot:1")))

	assert.True(t, unsigned.Allowed)
	assert.Equal(t, []string{"spec.containers[0].image: " + imgs.bare + " is Unsigned"}, unsigned.Warnings)
	assert.True(t, unreachable.Allowed)
	require.Len(t, unreachable.Warnings, 1)
	assert.Contains(t, unreachable.Warnings[0], "connection refused")
}

func TestImageHandler_ARegistryFailureRefusesWhenRequired(t *testing.T) {
	imgs := newImages(t)
	imgs.registry.err = errors.New("connection refused")
	_, validate := imgs.handlers(t, imgs.policy(true))

	response := validate.Handle(context.Background(), podRequest(t, admissionv1.Create, imagePod("mica-light", "registry.example/bot:1@"+imgs.signed)))

	require.False(t, response.Allowed)
	assert.Contains(t, response.Result.Message, "connection refused")
}

func TestImageHandler_AnUnreadableTrustPolicyRefuses(t *testing.T) {
	imgs := newImages(t)
	pin, validate := imgs.handlers(t, trustPolicy{err: errors.New("forbidden")})
	pod := imagePod("mica-light", "registry.example/bot:1")

	pinned := pin.Handle(context.Background(), podRequest(t, admissionv1.Create, pod))
	validated := validate.Handle(context.Background(), podRequest(t, admissionv1.Create, pod))

	assert.True(t, pinned.Allowed)
	assert.Empty(t, pinned.Patches)
	require.False(t, validated.Allowed)
	assert.Equal(t, int32(http.StatusServiceUnavailable), validated.Result.Code)
}

// brokenPolicy is a TrustPolicy whose one cosign key is not a PEM public key.
func brokenPolicy(required bool) trustPolicy {
	return trustPolicy{spec: workspaceapi.TrustPolicySpec{
		RequireSignature: required,
		Cosign:           workspaceapi.CosignTrust{PublicKeys: []string{"not a PEM public key"}},
	}}
}

func TestImageHandler_ATrustPolicyWhoseSignersCannotBeReadRefusesWhenRequired(t *testing.T) {
	imgs := newImages(t)
	pin, validate := imgs.handlers(t, brokenPolicy(true))
	pod := imagePod("mica-light", "registry.example/bot:1@"+imgs.signed)

	got := patched(t, pod, pin.Handle(context.Background(), podRequest(t, admissionv1.Create, pod)))
	validated := validate.Handle(context.Background(), podRequest(t, admissionv1.Create, pod))

	assert.Equal(t, "registry.example/bot:1@"+imgs.signed, got.Spec.Containers[0].Image)
	require.False(t, validated.Allowed)
	assert.Equal(t, int32(http.StatusForbidden), validated.Result.Code, "the policy says a signature is required, so the image is refused, not the webhook unavailable")
	assert.Contains(t, validated.Result.Message, "spec.containers[0].image: the image could not be checked: the TrustPolicy's signers cannot be read: cosign: public key 0")

	_, validate = imgs.handlers(t, imgs.policy(true))
	control := validate.Handle(context.Background(), podRequest(t, admissionv1.Create, pod))
	assert.True(t, control.Allowed, "the control: the same Pod under a policy that parses is allowed")
}

func TestImageHandler_ATrustPolicyWhoseSignersCannotBeReadAllowsAndWarnsWhenNotRequired(t *testing.T) {
	imgs := newImages(t)
	pin, validate := imgs.handlers(t, brokenPolicy(false))
	pod := imagePod("mica-light", "registry.example/bot:1")

	got := patched(t, pod, pin.Handle(context.Background(), podRequest(t, admissionv1.Create, pod)))
	validated := validate.Handle(context.Background(), podRequest(t, admissionv1.Create, pod))

	assert.Equal(t, "registry.example/bot:1", got.Spec.Containers[0].Image, "no signer is trusted, so nothing is pinned")
	assert.JSONEq(t, `{"main":"`+sbomRef+`"}`, got.Annotations[webhook.AnnotationSBOM], "the SBOM is recorded as under any policy")
	assert.True(t, validated.Allowed, "%v", validated.Result)
	require.Len(t, validated.Warnings, 1)
	assert.Contains(t, validated.Warnings[0], "the TrustPolicy's signers cannot be read")

	pin, _ = imgs.handlers(t, imgs.policy(false))
	control := patched(t, pod, pin.Handle(context.Background(), podRequest(t, admissionv1.Create, pod)))
	assert.Equal(t, "registry.example/bot:1@"+imgs.signed, control.Spec.Containers[0].Image, "the control: a policy that parses pins the signed tag")
}

func TestImageHandlers_AnUpdateChecksOnlyAChangedImage(t *testing.T) {
	imgs := newImages(t)
	pin, validate := imgs.handlers(t, imgs.policy(true))
	old := imagePod("mica-light", "registry.example/bare:1")
	old.Annotations = map[string]string{webhook.AnnotationSBOM: `{"main":"` + sbomRef + `"}`}
	relabelled := old.DeepCopy()
	relabelled.Labels = map[string]string{"changed": "true"}
	relabelled.Annotations = map[string]string{webhook.AnnotationSBOM: `{"main":"forged"}`}

	response := validate.Handle(context.Background(), updateRequest(t, old, relabelled))
	got := patched(t, relabelled, pin.Handle(context.Background(), updateRequest(t, old, relabelled)))

	assert.True(t, response.Allowed, "an unchanged image is not judged again")
	assert.Zero(t, imgs.registry.calls)
	assert.JSONEq(t, `{"main":"`+sbomRef+`"}`, got.Annotations[webhook.AnnotationSBOM], "the old Pod's annotation is kept")

	changed := old.DeepCopy()
	changed.Spec.Containers[0].Image = "registry.example/bare:2"
	response = validate.Handle(context.Background(), updateRequest(t, old, changed))

	require.False(t, response.Allowed)
	assert.Equal(t, 1, imgs.registry.calls)
}

// withImageVolume adds an image volume to p.
func withImageVolume(p *corev1.Pod, name, reference string) *corev1.Pod {
	p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{
		Image: &corev1.ImageVolumeSource{Reference: reference},
	}})
	return p
}

func TestImagePinHandler_PinsAnImageVolumeAndKeepsItsSBOMApartFromAContainersOfTheSameName(t *testing.T) {
	imgs := newImages(t)
	pin, _ := imgs.handlers(t, imgs.policy(false))
	pod := withImageVolume(imagePod("mica-light", "registry.example/bot:1"), "main", "registry.example/bot:1")

	got := patched(t, pod, pin.Handle(context.Background(), podRequest(t, admissionv1.Create, pod)))

	assert.Equal(t, "registry.example/bot:1@"+imgs.signed, got.Spec.Volumes[0].Image.Reference)
	assert.JSONEq(t, `{"main":"`+sbomRef+`","volumes/main":"`+sbomRef+`"}`, got.Annotations[webhook.AnnotationSBOM])

	relabelled := got.DeepCopy()
	relabelled.Labels = map[string]string{"changed": "true"}
	again := patched(t, relabelled, pin.Handle(context.Background(), updateRequest(t, got, relabelled)))

	assert.JSONEq(t, got.Annotations[webhook.AnnotationSBOM], again.Annotations[webhook.AnnotationSBOM], "an update keeps both")
}

func TestImageHandler_JudgesAnImageVolumeAsAContainersImage(t *testing.T) {
	imgs := newImages(t)
	_, validate := imgs.handlers(t, imgs.policy(true))
	signed := withImageVolume(imagePod("mica-light", "registry.example/bot@"+imgs.signed), "data", "registry.example/bot@"+imgs.signed)
	unsigned := withImageVolume(imagePod("mica-light", "registry.example/bot@"+imgs.signed), "data", "registry.example/bare@"+imgs.bare)

	control := validate.Handle(context.Background(), podRequest(t, admissionv1.Create, signed))
	response := validate.Handle(context.Background(), podRequest(t, admissionv1.Create, unsigned))

	assert.True(t, control.Allowed)
	require.False(t, response.Allowed)
	assert.Contains(t, response.Result.Message, "spec.volumes[0].image.reference: no signature")

	_, lenient := imgs.handlers(t, imgs.policy(false))
	warned := lenient.Handle(context.Background(), podRequest(t, admissionv1.Create, unsigned))

	assert.True(t, warned.Allowed)
	require.Len(t, warned.Warnings, 1)
	assert.Contains(t, warned.Warnings[0], "spec.volumes[0].image.reference")
}

func applyPatch(t *testing.T, doc, ops []byte) []byte {
	t.Helper()
	patch, err := jsonpatch.DecodePatch(ops)
	require.NoError(t, err)
	out, err := patch.Apply(doc)
	require.NoError(t, err)
	return out
}
