package task

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

// A shim serves its Pod for as long as the Pod lives, so what it keeps of the
// Waits does not grow with them.
func TestKeepWait_KeepsOnlyTheWaitsNotAnswered(t *testing.T) {
	s := &Service{containers: map[string]struct{}{"c": {}}, waits: map[string][]context.Context{}}
	for range 3 {
		call, answered := context.WithCancel(t.Context())
		s.keepWait(call, "c")
		answered()
	}
	s.keepWait(t.Context(), "c")
	assert.Len(t, s.waits["c"], 1)
}

func TestKeepWait_KeepsNoneOfAContainerTheShimDoesNotServe(t *testing.T) {
	s := &Service{containers: map[string]struct{}{}, waits: map[string][]context.Context{}}
	s.keepWait(t.Context(), "gone")
	assert.Empty(t, s.waits)
}
