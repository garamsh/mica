package workspaceapi_test

import (
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/garamsh/mica/lib/workspaceapi"
)

// schema is the part of an OpenAPI schema the comparison reads.
type schema struct {
	Type       string            `json:"type"`
	Properties map[string]schema `json:"properties"`
	Items      *schema           `json:"items"`
	MaxLength  int               `json:"maxLength"`
	Pattern    string            `json:"pattern"`
	Enum       []string          `json:"enum"`
	Required   []string          `json:"required"`
}

type crd struct {
	Spec struct {
		Group string `json:"group"`
		Scope string `json:"scope"`
		Names struct {
			Kind     string `json:"kind"`
			ListKind string `json:"listKind"`
		} `json:"names"`
		Versions []struct {
			Name   string `json:"name"`
			Schema struct {
				OpenAPIV3Schema schema `json:"openAPIV3Schema"`
			} `json:"schema"`
		} `json:"versions"`
	} `json:"spec"`
}

func readCRD(t *testing.T, file string) crd {
	t.Helper()
	b, err := os.ReadFile(file)
	require.NoError(t, err)
	var c crd
	require.NoError(t, yaml.Unmarshal(b, &c))
	require.Len(t, c.Spec.Versions, 1)
	return c
}

// fieldsOf is the JSON property names of a struct type and the type of each.
func fieldsOf(t reflect.Type) map[string]reflect.Type {
	out := map[string]reflect.Type{}
	for f := range t.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" {
			continue
		}
		out[name] = f.Type
	}
	return out
}

func schemaType(t reflect.Type) string {
	if t == reflect.TypeFor[metav1.Time]() {
		return "string"
	}
	switch t.Kind() {
	case reflect.Pointer:
		return schemaType(t.Elem())
	case reflect.Int64:
		return "integer"
	case reflect.Bool:
		return "boolean"
	case reflect.String:
		return "string"
	case reflect.Slice:
		return "array"
	case reflect.Struct, reflect.Map:
		return "object"
	default:
		return "unknown " + t.Kind().String()
	}
}

// compare holds a Go type and a schema to the same properties, each of the same type, at every
// depth.
func compare(t *testing.T, path string, goType reflect.Type, s schema) {
	t.Helper()
	require.Equal(t, schemaType(goType), s.Type, path)
	if goType.Kind() == reflect.Pointer {
		goType = goType.Elem()
	}
	if goType == reflect.TypeFor[metav1.Time]() {
		return
	}
	switch goType.Kind() {
	case reflect.Slice:
		require.NotNil(t, s.Items, path)
		compare(t, path+"[]", goType.Elem(), *s.Items)
	case reflect.Struct:
		fields := fieldsOf(goType)
		assert.ElementsMatch(t, slices.Collect(maps.Keys(fields)), slices.Collect(maps.Keys(s.Properties)), path)
		for name, ft := range fields {
			if p, ok := s.Properties[name]; ok {
				compare(t, path+"."+name, ft, p)
			}
		}
	}
}

func TestTrustPolicyCRD_NamesTheGoTypesGroupVersionAndKinds(t *testing.T) {
	c := readCRD(t, "trustpolicies.yaml")
	assert.Equal(t, workspaceapi.GroupVersion.Group, c.Spec.Group)
	assert.Equal(t, workspaceapi.GroupVersion.Version, c.Spec.Versions[0].Name)
	assert.Equal(t, "Cluster", c.Spec.Scope)
	assert.Equal(t, reflect.TypeFor[workspaceapi.TrustPolicy]().Name(), c.Spec.Names.Kind)
	assert.Equal(t, reflect.TypeFor[workspaceapi.TrustPolicyList]().Name(), c.Spec.Names.ListKind)
}

func TestTrustPolicyCRD_SpecSchemaHasExactlyTheGoTypesFields(t *testing.T) {
	root := readCRD(t, "trustpolicies.yaml").Spec.Versions[0].Schema.OpenAPIV3Schema
	spec, ok := root.Properties["spec"]
	require.True(t, ok, "the schema has no spec")
	compare(t, "spec", reflect.TypeFor[workspaceapi.TrustPolicySpec](), spec)
}

func TestTrustPolicy_DeepCopySharesNoSlice(t *testing.T) {
	p := &workspaceapi.TrustPolicy{Spec: workspaceapi.TrustPolicySpec{
		Cosign: workspaceapi.CosignTrust{PublicKeys: []string{"key"},
			Identities: []workspaceapi.CosignIdentity{{Issuer: "issuer", Subject: "subject"}}},
		Notation: workspaceapi.NotationTrust{Certificates: []string{"cert"}, Identities: []string{"*"}},
	}}
	c := p.DeepCopy()
	require.Equal(t, p, c)
	c.Spec.Cosign.PublicKeys[0] = "other"
	c.Spec.Cosign.Identities[0].Issuer = "other"
	c.Spec.Notation.Certificates[0] = "other"
	c.Spec.Notation.Identities[0] = "other"
	assert.Equal(t, "key", p.Spec.Cosign.PublicKeys[0])
	assert.Equal(t, "issuer", p.Spec.Cosign.Identities[0].Issuer)
	assert.Equal(t, "cert", p.Spec.Notation.Certificates[0])
	assert.Equal(t, "*", p.Spec.Notation.Identities[0])
}
