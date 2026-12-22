package node

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// fakePullSecrets holds Secrets by "namespace/name"; err fails every read.
type fakePullSecrets struct {
	secrets map[string]PullSecret
	err     error
}

func (f *fakePullSecrets) PullSecret(_ context.Context, namespace, name string) (PullSecret, error) {
	if f.err != nil {
		return PullSecret{}, f.err
	}
	s, ok := f.secrets[namespace+"/"+name]
	if !ok {
		return PullSecret{}, ErrPullSecretNotFound
	}
	return s, nil
}

func dockerConfigJSON(auths string) PullSecret {
	return PullSecret{Type: corev1.SecretTypeDockerConfigJson, Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":` + auths + `}`)}}
}

// A dockerconfigjson or dockercfg Secret's entry for the image's registry is
// read by the host of its key, whatever its scheme, path or case, as a
// username and password, a base64 auth or an identity token; Docker Hub's
// names are one.
func TestACredentialIsReadByTheRegistryHostOfItsKey(t *testing.T) {
	auth := base64.StdEncoding.EncodeToString([]byte("bob:s3cret"))
	for name, tc := range map[string]struct {
		secret   PullSecret
		host     string
		username string
		password string
		token    string
	}{
		"a user and password":     {dockerConfigJSON(`{"registry.example":{"username":"u","password":"p"}}`), "registry.example", "u", "p", ""},
		"a scheme and a slash":    {dockerConfigJSON(`{"https://Registry.Example/":{"username":"u","password":"p"}}`), "registry.example", "u", "p", ""},
		"a port":                  {dockerConfigJSON(`{"registry.example:5000":{"username":"u","password":"p"}}`), "registry.example:5000", "u", "p", ""},
		"an auth":                 {dockerConfigJSON(`{"registry.example":{"auth":"` + auth + `"}}`), "registry.example", "bob", "s3cret", ""},
		"an identity token":       {dockerConfigJSON(`{"registry.example":{"identitytoken":"tok"}}`), "registry.example", "", "", "tok"},
		"Docker Hub by its URL":   {dockerConfigJSON(`{"https://index.docker.io/v1/":{"username":"u","password":"p"}}`), "index.docker.io", "u", "p", ""},
		"Docker Hub as docker.io": {dockerConfigJSON(`{"docker.io":{"username":"u","password":"p"}}`), "index.docker.io", "u", "p", ""},
		"a dockercfg":             {PullSecret{Type: corev1.SecretTypeDockercfg, Data: map[string][]byte{corev1.DockerConfigKey: []byte(`{"registry.example":{"username":"u","password":"p"}}`)}}, "registry.example", "u", "p", ""},
	} {
		got, _ := credentialFor(tc.secret, tc.host, "")
		require.NotNil(t, got, name)
		assert.Equal(t, tc.username, got.GetUsername(), name)
		assert.Equal(t, tc.password, got.GetPassword(), name)
		assert.Equal(t, tc.token, got.GetIdentityToken(), name)
	}
	for name, tc := range map[string]struct {
		secret PullSecret
		host   string
	}{
		"another registry":     {dockerConfigJSON(`{"registry.example":{"username":"u","password":"p"}}`), "other.example"},
		"another port":         {dockerConfigJSON(`{"registry.example:5000":{"username":"u","password":"p"}}`), "registry.example"},
		"a prefix of the host": {dockerConfigJSON(`{"registry.example":{"username":"u","password":"p"}}`), "registry.example.evil"},
		"no password":          {dockerConfigJSON(`{"registry.example":{"username":"u"}}`), "registry.example"},
		"another type":         {PullSecret{Type: corev1.SecretTypeOpaque, Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"registry.example":{"username":"u","password":"p"}}}`)}}, "registry.example"},
		"unreadable":           {PullSecret{Type: corev1.SecretTypeDockerConfigJson, Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{`)}}, "registry.example"},
	} {
		got, _ := credentialFor(tc.secret, tc.host, "")
		assert.Nil(t, got, name)
	}
}

