package egresslimit_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/host/internal/egresslimit"
)

func TestStops_KeepAStopAcrossARestartUntilItIsCleared(t *testing.T) {
	file := filepath.Join(t.TempDir(), "stops.json")
	s, err := egresslimit.OpenStops(file)
	require.NoError(t, err)
	st := egresslimit.Stop{Reason: egresslimit.ReasonEgressLimit, Detail: "why", At: time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)}
	require.NoError(t, s.Put("m-a-1", st))
	require.NoError(t, s.Put("m-b-1", st))

	again, err := egresslimit.OpenStops(file)
	require.NoError(t, err)
	got, ok := again.Get("m-a-1")
	require.True(t, ok, "a restarted hostd still has the stop")
	assert.Equal(t, st, got)

	require.NoError(t, again.Clear("m-a-1"))
	require.NoError(t, again.Keep(func(name string) bool { return name != "m-b-1" }))
	third, err := egresslimit.OpenStops(file)
	require.NoError(t, err)
	_, a := third.Get("m-a-1")
	_, b := third.Get("m-b-1")
	assert.False(t, a, "a cleared stop is gone from the file")
	assert.False(t, b, "a stop of a microVM Keep does not keep is gone from the file")
}
