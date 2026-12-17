package kube_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/garamsh/mvmd/controller/internal/imagecheck/kube"
	"github.com/garamsh/mvmd/lib/workspaceapi"
)

func reader(t *testing.T, objects ...client.Object) kube.Reader {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workspaceapi.AddToScheme(scheme))
	return kube.NewReader(fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build())
}

func TestReadTrustPolicy_ReadsTheOneNamedDefault(t *testing.T) {
	r := reader(t,
		&workspaceapi.TrustPolicy{ObjectMeta: metav1.ObjectMeta{Name: "default"}, Spec: workspaceapi.TrustPolicySpec{RequireSignature: true}},
		&workspaceapi.TrustPolicy{ObjectMeta: metav1.ObjectMeta{Name: "other"}},
	)

	spec, found, err := r.ReadTrustPolicy(context.Background())

	require.NoError(t, err)
	assert.True(t, found)
	assert.True(t, spec.RequireSignature)
}

func TestReadTrustPolicy_NoneIsNoPolicy(t *testing.T) {
	spec, found, err := reader(t).ReadTrustPolicy(context.Background())

	require.NoError(t, err)
	assert.False(t, found)
	assert.Equal(t, workspaceapi.TrustPolicySpec{}, spec)
}

func TestReadPullSecrets_LeavesOutAMissingSecretAndOtherNamespaces(t *testing.T) {
	r := reader(t,
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "pull"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "team-b", Name: "elsewhere"}},
	)

	secrets, err := r.ReadPullSecrets(context.Background(), "team-a", []string{"missing", "pull", "elsewhere"})

	require.NoError(t, err)
	require.Len(t, secrets, 1)
	assert.Equal(t, "pull", secrets[0].Name)
}