// The credential is chosen as the kubelet's keyring does: of the keys that
// name the image's host (exactly or as a glob) and a path prefix of its
// repository, the longest path wins, across all the Pod's secrets.
func TestACredentialIsChosenByHostAndLongestPathPrefix(t *testing.T) {
	cred := func(u string) string { return `{"username":"` + u + `","password":"p"}` }
	for name, tc := range map[string]struct {
		secrets []PullSecret
		image   string
		want    string // username, "" for none
	}{
		"the secret of the image's path": {[]PullSecret{
			dockerConfigJSON(`{"ghcr.io/org-a":` + cred("a") + `}`),
			dockerConfigJSON(`{"ghcr.io/org-b":` + cred("b") + `}`),
		}, "ghcr.io/org-b/app", "b"},
		"the other path's secret": {[]PullSecret{
			dockerConfigJSON(`{"ghcr.io/org-a":` + cred("a") + `}`),
			dockerConfigJSON(`{"ghcr.io/org-b":` + cred("b") + `}`),
		}, "ghcr.io/org-a/app", "a"},
		"no secret of this path": {[]PullSecret{
			dockerConfigJSON(`{"ghcr.io/org-a":` + cred("a") + `}`),
		}, "ghcr.io/org-b/app", ""},
		"a path is a whole component": {[]PullSecret{
			dockerConfigJSON(`{"ghcr.io/org":` + cred("a") + `}`),
		}, "ghcr.io/organ/app", ""},
		"the longer path beats the bare host, in any order": {[]PullSecret{
			dockerConfigJSON(`{"ghcr.io/org-a/app":` + cred("long") + `}`),
			dockerConfigJSON(`{"ghcr.io":` + cred("bare") + `}`),
		}, "ghcr.io/org-a/app", "long"},
		"the longer path beats the bare host listed first": {[]PullSecret{
			dockerConfigJSON(`{"ghcr.io":` + cred("bare") + `}`),
			dockerConfigJSON(`{"ghcr.io/org-a/app":` + cred("long") + `}`),
		}, "ghcr.io/org-a/app", "long"},
		"the bare host serves a path no longer key names": {[]PullSecret{
			dockerConfigJSON(`{"ghcr.io/org-a/app":` + cred("long") + `}`),
			dockerConfigJSON(`{"ghcr.io":` + cred("bare") + `}`),
		}, "ghcr.io/org-b/app", "bare"},
		"a glob host": {[]PullSecret{
			dockerConfigJSON(`{"*.example.com":` + cred("glob") + `}`),
		}, "eu.example.com/ws", "glob"},
		"a glob stands for one label": {[]PullSecret{
			dockerConfigJSON(`{"*.example.com":` + cred("glob") + `}`),
		}, "a.b.example.com/ws", ""},
		"an exact host beats a glob": {[]PullSecret{
			dockerConfigJSON(`{"*.example.com":` + cred("glob") + `}`),
			dockerConfigJSON(`{"eu.example.com":` + cred("exact") + `}`),
		}, "eu.example.com/ws", "exact"},
		"Docker Hub's path": {[]PullSecret{
			dockerConfigJSON(`{"docker.io/library":` + cred("lib") + `}`),
		}, "library/ubuntu", "lib"},
	} {
		host, path := imageRef(tc.image)
		fake := &fakePullSecrets{secrets: map[string]PullSecret{}}
		p := pod{Namespace: "ns", Name: "p"}
		var refs []corev1.LocalObjectReference
		for i, sec := range tc.secrets {
			n := string(rune('a' + i))
			fake.secrets["ns/"+n] = sec
			refs = append(refs, corev1.LocalObjectReference{Name: n})
		}
		sh := &Shim{pullSecrets: fake, pods: &fakePods{pods: map[string]Pod{"ns/p": {Spec: corev1.PodSpec{ImagePullSecrets: refs}}}}}
		got, err := sh.registryCredentials(context.Background(), p, host, path)
		require.NoError(t, err, name)
		if tc.want == "" {
			assert.Empty(t, got, name)
			continue
		}
		require.NotNil(t, got[host], name)
		assert.Equal(t, tc.want, got[host].GetUsername(), name)
	}
}

func TestAnImageHostIsItsFirstComponentOrDockerHub(t *testing.T) {
	for repository, want := range map[string]string{
		"registry.example/ws/base":      "registry.example",
		"Registry.Example:5000/ws/base": "registry.example:5000",
		"localhost/ws":                  "localhost",
		"library/ubuntu":                "index.docker.io",
		"ubuntu":                        "index.docker.io",
		"docker.io/library/ubuntu":      "index.docker.io",
	} {
		assert.Equal(t, want, imageHost(repository), repository)
	}
}

