package suspendpin

import (
	"slices"

	corev1 "k8s.io/api/core/v1"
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

// UnpinTerms answers terms without the requirement PinTerms adds for node,
// dropping a term that requires nothing else.
func UnpinTerms(terms []corev1.NodeSelectorTerm, node string) []corev1.NodeSelectorTerm {
	var out []corev1.NodeSelectorTerm
	for _, t := range terms {
		t = *t.DeepCopy()
		t.MatchFields = slices.DeleteFunc(t.MatchFields, func(r corev1.NodeSelectorRequirement) bool { return isPin(r, node) })
		if len(t.MatchFields) == 0 {
			t.MatchFields = nil
		}
		if len(t.MatchExpressions) > 0 || len(t.MatchFields) > 0 {
			out = append(out, t)
		}
	}
	return out
}

// Pinned answers whether any of terms holds the requirement PinTerms adds for
// node.
func Pinned(terms []corev1.NodeSelectorTerm, node string) bool {
	return slices.ContainsFunc(terms, func(t corev1.NodeSelectorTerm) bool {
		return slices.ContainsFunc(t.MatchFields, func(r corev1.NodeSelectorRequirement) bool { return isPin(r, node) })
	})
}

// RequiredTerms answers the required node affinity terms of a, or nil.
func RequiredTerms(a *corev1.Affinity) []corev1.NodeSelectorTerm {
	if a == nil || a.NodeAffinity == nil || a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return nil
	}
	return a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
}

func isPin(r corev1.NodeSelectorRequirement, node string) bool {
	return r.Key == nodeNameField && r.Operator == corev1.NodeSelectorOpIn && slices.Equal(r.Values, []string{node})
}
