// Package admission decides whether one host without Kubernetes serves a
// Sandbox (ADR 0265 item 5). Every field of the object is either served or
// refused by its path: nothing that is asked for is passed over in silence.
package admission

import (
	"fmt"
	"reflect"
	"strings"

	"sigs.k8s.io/agent-sandbox/api/v1beta1"
)

// Refusal is one thing a Sandbox asks for that one host does not do.
type Refusal struct {
	// Field is its path in the object, such as
	// spec.podTemplate.spec.containers[0].livenessProbe.
	Field string `json:"field"`
	// Reason says why, in one sentence without the field's value.
	Reason string `json:"reason"`
}

func (r Refusal) String() string { return r.Field + ": " + r.Reason }

// Check answers what of the Sandbox is refused, and nothing for one that is
// served whole: first each field by itself, in their order, then the fields
// that do not go together. runtimes are the names a Pod template's
// runtimeClassName may have.
func Check(sandbox *v1beta1.Sandbox, runtimes []string) []Refusal {
	var refusals []Refusal
	visit(reflect.ValueOf(sandbox).Elem(), "", "", &refusals)
	return append(refusals, together(sandbox, runtimes)...)
}

// decision is what one host does with a field that is set. The zero decision
// serves it with any value.
type decision struct {
	// parts says that the field is decided by its parts, and is none itself.
	parts bool
	// refused is why the field is refused with every value.
	refused string
	// judge answers what of the value is refused, each Field relative to the
	// field's own path.
	judge func(value reflect.Value) []Refusal
}

// undecided is the reason of a field the table does not have, such as one a
// newer Kubernetes added.
const undecided = "this release of MICA does not know the field"

// visit decides each field that is set in v, a struct. pattern is its path
// with [] for every index, which is how the table names it, and path its path.
func visit(v reflect.Value, pattern, path string, refusals *[]Refusal) {
	for _, f := range fieldsOf(v.Type()) {
		value := v.FieldByIndex(f.index)
		if unset(value) {
			continue
		}
		p, at := join(pattern, f.name), join(path, f.name)
		d, ok := decisions[p]
		switch {
		case !ok:
			*refusals = append(*refusals, Refusal{at, undecided})
		case d.refused != "":
			*refusals = append(*refusals, Refusal{at, d.refused})
		case d.parts && value.Kind() == reflect.Slice:
			for i := range value.Len() {
				visit(value.Index(i), p+"[]", fmt.Sprintf("%s[%d]", at, i), refusals)
			}
		case d.parts:
			visit(reflect.Indirect(value), p, at, refusals)
		case d.judge != nil:
			for _, r := range d.judge(reflect.Indirect(value)) {
				*refusals = append(*refusals, Refusal{at + r.Field, r.Reason})
			}
		}
	}
}

// field is a field of a struct as JSON names it.
type field struct {
	name  string
	index []int
	typ   reflect.Type
}

// fieldsOf answers the fields of a struct by their JSON names, those of an
// inlined struct as its own.
func fieldsOf(t reflect.Type) []field {
	var fields []field
	for i := range t.NumField() {
		f := t.Field(i)
		name, options, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" || !f.IsExported() {
			continue
		}
		if name == "" && (f.Anonymous || strings.Contains(options, "inline")) {
			for _, inner := range fieldsOf(f.Type) {
				inner.index = append([]int{i}, inner.index...)
				fields = append(fields, inner)
			}
			continue
		}
		fields = append(fields, field{name, []int{i}, f.Type})
	}
	return fields
}

// unset answers whether a field asks for nothing: a nil pointer, a zero value
// or an empty list or map. A pointer to a zero value is set.
func unset(v reflect.Value) bool {
	if v.Kind() == reflect.Slice || v.Kind() == reflect.Map {
		return v.Len() == 0
	}
	return v.IsZero()
}

func join(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}