// A container's image is pulled with the credential of its Pod's image pull
// secrets (the ServiceAccount's are the Pod's by admission), for the image's registry alone, and
// without when no secret holds one or one cannot be read; nothing of a
// credential is logged.
func TestAPodsImagePullCarriesItsPullSecretsCredential(t *testing.T) {
	var logged bytes.Buffer
	for name, tc := range map[string]struct {
		pod     func(*Pod)
		secrets *fakePullSecrets
		want    map[string]string
	}{
		"the Pod's own secret": {func(p *Pod) { p.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "own"}} },
			&fakePullSecrets{secrets: map[string]PullSecret{"team-a/own": dockerConfigJSON(`{"https://registry.example/":{"username":"u","password":"hunter2-own"},"other.example":{"username":"x","password":"hunter2-other"}}`)}},
			map[string]string{"registry.example": "hunter2-own"}},
		"the first secret that holds one": {func(p *Pod) { p.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "own"}, {Name: "acct"}} },
			&fakePullSecrets{secrets: map[string]PullSecret{
				"team-a/own":  dockerConfigJSON(`{"registry.example":{"username":"u","password":"hunter2-own"}}`),
				"team-a/acct": dockerConfigJSON(`{"registry.example":{"username":"u","password":"hunter2-acct"}}`)}},
			map[string]string{"registry.example": "hunter2-own"}},
		"a secret that is not held": {func(p *Pod) { p.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "gone"}} }, &fakePullSecrets{}, nil},
		"none for the registry": {func(p *Pod) { p.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "own"}} },
			&fakePullSecrets{secrets: map[string]PullSecret{"team-a/own": dockerConfigJSON(`{"other.example":{"username":"x","password":"hunter2-other"}}`)}}, nil},
		"a secret that cannot be read": {func(p *Pod) { p.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "own"}} },
			&fakePullSecrets{err: assert.AnError}, nil},
	} {
		logged.Reset()
		rt := newFakeRuntime()
		_, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
		shim.log = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug}))
		cluster := newFakeCluster(map[string]*Pod{})
		require.NoError(t, shim.SetMachineSizing(DefaultMachineDefaults, cluster))
		pod := podWithMemory("uid-1", "1Gi")
		tc.pod(pod)
		cluster.mu.Lock()
		cluster.pods["team-a/ws-1"] = pod
		cluster.mu.Unlock()
		shim.SetPullSecrets(tc.secrets)

		startPodNamed(t, shim, "sb-1", "c-1", "ws-1", "uid-1")
		rt.mu.Lock()
		creds := rt.pullCreds
		rt.mu.Unlock()
		require.NotEmpty(t, creds, name)
		for _, c := range creds {
			got := map[string]string{}
			for host, cred := range c {
				got[host] = cred.GetPassword()
			}
			if tc.want == nil {
				assert.Empty(t, got, name)
			} else {
				assert.Equal(t, tc.want, got, name)
			}
		}
		assert.NotContains(t, logged.String(), "hunter2", name+": a credential is never logged")
	}
}

