package workspaceapi_test

import (
	"reflect"
	"regexp"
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

// The API server takes an address with its port in the canonical form and refuses the others its
// pattern can tell apart. What the pattern lets through the node agent reads again (ADR 0263).
func TestEgressPolicyCRD_TakesAnAddressWithItsPort(t *testing.T) {
	spec := readCRD(t, "egresspolicies.yaml").Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	connection := spec.Properties["connections"].Items.Properties["hosts"]
	for name, pattern := range map[string]string{"spec.hosts": spec.Properties["hosts"].Items.Pattern, "spec.connections[].hosts": connection.Items.Pattern} {
		re := regexp.MustCompile(pattern)
		for _, host := range []string{"192.0.2.7:7443", "[2001:db8::7]:7443", "[fd12::7]:443"} {
			assert.True(t, re.MatchString(host), "%s takes %s", name, host)
		}
		for _, host := range []string{"2001:db8::7", "2001:db8::7:7443", "[2001:db8::7]", "[2001:DB8::7]:7443", "*.[2001:db8::7]:7443", "[2001:db8::7]:0", "[2001:db8::/32]:443", "[example.org]:443"} {
			assert.False(t, re.MatchString(host), "%s refuses %s", name, host)
		}
	}
}
