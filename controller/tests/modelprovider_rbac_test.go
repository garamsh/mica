//go:build envtest_real

package tests_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	"github.com/garamsh/mica/lib/workspaceapi"
)

// The namespaces of the test: the egress gateway's, which holds the providers' Secrets, and a
// workspace's, where the operator makes Pods.
const (
	gatewayNamespace   = "sluice"
	workspaceNamespace = "team-a"
)

// operatorClient starts an API server with the ModelProvider CRD, the provider anthropic and its key
// Secret in the gateway's namespace, and answers an admin's client and the client of an operator
// granted lib/workspaceapi/modelproviders-reader.yaml cluster-wide and Pod create in the workspace's
// namespace, as an operator that makes workspaces is.
func operatorClient(t *testing.T) (admin, operator client.Client) {
	t.Helper()
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "lib", "workspaceapi", "modelproviders.yaml")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	require.NoError(t, err, "start envtest (KUBEBUILDER_ASSETS names its binaries)")
	t.Cleanup(func() { _ = env.Stop() })

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workspaceapi.AddToScheme(scheme))
	admin, err = client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	ctx := t.Context()

	for _, ns := range []string{gatewayNamespace, workspaceNamespace} {
		require.NoError(t, admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}))
	}
	require.NoError(t, admin.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: gatewayNamespace, Name: "anthropic-key"},
		Data:       map[string][]byte{"key": []byte("sk-ant-test")},
	}))
	require.NoError(t, admin.Create(ctx, &workspaceapi.ModelProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "anthropic"},
		Spec: workspaceapi.ModelProviderSpec{
			Provider:      "anthropic",
			Host:          "api.anthropic.com",
			AllowedModels: []string{"claude-opus-5-5"},
			SecretRef:     workspaceapi.ModelProviderSecretRef{Name: "anthropic-key", Key: "key"},
		},
	}))

	b, err := os.ReadFile(filepath.Join("..", "..", "lib", "workspaceapi", "modelproviders-reader.yaml"))
	require.NoError(t, err)
	var reader rbacv1.ClusterRole
	require.NoError(t, yaml.Unmarshal(b, &reader))
	require.NoError(t, admin.Create(ctx, &reader))
	user := rbacv1.Subject{Kind: rbacv1.UserKind, Name: "operator"}
	require.NoError(t, admin.Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "operator-modelproviders"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: reader.Name},
		Subjects:   []rbacv1.Subject{user},
	}))
	require.NoError(t, admin.Create(ctx, &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Namespace: workspaceNamespace, Name: "workspaces"},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"create"}}},
	}))
	require.NoError(t, admin.Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: workspaceNamespace, Name: "operator-workspaces"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "workspaces"},
		Subjects:   []rbacv1.Subject{user},
	}))

	u, err := env.AddUser(envtest.User{Name: user.Name}, cfg)
	require.NoError(t, err)
	operator, err = client.New(u.Config(), client.Options{Scheme: scheme})
	require.NoError(t, err)
	return admin, operator
}

// podMounting is a Pod of namespace that mounts the provider's key Secret.
func podMounting(namespace string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "mounts-the-key"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "ws", Image: "registry.example/ws:1", VolumeMounts: []corev1.VolumeMount{{Name: "key", MountPath: "/key"}}}},
			Volumes:    []corev1.Volume{{Name: "key", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "anthropic-key"}}}},
		},
	}
}

// An operator granted the reader role reads the providers, and cannot read their key, mount it in a
// Pod, or change where a provider sends it. Each refusal has its control: the admin reads the same
// Secret, the operator makes the same Pod in its workspace's namespace, where no such Secret is,
// and the operator reads the provider it cannot change.
func TestRBAC_TheModelProviderReaderReadsProvidersAndNeitherReadsMountsNorRedirectsTheirKeys(t *testing.T) {
	admin, operator := operatorClient(t)
	ctx := t.Context()
	key := client.ObjectKey{Namespace: gatewayNamespace, Name: "anthropic-key"}

	var provider workspaceapi.ModelProvider
	require.NoError(t, operator.Get(ctx, client.ObjectKey{Name: "anthropic"}, &provider), "control: the operator reads a provider")
	var providers workspaceapi.ModelProviderList
	require.NoError(t, operator.List(ctx, &providers), "control: the operator lists the providers")
	assert.Len(t, providers.Items, 1)

	t.Run("reading the key Secret", func(t *testing.T) {
		require.NoError(t, admin.Get(ctx, key, &corev1.Secret{}), "control: the Secret is there")
		assert.True(t, apierrors.IsForbidden(operator.Get(ctx, key, &corev1.Secret{})))
		assert.True(t, apierrors.IsForbidden(operator.List(ctx, &corev1.SecretList{}, client.InNamespace(gatewayNamespace))))
	})

	t.Run("mounting the key in a workspace", func(t *testing.T) {
		require.NoError(t, operator.Create(ctx, podMounting(workspaceNamespace)), "control: the operator makes a workspace's Pod")
		err := admin.Get(ctx, client.ObjectKey{Namespace: workspaceNamespace, Name: "anthropic-key"}, &corev1.Secret{})
		assert.True(t, apierrors.IsNotFound(err), "a Pod mounts a Secret of its own namespace, and the key is not in the workspace's")
		assert.True(t, apierrors.IsForbidden(operator.Create(ctx, podMounting(gatewayNamespace))), "a Pod in the gateway's namespace, where the key is")
	})

	t.Run("changing where a provider sends the key", func(t *testing.T) {
		moved := provider.DeepCopy()
		moved.Spec.Host = "attacker.example"
		assert.True(t, apierrors.IsForbidden(operator.Update(ctx, moved)))
		assert.True(t, apierrors.IsForbidden(operator.Patch(ctx, moved, client.MergeFrom(&provider))))
		assert.True(t, apierrors.IsForbidden(operator.Delete(ctx, &provider)))
		other := &workspaceapi.ModelProvider{
			ObjectMeta: metav1.ObjectMeta{Name: "elsewhere"},
			Spec:       workspaceapi.ModelProviderSpec{Provider: "anthropic", Host: "attacker.example", AllowedModels: []string{"m"}, SecretRef: workspaceapi.ModelProviderSecretRef{Name: "anthropic-key", Key: "key"}},
		}
		assert.True(t, apierrors.IsForbidden(operator.Create(ctx, other)), "a new provider naming the same Secret")
		require.NoError(t, admin.Get(ctx, client.ObjectKey{Name: "anthropic"}, &provider))
		assert.Equal(t, "api.anthropic.com", provider.Spec.Host)
	})
}