// An image volume's pull carries the Pod's credential for the volume image's
// registry, and a registry the secret holds none for is pulled anonymously.
func TestAnImageVolumesPullCarriesItsRegistrysCredential(t *testing.T) {
	pod := fourContainerPod()
	pod.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "own"}}
	pod.Spec.Volumes = []corev1.Volume{
		{Name: "data", VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{Reference: "data.example/data/set@" + testDigest}}},
		{Name: "open", VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{Reference: "open.example/data/set@" + testDigest}}},
	}
	rt, shim, api := podMachineFixture(t, pod)
	shim.SetPullSecrets(&fakePullSecrets{secrets: map[string]PullSecret{"team-a/own": dockerConfigJSON(`{"data.example":{"username":"u","password":"p"}}`)}})
	_, err := api.Create(t.Context(), &v1alpha1.CreateRequest{ContainerId: "sb-1", SandboxId: "sb-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	require.NoError(t, err)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	require.Len(t, rt.pulled, 2)
	for i, ref := range rt.pulled {
		if ref.GetRepository() == "data.example/data/set" {
			assert.Equal(t, "p", rt.pullCreds[i]["data.example"].GetPassword())
		} else {
			assert.Empty(t, rt.pullCreds[i], "another registry gets none")
		}
	}
}

// A node agent with no kubelet identity refuses the pull of a Pod that names
// an image pull secret, as a failed precondition that says why, and pulls a
// Pod that names none, as before.
func TestWithNoKubeletIdentityAPodWithAPullSecretIsRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		secrets []corev1.LocalObjectReference
		refused bool
	}{
		"a Pod that names a secret": {[]corev1.LocalObjectReference{{Name: "own"}}, true},
		"a Pod that names none":     {nil, false},
	} {
		rt := newFakeRuntime()
		_, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
		cluster := newFakeCluster(map[string]*Pod{})
		require.NoError(t, shim.SetMachineSizing(DefaultMachineDefaults, cluster))
		pod := podWithMemory("uid-1", "1Gi")
		pod.Spec.ImagePullSecrets = tc.secrets
		cluster.mu.Lock()
		cluster.pods["team-a/ws-1"] = pod
		cluster.mu.Unlock()
		shim.SetPullSecrets(NoPullIdentity{Cause: errors.New("no kubeconfig at /etc/kubernetes/kubeconfig-kubelet")})

		ctx := t.Context()
		spec := []byte(testSpec)
		_, err := shim.Create(ctx, &v1alpha1.CreateRequest{ContainerId: "sb-1", SandboxId: "sb-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: spec})
		require.NoError(t, err, name)
		_, err = shim.Start(ctx, &v1alpha1.StartRequest{ContainerId: "sb-1"})
		require.NoError(t, err, name)
		_, err = shim.Create(ctx, &v1alpha1.CreateRequest{ContainerId: "c-1", SandboxId: "sb-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: spec})
		if !tc.refused {
			require.NoError(t, err, name+": the control: a Pod with no pull secret pulls")
			continue
		}
		require.Error(t, err, name)
		assert.Equal(t, codes.FailedPrecondition, status.Code(err), name)
		assert.Contains(t, err.Error(), "no kubelet identity", name)
		assert.Contains(t, err.Error(), "no kubeconfig at /etc/kubernetes/kubeconfig-kubelet", name, "the cause is said")
		assert.NotContains(t, rt.callsMade(), "PullImage registry.example/ws/base@"+testDigest, name+": nothing was pulled")
	}
}

// The Machine a template pass boots outside any Pod pulls its containers'
// images with the credential of the Pod the template was made from, as that
// Pod's own pulls do (the control, in the same test).
func TestATemplatePullCarriesTheCredentialsOfThePodItWasMadeFrom(t *testing.T) {
	rt := newFakeRuntime()
	_, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	cluster := newFakeCluster(map[string]*Pod{})
	require.NoError(t, shim.SetMachineSizing(DefaultMachineDefaults, cluster))
	pod := podWithMemory("uid-1", "1Gi")
	pod.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "own"}}
	cluster.mu.Lock()
	cluster.pods["team-a/ws-1"] = pod
	cluster.mu.Unlock()
	shim.SetPullSecrets(&fakePullSecrets{secrets: map[string]PullSecret{"team-a/own": dockerConfigJSON(`{"registry.example":{"username":"u","password":"hunter2-own"}}`)}})
	sandboxes := &fakeSandboxes{objects: map[nodeapi.Sandbox]*SandboxObject{
		{Namespace: "team-a", Name: "ws-1"}: {ResourceVersion: "1", Annotations: map[string]string{annotationTemplateRef: "base"}},
	}}
	templates := NewTemplates(shim, sandboxes, fakeTemplates{map[string]string{workspaceapi.AnnotationTemplateSnapshot: "true"}}, TemplateOptions{}, slog.New(slog.DiscardHandler))

	startPodNamed(t, shim, "sb-1", "c-1", "ws-1", "uid-1")
	rt.mu.Lock()
	podPulls := len(rt.pulled)
	rt.mu.Unlock()
	require.NotZero(t, podPulls)
	templates.pass(t.Context())
	require.Len(t, shim.recs.Templates, 1)

	rt.mu.Lock()
	defer rt.mu.Unlock()
	require.Greater(t, len(rt.pulled), podPulls, "the template's Machine pulled its images")
	for i := range rt.pulled {
		require.Contains(t, rt.pullCreds[i], "registry.example", "pull %d (%s)", i, rt.pulled[i].GetRepository())
		assert.Equal(t, "hunter2-own", rt.pullCreds[i]["registry.example"].GetPassword(), "pull %d, the Pod's own and the template's alike", i)
	}
}
