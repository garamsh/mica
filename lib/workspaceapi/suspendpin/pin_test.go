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
	assert.Nil(t, suspendpin.UnpinTerms(suspendpin.PinTerms(nil, "n1"), "n1"), "which unpin removes whole")

	got := suspendpin.PinTerms([]corev1.NodeSelectorTerm{userTerm, other}, "n1")
	require.Len(t, got, 2)
	assert.Equal(t, userTerm.MatchExpressions, got[0].MatchExpressions)
	assert.Equal(t, []corev1.NodeSelectorRequirement{pin}, got[0].MatchFields)
	assert.Equal(t, []corev1.NodeSelectorRequirement{pin}, got[1].MatchFields, "a term's own requirement on the node's name is replaced")
	assert.Empty(t, userTerm.MatchFields, "the terms given are not changed")
	assert.Equal(t, []corev1.NodeSelectorTerm{userTerm}, suspendpin.UnpinTerms(got, "n1"))
	assert.Equal(t, []corev1.NodeSelectorTerm{userTerm}, suspendpin.UnpinTerms([]corev1.NodeSelectorTerm{userTerm}, "n1"), "an unpinned list is unchanged")

	assert.True(t, suspendpin.Pinned(got, "n1"))
	assert.False(t, suspendpin.Pinned(got, "n2"), "another node's pin")
	assert.False(t, suspendpin.Pinned([]corev1.NodeSelectorTerm{userTerm}, "n1"))
}
