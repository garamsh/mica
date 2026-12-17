package bench

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/machineapi"
	"github.com/garamsh/mvmd/lib/machineapi/machineapifake"
)

// testSpec is the spec a benchmark Machine is asked to be in the tests: an image of the shape
// Spec.Check accepts.
func testSpec() Spec {
	return Spec{
		Image:         "example.test/bench@sha256:" + strings.Repeat("a", 64),
		CPU:           1,
		MemoryBytes:   256 << 20,
		RootDiskBytes: 1 << 30,
	}
}

// requireGone asserts the Fake no longer knows the Machine name: its delete has settled and the
// name is free again.
func requireGone(t *testing.T, client *machineapi.Client, name string) {
	t.Helper()
	require.Eventually(t, func() bool {
		_, err := client.Machine(context.Background(), name)
		var apiErr *machineapi.Error
		return errors.As(err, &apiErr) && apiErr.Code == machineapi.CodeNotFound
	}, time.Second, 10*time.Millisecond, "the Machine %s is gone", name)
}

// requireJSONFields asserts the scenario marshals with the report's field names filled in.
func requireJSONFields(t *testing.T, sc *Scenario) {
	t.Helper()
	data, err := json.Marshal(Report{Cold: sc})
	require.NoError(t, err)
	var decoded struct {
		Cold map[string]any `json:"cold"`
	}
	require.NoError(t, json.Unmarshal(data, &decoded))
	for _, field := range []string{"runs", "failed", "p50_ms", "p95_ms", "min_ms", "max_ms", "run_ms"} {
		require.Contains(t, decoded.Cold, field, "the report names the field %s", field)
	}
}

// requireStatsFilled asserts the statistics agree with the run times.
func requireStatsFilled(t *testing.T, sc *Scenario) {
	t.Helper()
	require.NotEmpty(t, sc.RunMS)
	require.Greater(t, sc.P50, float64(0))
	require.Greater(t, sc.P95, float64(0))
	require.Equal(t, sc.P50, Percentile(sc.RunMS, 50))
	require.Equal(t, sc.P95, Percentile(sc.RunMS, 95))
	require.Equal(t, slices.Min(sc.RunMS), sc.Min)
	require.Equal(t, slices.Max(sc.RunMS), sc.Max)
}

func TestRunCold(t *testing.T) {
	srv := machineapifake.Start(t, machineapifake.Options{Latency: 10 * time.Millisecond})
	client := srv.Client("bench-test")
	b := NewMachineAPI(client)

	sc := RunCold(context.Background(), b, testSpec(), 3)

	require.Equal(t, 3, sc.Runs)
	require.Zero(t, sc.Failed)
	require.Empty(t, sc.Errors)
	require.Len(t, sc.RunMS, 3)
	for _, ms := range sc.RunMS {
		require.Greater(t, ms, float64(0))
	}
	requireStatsFilled(t, sc)
	requireJSONFields(t, sc)
	for i := range 3 {
		requireGone(t, client, fmt.Sprintf("bench-%d", i+1))
	}
}

func TestRunResume(t *testing.T) {
	srv := machineapifake.Start(t, machineapifake.Options{Latency: 10 * time.Millisecond})
	client := srv.Client("bench-test")
	b := NewMachineAPI(client)

	sc := RunResume(context.Background(), b, testSpec(), 3)

	require.Equal(t, 3, sc.Runs)
	require.Zero(t, sc.Failed)
	require.Empty(t, sc.Errors)
	require.Len(t, sc.RunMS, 3)
	for _, ms := range sc.RunMS {
		require.Greater(t, ms, float64(0))
	}
	requireStatsFilled(t, sc)
	requireJSONFields(t, sc)
	requireGone(t, client, resumeName)
}

// stubBackend is a Backend that records its calls and fails the operations a test names.
type stubBackend struct {
	created     []string
	deleted     []string
	sleeps      int
	failFirst   string // the name whose FirstResponse fails
	failCreate  string // the name whose Create fails
	failSleepAt int    // the 1-based Sleep call that fails, 0 for none
}

func (s *stubBackend) Create(_ context.Context, name string, _ Spec) error {
	s.created = append(s.created, name)
	if s.failCreate == name {
		return errors.New("create refused")
	}
	return nil
}

func (s *stubBackend) FirstResponse(_ context.Context, name string) error {
	if s.failFirst == name {
		return errors.New("the exec was refused")
	}
	return nil
}

func (s *stubBackend) Sleep(_ context.Context, _ string) error {
	s.sleeps++
	if s.failSleepAt == s.sleeps {
		return errors.New("sleep refused")
	}
	return nil
}

func (s *stubBackend) Wake(_ context.Context, _ string) error { return nil }

func (s *stubBackend) Delete(_ context.Context, name string) error {
	s.deleted = append(s.deleted, name)
	return nil
}

func TestRunColdCountsAFailedRun(t *testing.T) {
	b := &stubBackend{failFirst: "bench-2"}

	sc := RunCold(context.Background(), b, testSpec(), 3)

	require.Equal(t, 2, sc.Runs)
	require.Equal(t, 1, sc.Failed)
	require.Len(t, sc.RunMS, 2)
	require.Len(t, sc.Errors, 1)
	require.Contains(t, sc.Errors[0], "bench-2")
	// Every Machine the scenario created is deleted, the failed run included.
	require.Equal(t, []string{"bench-1", "bench-2", "bench-3"}, b.deleted)
}

func TestRunResumeContinuesAfterAFailedRound(t *testing.T) {
	b := &stubBackend{failSleepAt: 1}

	sc := RunResume(context.Background(), b, testSpec(), 3)

	require.Equal(t, 2, sc.Runs)
	require.Equal(t, 1, sc.Failed)
	require.Len(t, sc.RunMS, 2)
	require.Len(t, sc.Errors, 1)
	require.Contains(t, sc.Errors[0], "sleep")
	require.Equal(t, []string{resumeName}, b.created)
	require.Equal(t, []string{resumeName}, b.deleted)
}

func TestRunResumeFailsWholeOnACreateFailure(t *testing.T) {
	b := &stubBackend{failCreate: resumeName}

	sc := RunResume(context.Background(), b, testSpec(), 3)

	require.Zero(t, sc.Runs)
	require.Equal(t, 1, sc.Failed)
	require.Empty(t, sc.RunMS)
	require.Len(t, sc.Errors, 1)
	require.Contains(t, sc.Errors[0], "create "+resumeName)
	require.Empty(t, b.deleted, "there is no Machine to delete")
}
