package workspaceapi_test

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/workspaceapi"
)

func TestEgressPolicyCRD_NamesTheGoTypesGroupVersionAndKinds(t *testing.T) {
	c := readCRD(t, "egresspolicies.yaml")
	assert.Equal(t, workspaceapi.GroupVersion.Group, c.Spec.Group)
	assert.Equal(t, workspaceapi.GroupVersion.Version, c.Spec.Versions[0].Name)
	assert.Equal(t, "Namespaced", c.Spec.Scope)
	assert.Equal(t, reflect.TypeFor[workspaceapi.EgressPolicy]().Name(), c.Spec.Names.Kind)
	assert.Equal(t, reflect.TypeFor[workspaceapi.EgressPolicyList]().Name(), c.Spec.Names.ListKind)
}

func TestEgressPolicyCRD_SpecSchemaHasExactlyTheGoTypesFields(t *testing.T) {
	root := readCRD(t, "egresspolicies.yaml").Spec.Versions[0].Schema.OpenAPIV3Schema
	spec, ok := root.Properties["spec"]
	require.True(t, ok, "the schema has no spec")
	compare(t, "spec", reflect.TypeFor[workspaceapi.EgressPolicySpec](), spec)
}

func TestEgressPolicy_DeepCopySharesNoSlice(t *testing.T) {
	p := &workspaceapi.EgressPolicy{Spec: workspaceapi.EgressPolicySpec{Hosts: []string{"example.org"}, Routes: []string{"anthropic"}}}
	c := p.DeepCopy()
	require.Equal(t, p, c)
	c.Spec.Hosts[0] = "other"
	c.Spec.Routes[0] = "other"
	assert.Equal(t, "example.org", p.Spec.Hosts[0])
	assert.Equal(t, "anthropic", p.Spec.Routes[0])
}
