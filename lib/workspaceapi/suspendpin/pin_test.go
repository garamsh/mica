package suspendpin_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mica/lib/workspaceapi/suspendpin"
)

func TestPinTerms_AddTheNodeToEveryTermAndUnpinTakesOnlyItOff(t *testing.T) {
	userTerm := corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"a"}}}}
	pin := corev1.NodeSelectorRequirement{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{"n1"}}
	other := corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{"old"}}}}

	assert.Equal(t, []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{pin}}}, suspendpin.PinTerms(nil, "n1"), "no terms: one that requires the node")
	assert.Nil(t, suspendpin.Restore(suspendpin.PinTerms(nil, "n1"), nil, "n1"), "which unpin removes whole")

	got := suspendpin.PinTerms([]corev1.NodeSelectorTerm{userTerm, other}, "n1")
	require.Len(t, got, 2)
	assert.Equal(t, userTerm.MatchExpressions, got[0].MatchExpressions)
	assert.Equal(t, []corev1.NodeSelectorRequirement{pin}, got[0].MatchFields)
	assert.Equal(t, []corev1.NodeSelectorRequirement{pin}, got[1].MatchFields, "a term's own requirement on the node's name is replaced")
	assert.Empty(t, userTerm.MatchFields, "the terms given are not changed")
	assert.Equal(t, []corev1.NodeSelectorTerm{userTerm}, suspendpin.Restore(got[:1], nil, "n1"))
	assert.Equal(t, []corev1.NodeSelectorTerm{userTerm}, suspendpin.Restore([]corev1.NodeSelectorTerm{userTerm}, nil, "n1"), "an unpinned list is unchanged")

	assert.True(t, suspendpin.Pinned(got, "n1"))
	assert.False(t, suspendpin.Pinned(append(got, userTerm), "n1"), "a term without it runs elsewhere")
	assert.False(t, suspendpin.Pinned(got, "n2"), "another node's pin")
	assert.False(t, suspendpin.Pinned([]corev1.NodeSelectorTerm{userTerm}, "n1"))
}

func TestRestore_PutsBackWhatThePinReplaced(t *testing.T) {
	zone := func(v string) []corev1.NodeSelectorRequirement {
		return []corev1.NodeSelectorRequirement{{Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{v}}}
	}
	name := func(op corev1.NodeSelectorOperator, v string) []corev1.NodeSelectorRequirement {
		return []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: op, Values: []string{v}}}
	}
	original := []corev1.NodeSelectorTerm{
		{MatchExpressions: zone("a"), MatchFields: name(corev1.NodeSelectorOpNotIn, "forbidden")},
		{MatchFields: name(corev1.NodeSelectorOpIn, "n1")},
	}
	pinned := suspendpin.PinTerms(original, "n1")

	assert.Equal(t, original, suspendpin.Restore(pinned, original, "n1"))
	assert.Equal(t, original, suspendpin.Restore(original, original, "n1"), "twice adds and takes nothing")
	assert.Equal(t, original[:1], suspendpin.Restore(pinned[:1], original, "n1"), "a term removed since stays removed")

	added := corev1.NodeSelectorTerm{MatchExpressions: zone("c")}
	assert.Equal(t, []corev1.NodeSelectorTerm{added, original[0]}, suspendpin.Restore([]corev1.NodeSelectorTerm{added, pinned[0]}, original, "n1"), "found by its expressions")

	edited := []corev1.NodeSelectorTerm{{MatchExpressions: zone("b"), MatchFields: pinned[0].MatchFields}, pinned[1]}
	got := suspendpin.Restore(edited, original, "n1")
	require.Len(t, got, 2)
	assert.Equal(t, original[0].MatchFields, got[0].MatchFields, "the one edited since, the only one it can have been")
	assert.Equal(t, original[1], got[1])
}

func TestReplaced_HoldsTheTermsOnlyWhereThePinReplacesSomething(t *testing.T) {
	raw, err := suspendpin.Replaced([]corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "zone", Operator: corev1.NodeSelectorOpExists}}}})
	require.NoError(t, err)
	assert.Nil(t, raw)

	raw, err = suspendpin.Replaced(suspendpin.PinTerms(nil, "n1"))
	require.NoError(t, err)
	assert.Contains(t, string(raw), "metadata.name")
}

// Terms of the same expressions cannot be told apart once pinned, so a
// survivor of them may allow no node one of them forbade.
func TestRestore_AllowsNoForbiddenNodeWhereATermCannotBeTold(t *testing.T) {
	forbid := func(node string) corev1.NodeSelectorTerm {
		return corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpNotIn, Values: []string{node}}}}
	}
	original := []corev1.NodeSelectorTerm{forbid("x"), forbid("y")}
	pinned := suspendpin.PinTerms(original, "n1")
	both := append(forbid("x").MatchFields, forbid("y").MatchFields...)

	got := suspendpin.Restore(pinned[1:], original, "n1")
	require.Len(t, got, 1)
	assert.Equal(t, both, got[0].MatchFields)
	assert.Equal(t, got, suspendpin.Restore(got, original, "n1"), "twice adds nothing")

	edited := *pinned[0].DeepCopy()
	edited.MatchExpressions = []corev1.NodeSelectorRequirement{{Key: "zone", Operator: corev1.NodeSelectorOpExists}}
	got = suspendpin.Restore([]corev1.NodeSelectorTerm{edited, pinned[1]}, original, "n1")
	require.Len(t, got, 2)
	assert.Equal(t, both, got[0].MatchFields, "the edited one")
	assert.Equal(t, both, got[1].MatchFields, "and the one left of its expressions")
}
