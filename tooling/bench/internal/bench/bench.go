// Package bench measures the latency of the Machine API by the basis fast-sandbox and other
// sandboxes are measured by: from a caller's call until its first answer comes back. The cold
// scenario measures a Machine's whole life from its create call until its first exec answer; the
// resume scenario measures waking a stopped Machine, from its start call until its first exec
// answer. The results are a Report of per-scenario statistics, by the nearest-rank method.
package bench

import (
	"context"
	"fmt"
	"slices"
	"time"
)

// The scenarios mvm-bench runs.
const (
	ScenarioCold   = "cold"
	ScenarioResume = "resume"
)

// Spec is what a benchmark Machine is asked to be: the fields of a create the scenarios take from
// flags.
type Spec struct {
	Image         string
	CPU           uint32
	MemoryBytes   uint64
	RootDiskBytes uint64
}

// Backend is the Machine API the scenarios run through: create a Machine, wait for its first
// answer, stop it and wait until it is stopped, wake it, delete it. The waits belong to the
// operations that need them, so a backend answers the phase a wait watches itself. A backend of
// another API, as #1088 adds, satisfies this interface.
type Backend interface {
	// Create makes the Machine name of spec.
	Create(ctx context.Context, name string, spec Spec) error
	// FirstResponse waits until the Machine name answers an exec, and returns when it does.
	FirstResponse(ctx context.Context, name string) error
	// Stop stops the Machine name and returns once it is stopped.
	Stop(ctx context.Context, name string) error
	// Wake starts the stopped Machine name.
	Wake(ctx context.Context, name string) error
	// Delete removes the Machine name.
	Delete(ctx context.Context, name string) error
}

// Report is a whole benchmark: the server's info and the result of each scenario that ran, a
// scenario that did not run being absent.
type Report struct {
	Info   *Info     `json:"info,omitempty"`
	Cold   *Scenario `json:"cold,omitempty"`
	Resume *Scenario `json:"resume,omitempty"`
}

// Info is what the server's GET info answers of itself: the version it speaks and the release of
// its specification.
type Info struct {
	Version     string `json:"version"`
	SpecRelease uint32 `json:"specRelease"`
}

// Scenario is the result of one scenario: the runs that succeeded and the times they took, the
// runs that failed and their errors, which the statistics leave out.
type Scenario struct {
	Runs   int       `json:"runs"`
	Failed int       `json:"failed"`
	P50    float64   `json:"p50_ms"`
	P95    float64   `json:"p95_ms"`
	Min    float64   `json:"min_ms"`
	Max    float64   `json:"max_ms"`
	RunMS  []float64 `json:"run_ms"`
	Errors []string  `json:"errors,omitempty"`
}

// RunCold runs the cold scenario n times: a Machine named bench-1, bench-2, ..., each timed from
// its create call until its first exec answer comes back, each deleted after its run, failed or
// not. A run that fails is counted with its error and left out of the statistics.
func RunCold(ctx context.Context, b Backend, spec Spec, n int) *Scenario {
	sc := &Scenario{}
	record := func(ms float64) {
		sc.Runs++
		sc.RunMS = append(sc.RunMS, ms)
	}
	for i := range n {
		name := fmt.Sprintf("bench-%d", i+1)
		err := func() error {
			created := false
			defer func() {
				if created {
					// The Machine goes whatever ended the run, a cancel included: its
					// name is held while it lives.
					_ = b.Delete(context.WithoutCancel(ctx), name)
				}
			}()
			start := time.Now()
			if err := b.Create(ctx, name, spec); err != nil {
				return fmt.Errorf("create %s: %w", name, err)
			}
			created = true
			if err := b.FirstResponse(ctx, name); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			record(float64(time.Since(start).Microseconds()) / 1000)
			return nil
		}()
		if err != nil {
			sc.Failed++
			sc.Errors = append(sc.Errors, err.Error())
		}
	}
	finalize(sc)
	return sc
}

// resumeName is the one Machine the resume scenario runs on.
const resumeName = "bench-resume"

// RunResume runs the resume scenario n times on one Machine: it is created and answers an exec
// once, then every round stops it and waits until it is stopped, which is not timed, and times
// the round from its wake call until its first exec answer comes back. A round that fails is
// counted with its error and left out of the statistics; the Machine is deleted at the end,
// failed rounds included.
func RunResume(ctx context.Context, b Backend, spec Spec, n int) *Scenario {
	sc := &Scenario{}
	if err := func() error {
		if err := b.Create(ctx, resumeName, spec); err != nil {
			return fmt.Errorf("create %s: %w", resumeName, err)
		}
		defer func() { _ = b.Delete(context.WithoutCancel(ctx), resumeName) }()
		if err := b.FirstResponse(ctx, resumeName); err != nil {
			return fmt.Errorf("%s: %w", resumeName, err)
		}
		for range n {
			ms, err := resumeRound(ctx, b)
			if err != nil {
				sc.Failed++
				sc.Errors = append(sc.Errors, err.Error())
				continue
			}
			sc.Runs++
			sc.RunMS = append(sc.RunMS, ms)
		}
		return nil
	}(); err != nil {
		sc.Failed++
		sc.Errors = append(sc.Errors, err.Error())
	}
	finalize(sc)
	return sc
}

// resumeRound runs one round of the resume scenario: it stops the Machine and returns once it is
// stopped, which is not timed, and times the round from its wake call until its first exec answer
// comes back.
func resumeRound(ctx context.Context, b Backend) (float64, error) {
	if err := b.Stop(ctx, resumeName); err != nil {
		return 0, fmt.Errorf("stop %s: %w", resumeName, err)
	}
	start := time.Now()
	if err := b.Wake(ctx, resumeName); err != nil {
		return 0, fmt.Errorf("wake %s: %w", resumeName, err)
	}
	if err := b.FirstResponse(ctx, resumeName); err != nil {
		return 0, fmt.Errorf("%s: %w", resumeName, err)
	}
	return float64(time.Since(start).Microseconds()) / 1000, nil
}

// finalize fills a Scenario's statistics from the times of its successful runs.
func finalize(sc *Scenario) {
	if len(sc.RunMS) == 0 {
		return
	}
	sc.P50 = Percentile(sc.RunMS, 50)
	sc.P95 = Percentile(sc.RunMS, 95)
	sc.Min = slices.Min(sc.RunMS)
	sc.Max = slices.Max(sc.RunMS)
}

// Percentile returns the p-th percentile of samples by the nearest-rank method: sorted, the
// sample at rank ceil(p·n/100), counted from 1. It is 0 when there is no sample.
func Percentile(samples []float64, p int) float64 {
	if len(samples) == 0 {
		return 0
	}
	rank := (p*len(samples) + 99) / 100
	rank = min(max(rank, 1), len(samples))
	sorted := slices.Clone(samples)
	slices.Sort(sorted)
	return sorted[rank-1]
}
