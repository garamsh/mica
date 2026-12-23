package suspendpin

import (
	"encoding/json"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
)

// nodeNameField is the node field a pin's node affinity term matches.
const nodeNameField = "metadata.name"

// PinTerms answers required node affinity terms with each term also requiring
// the node named node, so the Pod is scheduled there and still by every term
// it had: a node affinity's terms are ORed and a term's requirements ANDed. A
// term's own requirement on the node's name is replaced. No terms is one term
// that requires the node.
func PinTerms(terms []corev1.NodeSelectorTerm, node string) []corev1.NodeSelectorTerm {
	pin := corev1.NodeSelectorRequirement{Key: nodeNameField, Operator: corev1.NodeSelectorOpIn, Values: []string{node}}
	if len(terms) == 0 {
		return []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{pin}}}
	}
	out := make([]corev1.NodeSelectorTerm, len(terms))
	for i, t := range terms {
		out[i] = *t.DeepCopy()
		out[i].MatchFields = append(slices.DeleteFunc(out[i].MatchFields, func(r corev1.NodeSelectorRequirement) bool { return r.Key == nodeNameField }), pin)
	}
	return out
}

// Replaced answers the value of a suspend snapshot's termsBeforePin: original,
// the terms a Sandbox had before PinTerms, where the pin replaced a requirement
// of its own on a node's name, and nil where it replaced none.
func Replaced(original []corev1.NodeSelectorTerm) (json.RawMessage, error) {
	if !slices.ContainsFunc(original, func(t corev1.NodeSelectorTerm) bool { return slices.ContainsFunc(t.MatchFields, onName) }) {
		return nil, nil
	}
	raw, err := json.Marshal(original)
	if err != nil {
		return nil, fmt.Errorf("encode the terms before the pin: %w", err)
	}
	return raw, nil
}

// Restore answers current with node's pin taken off, and with the requirements
// on a node's name that PinTerms replaced put back from original, the terms
// before the pin, or nil where it replaced none. A term without the pin is left
// as it is, one that requires nothing is dropped, and terms already equal to
// original are left, so restoring twice adds nothing.
//
// A pinned term takes the requirements of the original term of its match
// expressions, in order where as many terms have them as had them. Where that
// does not say which one it was, one of them removed or its expressions edited,
// it takes those of every one it may have been: together they can allow fewer
// nodes than the user's term did, or none, and never one it forbade.
func Restore(current, original []corev1.NodeSelectorTerm, node string) []corev1.NodeSelectorTerm {
	switch {
	case equality.Semantic.DeepEqual(current, original):
		return current
	case len(original) > 0 && equality.Semantic.DeepEqual(current, PinTerms(original, node)):
		return original
	}
	pinned := func(t corev1.NodeSelectorTerm) bool {
		return slices.ContainsFunc(t.MatchFields, func(r corev1.NodeSelectorRequirement) bool { return isPin(r, node) })
	}
	same := func(a, b corev1.NodeSelectorTerm) bool {
		return equality.Semantic.DeepEqual(a.MatchExpressions, b.MatchExpressions)
	}
	// of answers the indices of the original terms with t's expressions, and
	// of the pinned current ones.
	of := func(t corev1.NodeSelectorTerm) (was, is []int) {
		for i, o := range original {
			if same(t, o) {
				was = append(was, i)
			}
		}
		for i, c := range current {
			if pinned(c) && same(t, c) {
				is = append(is, i)
			}
		}
		return was, is
	}
	// unsure are the original terms whose expressions no longer say which
	// current term each one is.
	var unsure []int
	for i, o := range original {
		if was, is := of(o); len(was) != len(is) {
			unsure = append(unsure, i)
		}
	}
	var out []corev1.NodeSelectorTerm
	for i, t := range current {
		if !pinned(t) {
			out = append(out, t)
			continue
		}
		from, is := of(t)
		switch {
		case len(from) == 0:
			from = unsure
		case len(from) == len(is):
			from = []int{from[slices.Index(is, i)]}
		}
		t = *t.DeepCopy()
		t.MatchFields = slices.DeleteFunc(t.MatchFields, func(r corev1.NodeSelectorRequirement) bool { return isPin(r, node) })
		for _, j := range from {
			for _, r := range original[j].MatchFields {
				if onName(r) && !slices.ContainsFunc(t.MatchFields, func(h corev1.NodeSelectorRequirement) bool { return equality.Semantic.DeepEqual(h, r) }) {
					t.MatchFields = append(t.MatchFields, *r.DeepCopy())
				}
			}
		}
		if len(t.MatchFields) == 0 {
			t.MatchFields = nil
		}
		if len(t.MatchExpressions) > 0 || len(t.MatchFields) > 0 {
			out = append(out, t)
		}
	}
	return out
}

// Pinned answers whether every one of terms, of which there is at least one,
// holds the requirement PinTerms adds for node, so that a Pod of them runs on
// node alone.
func Pinned(terms []corev1.NodeSelectorTerm, node string) bool {
	return len(terms) > 0 && !slices.ContainsFunc(terms, func(t corev1.NodeSelectorTerm) bool {
		return !slices.ContainsFunc(t.MatchFields, func(r corev1.NodeSelectorRequirement) bool { return isPin(r, node) })
	})
}

// RequiredTerms answers the required node affinity terms of a, or nil.
func RequiredTerms(a *corev1.Affinity) []corev1.NodeSelectorTerm {
	if a == nil || a.NodeAffinity == nil || a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return nil
	}
	return a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
}

func onName(r corev1.NodeSelectorRequirement) bool { return r.Key == nodeNameField }

func isPin(r corev1.NodeSelectorRequirement, node string) bool {
	return r.Key == nodeNameField && r.Operator == corev1.NodeSelectorOpIn && slices.Equal(r.Values, []string{node})
}
