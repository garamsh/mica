package imagecheck_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mvmd/controller/internal/imagecheck"
	"github.com/garamsh/mvmd/controller/internal/imagecheck/signtest"
	"github.com/garamsh/mvmd/lib/trust"
	"github.com/garamsh/mvmd/lib/workspaceapi"
)

// fakeRegistry answers an artifact, or an error, by the image's normalized name, and records the
// credentials it was given for registry.example.
type fakeRegistry struct {
	artifacts map[string]imagecheck.Artifact
	errs      map[string]error
	// wait blocks Inspect until its context ends.
	wait  bool
	creds []imagecheck.Credential
	calls int
}

func (r *fakeRegistry) Inspect(ctx context.Context, ref imagecheck.Reference, creds imagecheck.Credentials) (imagecheck.Artifact, error) {
	r.calls++
	if c, ok := creds.Lookup("registry.example"); ok {
		r.creds = append(r.creds, c)
	}
	if r.wait {
		<-ctx.Done()
		return imagecheck.Artifact{}, ctx.Err()
	}
	if err, ok := r.errs[ref.String()]; ok {
		return imagecheck.Artifact{}, err
	}
	a, ok := r.artifacts[ref.String()]
	if !ok {
		return imagecheck.Artifact{}, errors.New("manifest unknown")
	}
	return a, nil
}

type fakePolicy struct {
	spec  workspaceapi.TrustPolicySpec
	found bool
	err   error
}

func (p fakePolicy) ReadTrustPolicy(context.Context) (workspaceapi.TrustPolicySpec, bool, error) {
	return p.spec, p.found, p.err
}

type fakeSecrets struct {
	secrets []*corev1.Secret
	err     error
}

func (s fakeSecrets) ReadPullSecrets(context.Context, string, []string) ([]*corev1.Secret, error) {
	return s.secrets, s.err
}

// fixture is a registry holding registry.example/bot:1, whose manifest the trusted key signed and
// an SBOM refers to, registry.example/other:1, which another key signed, and
// registry.example/bare:1, which nobody signed, each also by its digest.
type fixture struct {
	trusted  signtest.Key
	registry *fakeRegistry
	digests  map[string]string
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	trusted, stranger := signtest.NewKey(t), signtest.NewKey(t)
	f := fixture{trusted: trusted, registry: &fakeRegistry{artifacts: map[string]imagecheck.Artifact{}}, digests: map[string]string{}}
	add := func(repo string, signer *signtest.Key, sbom string) {
		manifest := []byte(`{"schemaVersion":2,"repo":"` + repo + `"}`)
		a := imagecheck.Artifact{Digest: signtest.Digest(manifest), SBOM: sbom}
		if signer != nil {
			a.Signatures = []trust.Signature{{MediaType: trust.MediaTypeSigstoreBundle, Content: signer.Bundle(t, manifest)}}
		}
		f.registry.artifacts["registry.example/"+repo+":1"] = a
		f.registry.artifacts["registry.example/"+repo+"@"+a.Digest] = a
		f.digests[repo] = a.Digest
	}
	add("bot", &trusted, "registry.example/bot@sha256:"+repeat("b"))
	add("other", &stranger, "")
	add("bare", nil, "")
	return f
}

func repeat(s string) string {
	var out strings.Builder
	for range 64 {
		out.WriteString(s)
	}
	return out.String()
}

func (f fixture) checker(policy fakePolicy, secrets fakeSecrets) imagecheck.Checker {
	return imagecheck.NewChecker(policy, secrets, f.registry, time.Second, time.Now)
}

func (f fixture) policy(required bool) fakePolicy {
	return fakePolicy{found: true, spec: workspaceapi.TrustPolicySpec{
		RequireSignature: required,
		Cosign:           workspaceapi.CosignTrust{PublicKeys: []string{f.trusted.PEM}},
	}}
}

