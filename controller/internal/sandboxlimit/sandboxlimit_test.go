package sandboxlimit_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/controller/internal/sandboxlimit"
)

// fixedCounter answers a count, or an error, and records that it was asked.
type fixedCounter struct {
	count  int
	err    error
	called bool
}

func (c *fixedCounter) CountSandboxes(context.Context) (int, error) {
	c.called = true
	return c.count, c.err
}

func TestAllowCreate_NoLimitNeverCounts(t *testing.T) {
	counter := &fixedCounter{count: 1_000_000}

	require.NoError(t, sandboxlimit.New(0, counter).AllowCreate(context.Background()))
	assert.False(t, counter.called)
}

func TestAllowCreate_UnderTheLimit(t *testing.T) {
	require.NoError(t, sandboxlimit.New(3, &fixedCounter{count: 2}).AllowCreate(context.Background()))
}

func TestAllowCreate_AtOrOverTheLimit(t *testing.T) {
	for _, count := range []int{3, 4} {
		err := sandboxlimit.New(3, &fixedCounter{count: count}).AllowCreate(context.Background())

		var reached *sandboxlimit.ReachedError
		require.ErrorAs(t, err, &reached)
		assert.Equal(t, sandboxlimit.ReachedError{Count: count, Max: 3}, *reached)
	}
}

func TestAllowCreate_CountFailure(t *testing.T) {
	failure := errors.New("the API server is unreachable")

	err := sandboxlimit.New(3, &fixedCounter{err: failure}).AllowCreate(context.Background())

	require.ErrorIs(t, err, failure)
	var reached *sandboxlimit.ReachedError
	assert.False(t, errors.As(err, &reached))
}
