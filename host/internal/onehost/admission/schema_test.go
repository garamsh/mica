package admission

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"sigs.k8s.io/agent-sandbox/api/v1beta1"
)

// schema answers the path of every field below t, a struct, that the table
// has to decide: those of a field decided by its parts are decided one by one,
// and those of any other go with it.
func schema(t reflect.Type, at string) []string {
	var paths []string
	for _, f := range fieldsOf(t) {
		p, typ := join(at, f.name), f.typ
		paths = append(paths, p)
		if !decisions[p].parts {
			continue
		}
		for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice {
			if typ.Kind() == reflect.Slice {
				p += "[]"
			}
			typ = typ.Elem()
		}
		paths = append(paths, schema(typ, p)...)
	}
	return paths
}

// TestDecisions_DecideEveryFieldOfASandboxAndNoOther fails when a newer
// agent-sandbox or Kubernetes adds a field to a Sandbox. Serve it, or refuse it
// with its reason, in decisions.go.
func TestDecisions_DecideEveryFieldOfASandboxAndNoOther(t *testing.T) {
	paths := schema(reflect.TypeFor[v1beta1.Sandbox](), "")
	var undecided, unknown []string
	for _, p := range paths {
		if _, ok := decisions[p]; !ok {
			undecided = append(undecided, p)
		}
	}
	for p := range maps.Keys(decisions) {
		if !slices.Contains(paths, p) {
			unknown = append(unknown, p)
		}
	}
	assert.Empty(t, undecided, "nobody has decided whether one host serves the fields")
	assert.Empty(t, unknown, "a Sandbox has no such fields")
	assert.True(t, slices.Contains(paths, "spec.podTemplate.spec.initContainers[].securityContext.capabilities.add"), "the walk reaches the deepest fields")
}

func TestDecisions_EachSaysOneThing(t *testing.T) {
	for _, p := range slices.Sorted(maps.Keys(decisions)) {
		d, said := decisions[p], 0
		for _, is := range []bool{d.parts, d.refused != "", d.judge != nil} {
			if is {
				said++
			}
		}
		assert.LessOrEqual(t, said, 1, p)
	}
}

// TestVisit_RefusesAFieldNobodyHasDecidedOn is what a field added later meets
// in a release whose table lacks it.
func TestVisit_RefusesAFieldNobodyHasDecidedOn(t *testing.T) {
	type later struct {
		Kind  string    `json:"kind"`
		Empty *struct{} `json:"emptyStruct,omitempty"`
		False *bool     `json:"falseFlag,omitempty"`
	}
	check := func(v later) []Refusal {
		var r []Refusal
		visit(reflect.ValueOf(v), "", "", &r)
		return r
	}
	assert.Empty(t, check(later{Kind: "Sandbox"}))
	assert.Equal(t, []Refusal{{"emptyStruct", undecided}, {"falseFlag", undecided}}, check(later{Kind: "Sandbox", Empty: &struct{}{}, False: new(bool)}))
}

func TestRefusals_AreWholeSentencesWithoutAPeriod(t *testing.T) {
	for p, d := range decisions {
		if d.refused != "" {
			assert.False(t, strings.HasSuffix(d.refused, "."), p)
		}
	}
}
