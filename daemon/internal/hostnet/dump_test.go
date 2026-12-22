package hostnet

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
)

// reads returns a dump that yields the errors in turn, each with a partial
// result, and then the whole one, and the count of the times it was read.
func reads(errs ...error) (func() ([]string, error), *int) {
	n := 0
	return func() ([]string, error) {
		n++
		if n <= len(errs) {
			return []string{"partial"}, errs[n-1]
		}
		return []string{"whole"}, nil
	}, &n
}

func interrupted(times int) []error {
	errs := make([]error, times)
	for i := range errs {
		errs[i] = netlink.ErrDumpInterrupted
	}
	return errs
}

func TestDump_ReadsAgainWhileTheDumpIsInterrupted(t *testing.T) {
	read, n := reads(interrupted(dumpTries - 1)...)

	listed, err := dump(read)

	require.NoError(t, err)
	assert.Equal(t, []string{"whole"}, listed)
	assert.Equal(t, dumpTries, *n)
}

func TestDump_GivesUpAtTheBoundWithNoPartialResult(t *testing.T) {
	read, n := reads(interrupted(dumpTries)...)

	listed, err := dump(read)

	require.ErrorIs(t, err, netlink.ErrDumpInterrupted)
	assert.Nil(t, listed)
	assert.Equal(t, dumpTries, *n)
}

func TestDump_ReturnsAnyOtherErrorAtOnce(t *testing.T) {
	other := errors.New("no permission")
	read, n := reads(other)

	listed, err := dump(read)

	require.ErrorIs(t, err, other)
	assert.Nil(t, listed)
	assert.Equal(t, 1, *n)
}
