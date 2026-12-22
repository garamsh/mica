package workspaceapi_test

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/garamsh/mvmd/lib/workspaceapi"
)

func TestSandboxSnapshotCRD_NamesTheGoTypesGroupVersionAndKinds(t *testing.T) {
	c := readCRD(t, "sandboxsnapshots.yaml")
	assert.Equal(t, workspaceapi.GroupVersion.Group, c.Spec.Group)
	assert.Equal(t, workspaceapi.GroupVersion.Version, c.Spec.Versions[0].Name)
	assert.Equal(t, "Namespaced", c.Spec.Scope)
	assert.Equal(t, reflect.TypeFor[workspaceapi.SandboxSnapshot]().Name(), c.Spec.Names.Kind)
	assert.Equal(t, reflect.TypeFor[workspaceapi.SandboxSnapshotList]().Name(), c.Spec.Names.ListKind)
}

func TestSandboxSnapshotCRD_SchemaHasExactlyTheGoTypesFields(t *testing.T) {
	root := readCRD(t, "sandboxsnapshots.yaml").Spec.Versions[0].Schema.OpenAPIV3Schema
	for name, goType := range map[string]reflect.Type{
		"spec":   reflect.TypeFor[workspaceapi.SandboxSnapshotSpec](),
		"status": reflect.TypeFor[workspaceapi.SandboxSnapshotStatus](),
	} {
		s, ok := root.Properties[name]
		require.True(t, ok, "the schema has no %s", name)
		compare(t, name, goType, s)
	}
}

func TestSandboxSnapshot_ReadyNeedsTheConditionAndADigest(t *testing.T) {
	ready := metav1.Condition{Type: workspaceapi.ConditionReady, Status: metav1.ConditionTrue, Reason: workspaceapi.ReasonTaken}
	s := &workspaceapi.SandboxSnapshot{}
	assert.False(t, s.Ready(), "no condition")
	s.Status.Conditions = []metav1.Condition{ready}
	assert.False(t, s.Ready(), "no digest")
	s.Status.Digest = "sha256:aa"
	assert.True(t, s.Ready())
	s.Status.Conditions[0].Status = metav1.ConditionFalse
	assert.False(t, s.Ready())
}

func TestSandboxSnapshot_DeepCopySharesNothing(t *testing.T) {
	at := metav1.Now()
	s := &workspaceapi.SandboxSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "snap", Finalizers: []string{workspaceapi.SnapshotFinalizer}},
		Spec:       workspaceapi.SandboxSnapshotSpec{SandboxName: "bot"},
		Status:     workspaceapi.SandboxSnapshotStatus{TakenAt: &at, Conditions: []metav1.Condition{{Type: workspaceapi.ConditionReady, Reason: "a"}}},
	}
	c := s.DeepCopy()
	require.Equal(t, s, c)
	c.Finalizers[0] = "other"
	c.Status.Conditions[0].Reason = "b"
	c.Status.TakenAt.Time = at.Add(1)
	assert.Equal(t, workspaceapi.SnapshotFinalizer, s.Finalizers[0])
	assert.Equal(t, "a", s.Status.Conditions[0].Reason)
	assert.Equal(t, at, *s.Status.TakenAt)
	assert.True(t, s.HasFinalizer())
}

func TestAddToScheme_RegistersTheSandboxSnapshot(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, workspaceapi.AddToScheme(scheme))
	for _, obj := range []runtime.Object{&workspaceapi.SandboxSnapshot{}, &workspaceapi.SandboxSnapshotList{}} {
		gvks, _, err := scheme.ObjectKinds(obj)
		require.NoError(t, err)
		assert.Equal(t, workspaceapi.GroupVersion, gvks[0].GroupVersion())
	}
}
