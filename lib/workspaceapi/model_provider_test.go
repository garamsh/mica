package workspaceapi_test

import (
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/garamsh/mica/lib/workspaceapi"
)

func TestModelProviderCRD_NamesTheGoTypesGroupVersionAndKinds(t *testing.T) {
	c := readCRD(t, "modelproviders.yaml")
	assert.Equal(t, workspaceapi.GroupVersion.Group, c.Spec.Group)
	assert.Equal(t, workspaceapi.GroupVersion.Version, c.Spec.Versions[0].Name)
	assert.Equal(t, "Cluster", c.Spec.Scope)
	assert.Equal(t, reflect.TypeFor[workspaceapi.ModelProvider]().Name(), c.Spec.Names.Kind)
	assert.Equal(t, reflect.TypeFor[workspaceapi.ModelProviderList]().Name(), c.Spec.Names.ListKind)
}

func TestModelProviderCRD_SpecAndStatusSchemasHaveExactlyTheGoTypesFields(t *testing.T) {
	root := readCRD(t, "modelproviders.yaml").Spec.Versions[0].Schema.OpenAPIV3Schema
	spec, ok := root.Properties["spec"]
	require.True(t, ok, "the schema has no spec")
	compare(t, "spec", reflect.TypeFor[workspaceapi.ModelProviderSpec](), spec)
	status, ok := root.Properties["status"]
	require.True(t, ok, "the schema has no status")
	compare(t, "status", reflect.TypeFor[workspaceapi.ModelProviderStatus](), status)
}

// The API server matches a pattern as Go's regexp does.
func TestModelProviderCRD_TakesABasePathInAPathPrefixsFormWithNoSlashAtTheEnd(t *testing.T) {
	root := readCRD(t, "modelproviders.yaml").Spec.Versions[0].Schema.OpenAPIV3Schema
	basePath := root.Properties["spec"].Properties["basePath"]
	assert.Equal(t, 1024, basePath.MaxLength)
	require.NotEmpty(t, basePath.Pattern)
	pattern := regexp.MustCompile(basePath.Pattern)
	for _, p := range []string{"/api", "/api/anthropic", "/a-b_c.d", "/.well-known", "/..x", "/...", "/a;v=1", "/;", "/a:b@c"} {
		assert.True(t, pattern.MatchString(p), p)
	}
	for _, p := range []string{
		"", "/", "api", "/api/", "//api", "/api//v1", "/.", "/..", "/api/.", "/api/../x", "/.;x", "/..;x",
		"/a b", "/a%2f", "/a?b", "/a#b", `/a\b`, "/é", "/a\n",
	} {
		assert.False(t, pattern.MatchString(p), "%q", p)
	}
}

func TestModelProviderCRD_TakesAKeyHeaderOfTheTwoNamesOnly(t *testing.T) {
	root := readCRD(t, "modelproviders.yaml").Spec.Versions[0].Schema.OpenAPIV3Schema
	assert.Equal(t, []string{"x-api-key", "authorization"}, root.Properties["spec"].Properties["keyHeader"].Enum)
}

func TestModelProviderCRD_TakesRemoteToolsOfAllowOrDenyOnly(t *testing.T) {
	root := readCRD(t, "modelproviders.yaml").Spec.Versions[0].Schema.OpenAPIV3Schema
	assert.Equal(t, []string{"allow", "deny"}, root.Properties["spec"].Properties["remoteTools"].Enum)
}

// A provider names one host, never the names below one.
func TestModelProviderCRD_TakesOneHostWithNoWildcard(t *testing.T) {
	root := readCRD(t, "modelproviders.yaml").Spec.Versions[0].Schema.OpenAPIV3Schema
	spec := root.Properties["spec"]
	assert.Equal(t, []string{"provider", "host", "secretRef", "allowedModels"}, spec.Required)
	require.NotEmpty(t, spec.Properties["host"].Pattern)
	pattern := regexp.MustCompile(spec.Properties["host"].Pattern)
	for _, h := range []string{"api.anthropic.com", "models.example:8443", "gateway"} {
		assert.True(t, pattern.MatchString(h), h)
	}
	for _, h := range []string{"", "*.anthropic.com", "api.anthropic.com/v1", "https://api.anthropic.com", "API.anthropic.com", "a.example,b.example"} {
		assert.False(t, pattern.MatchString(h), "%q", h)
	}
}

func TestModelProvider_DeepCopySharesNothing(t *testing.T) {
	p := &workspaceapi.ModelProvider{
		Spec: workspaceapi.ModelProviderSpec{
			Provider: "anthropic", Host: "api.anthropic.com", AllowedModels: []string{"claude-opus-5-5"},
			SecretRef: workspaceapi.ModelProviderSecretRef{Name: "anthropic", Key: "key"},
		},
		Status: workspaceapi.ModelProviderStatus{Conditions: []metav1.Condition{{Type: workspaceapi.ConditionModelProviderReady, Status: metav1.ConditionTrue}}},
	}
	c := p.DeepCopy()
	require.Equal(t, p, c)
	c.Spec.AllowedModels[0] = "other"
	c.Spec.SecretRef.Name = "other"
	c.Status.Conditions[0].Status = metav1.ConditionFalse
	assert.Equal(t, "claude-opus-5-5", p.Spec.AllowedModels[0])
	assert.Equal(t, "anthropic", p.Spec.SecretRef.Name)
	assert.Equal(t, metav1.ConditionTrue, p.Status.Conditions[0].Status)
}

func TestRoutePlaceholder_HoldsNoOtherProvidersPlaceholder(t *testing.T) {
	a, ab, abA := workspaceapi.RoutePlaceholder("a"), workspaceapi.RoutePlaceholder("ab"), workspaceapi.RoutePlaceholder("b-a")
	assert.False(t, strings.Contains(ab, a), "%s holds %s", ab, a)
	assert.False(t, strings.Contains(abA, a), "%s holds %s", abA, a)
	assert.Equal(t, "{sandbox-route:a}", a)
}
