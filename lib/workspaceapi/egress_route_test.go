package workspaceapi_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/garamsh/mvmd/lib/workspaceapi"
)

func TestEgressRouteCRD_NamesTheGoTypesGroupVersionAndKinds(t *testing.T) {
	c := readCRD(t, "egressroutes.yaml")
	assert.Equal(t, workspaceapi.GroupVersion.Group, c.Spec.Group)
	assert.Equal(t, workspaceapi.GroupVersion.Version, c.Spec.Versions[0].Name)
	assert.Equal(t, "Cluster", c.Spec.Scope)
	assert.Equal(t, reflect.TypeFor[workspaceapi.EgressRoute]().Name(), c.Spec.Names.Kind)
	assert.Equal(t, reflect.TypeFor[workspaceapi.EgressRouteList]().Name(), c.Spec.Names.ListKind)
}

func TestEgressRouteCRD_SpecAndStatusSchemasHaveExactlyTheGoTypesFields(t *testing.T) {
	root := readCRD(t, "egressroutes.yaml").Spec.Versions[0].Schema.OpenAPIV3Schema
	spec, ok := root.Properties["spec"]
	require.True(t, ok, "the schema has no spec")
	compare(t, "spec", reflect.TypeFor[workspaceapi.EgressRouteSpec](), spec)
	status, ok := root.Properties["status"]
	require.True(t, ok, "the schema has no status")
	compare(t, "status", reflect.TypeFor[workspaceapi.EgressRouteStatus](), status)
}

func TestEgressRoute_DeepCopySharesNothing(t *testing.T) {
	r := &workspaceapi.EgressRoute{
		Spec: workspaceapi.EgressRouteSpec{
			Hosts:     []string{"api.anthropic.com"},
			LLM:       &workspaceapi.EgressRouteLLM{Provider: "anthropic", AllowedModels: []string{"claude-opus-5-5"}, Limits: &workspaceapi.EgressRouteLLMLimits{TokensPerDay: 10}},
			SecretRef: &workspaceapi.EgressRouteSecretRef{Name: "anthropic", Key: "key"},
		},
		Status: workspaceapi.EgressRouteStatus{Conditions: []metav1.Condition{{Type: workspaceapi.ConditionRouteReady, Status: metav1.ConditionTrue}}},
	}
	c := r.DeepCopy()
	require.Equal(t, r, c)
	c.Spec.Hosts[0] = "other"
	c.Spec.LLM.AllowedModels[0] = "other"
	c.Spec.LLM.Limits.TokensPerDay = 20
	c.Spec.SecretRef.Name = "other"
	c.Status.Conditions[0].Status = metav1.ConditionFalse
	assert.Equal(t, "api.anthropic.com", r.Spec.Hosts[0])
	assert.Equal(t, "claude-opus-5-5", r.Spec.LLM.AllowedModels[0])
	assert.EqualValues(t, 10, r.Spec.LLM.Limits.TokensPerDay)
	assert.Equal(t, "anthropic", r.Spec.SecretRef.Name)
	assert.Equal(t, metav1.ConditionTrue, r.Status.Conditions[0].Status)
}

func TestRoutePlaceholder_HoldsNoOtherRoutesPlaceholder(t *testing.T) {
	a, ab, abA := workspaceapi.RoutePlaceholder("a"), workspaceapi.RoutePlaceholder("ab"), workspaceapi.RoutePlaceholder("b-a")
	assert.False(t, strings.Contains(ab, a), "%s holds %s", ab, a)
	assert.False(t, strings.Contains(abA, a), "%s holds %s", abA, a)
	assert.Equal(t, "{sandbox-route:a}", a)
}