func image(name string) []imagecheck.Image {
	return []imagecheck.Image{{Path: "spec.containers[0].image", Container: "main", Name: name}}
}

func TestCheck_SignaturesAgainstTheRequirement(t *testing.T) {
	f := newFixture(t)
	tests := []struct {
		name     string
		image    string
		outcome  trust.Outcome
		required bool
		refusal  string
		warning  string
	}{
		{"a trusted signature, required", "registry.example/bot:1", trust.Verified, true, "names no digest", ""},
		{"a trusted signature, not required", "registry.example/bot:1", trust.Verified, false, "", ""},
		{"a wrong signature, required", "registry.example/other:1", trust.Untrusted, true, "no trusted signer signed", ""},
		{"a wrong signature, not required", "registry.example/other:1", trust.Untrusted, false, "", "is Untrusted"},
		{"no signature, required", "registry.example/bare:1", trust.Unsigned, true, "no signature refers to", ""},
		{"no signature, not required", "registry.example/bare:1", trust.Unsigned, false, "", "is Unsigned"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			report, err := f.checker(f.policy(tt.required), fakeSecrets{}).Check(context.Background(), "team-a", nil, image(tt.image))

			require.NoError(t, err)
			require.Len(t, report.Results, 1)
			assert.Equal(t, tt.outcome, report.Results[0].Verdict.Outcome)
			assertOneOrNone(t, tt.refusal, report.Refusals())
			assertOneOrNone(t, tt.warning, report.Warnings())
		})
	}
}

func assertOneOrNone(t *testing.T, want string, got []string) {
	t.Helper()
	if want == "" {
		assert.Empty(t, got)
		return
	}
	require.Len(t, got, 1)
	assert.Contains(t, got[0], want)
	assert.Contains(t, got[0], "spec.containers[0].image")
}

func TestCheck_AVerifiedTagIsPinnedToItsDigest(t *testing.T) {
	f := newFixture(t)

	report, err := f.checker(f.policy(true), fakeSecrets{}).Check(context.Background(), "team-a", nil, image("registry.example/bot:1"))

	require.NoError(t, err)
	res := report.Results[0]
	assert.Equal(t, "registry.example/bot:1@"+f.digests["bot"], res.Pinned())
	assert.Equal(t, "registry.example/bot@sha256:"+repeat("b"), res.Artifact.SBOM)
}

func TestCheck_AVerifiedDigestIsAllowedAndNotPinnedAgain(t *testing.T) {
	f := newFixture(t)
	name := "registry.example/bot:1@" + f.digests["bot"]

	report, err := f.checker(f.policy(true), fakeSecrets{}).Check(context.Background(), "team-a", nil, image(name))

	require.NoError(t, err)
	assert.Empty(t, report.Refusals())
	assert.Empty(t, report.Results[0].Pinned())
}

func TestCheck_AnUnverifiedTagIsNotPinned(t *testing.T) {
	f := newFixture(t)

	report, err := f.checker(f.policy(false), fakeSecrets{}).Check(context.Background(), "team-a", nil, image("registry.example/bare:1"))

	require.NoError(t, err)
	assert.Empty(t, report.Results[0].Pinned())
}

func TestCheck_ARegistryFailureRefusesOnlyWhenRequired(t *testing.T) {
	f := newFixture(t)
	f.registry.errs = map[string]error{"registry.example/down:1": errors.New("connection refused")}

	for _, required := range []bool{true, false} {
		report, err := f.checker(f.policy(required), fakeSecrets{}).Check(context.Background(), "team-a", nil, image("registry.example/down:1"))

		require.NoError(t, err)
		require.Error(t, report.Results[0].Err)
		if required {
			assertOneOrNone(t, "connection refused", report.Refusals())
		} else {
			assert.Empty(t, report.Refusals())
			assertOneOrNone(t, "connection refused", report.Warnings())
		}
	}
}

