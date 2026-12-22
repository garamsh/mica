package kube_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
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

// noCRD answers every read as an API server does for a kind it serves no resource of.
type noCRD struct{ client.Reader }

func (noCRD) Get(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	return &meta.NoKindMatchError{GroupKind: obj.GetObjectKind().GroupVersionKind().GroupKind()}
}

func TestReadTrustPolicy_AClusterWithoutTheCRDHasNoPolicy(t *testing.T) {
	spec, found, err := kube.NewReader(noCRD{}).ReadTrustPolicy(context.Background())

	require.NoError(t, err)
	assert.False(t, found)
	assert.Equal(t, workspaceapi.TrustPolicySpec{}, spec)
}

func TestReadTrustPolicy_AnotherFailureIsNotNoPolicy(t *testing.T) {
	_, _, err := kube.NewReader(failing{err: apierrors.NewForbidden(schema.GroupResource{Resource: "trustpolicies"}, "default", errors.New("denied"))}).ReadTrustPolicy(context.Background())

	require.Error(t, err, "a policy that cannot be read is not one that is absent")
}

type failing struct {
	client.Reader
	err error
}

func (f failing) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return f.err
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