func TestCheck_ARegistryThatTakesTooLongCountsAsAFailure(t *testing.T) {
	f := newFixture(t)
	f.registry.wait = true
	checker := imagecheck.NewChecker(f.policy(true), fakeSecrets{}, f.registry, 50*time.Millisecond, time.Now)

	report, err := checker.Check(context.Background(), "team-a", nil, image("registry.example/bot:1"))

	require.NoError(t, err)
	assertOneOrNone(t, "ran out of time", report.Refusals())
}

func TestCheck_ARegistryAnsweringAnotherDigestIsAFailure(t *testing.T) {
	f := newFixture(t)
	wanted := "registry.example/bot@" + f.digests["other"]
	f.registry.artifacts[wanted] = f.registry.artifacts["registry.example/bot:1"]

	report, err := f.checker(f.policy(true), fakeSecrets{}).Check(context.Background(), "team-a", nil, image(wanted))

	require.NoError(t, err)
	assertOneOrNone(t, "the registry answered", report.Refusals())
}

func TestCheck_NoTrustPolicyRequiresNothingAndWarnsOfNothing(t *testing.T) {
	f := newFixture(t)

	report, err := f.checker(fakePolicy{}, fakeSecrets{}).Check(context.Background(), "team-a", nil, image("registry.example/bot:1"))

	require.NoError(t, err)
	assert.Equal(t, trust.Untrusted, report.Results[0].Verdict.Outcome, "no signer is trusted")
	assert.Empty(t, report.Refusals())
	assert.Empty(t, report.Warnings())
}

func TestCheck_AnUnreadableTrustPolicyFailsTheCheck(t *testing.T) {
	f := newFixture(t)

	_, err := f.checker(fakePolicy{err: errors.New("forbidden")}, fakeSecrets{}).Check(context.Background(), "team-a", nil, image("registry.example/bot:1"))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "read the TrustPolicy")
}

func TestCheck_UsesThePodsPullSecrets(t *testing.T) {
	f := newFixture(t)
	secrets := fakeSecrets{secrets: []*corev1.Secret{dockerConfigSecret("pull", `{"auths":{"registry.example":{"username":"robot","password":"s3cret"}}}`)}}

	_, err := f.checker(f.policy(false), secrets).Check(context.Background(), "team-a", []string{"pull"}, image("registry.example/bot:1"))

	require.NoError(t, err)
	assert.Equal(t, []imagecheck.Credential{{Username: "robot", Password: "s3cret"}}, f.registry.creds)
}

func TestCheck_AnUnreadablePullSecretIsAFailureNamingNoValue(t *testing.T) {
	f := newFixture(t)
	secrets := fakeSecrets{secrets: []*corev1.Secret{dockerConfigSecret("pull", `{"auths":{"registry.example":{"auth":"s3cret"}}}`)}}

	report, err := f.checker(f.policy(true), secrets).Check(context.Background(), "team-a", []string{"pull"}, image("registry.example/bot:1"))

	require.NoError(t, err)
	refusals := report.Refusals()
	assertOneOrNone(t, "secret pull", refusals)
	assert.NotContains(t, refusals[0], "s3cret")
	assert.Zero(t, f.registry.calls)
}

func TestCheck_OneImageInTwoContainersIsReadOnce(t *testing.T) {
	f := newFixture(t)
	images := []imagecheck.Image{
		{Path: "spec.containers[0].image", Container: "a", Name: "registry.example/bot:1"},
		{Path: "spec.containers[1].image", Container: "b", Name: "registry.example/bot:1"},
	}

	report, err := f.checker(f.policy(true), fakeSecrets{}).Check(context.Background(), "team-a", nil, images)

	require.NoError(t, err)
	assert.Equal(t, 1, f.registry.calls)
	require.Len(t, report.Results, 2)
	assert.Equal(t, "b", report.Results[1].Container)
	assert.Contains(t, report.Refusals()[1], "spec.containers[1].image")
}
