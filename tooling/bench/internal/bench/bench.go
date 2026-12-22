// Package bench measures the latency of a Sandbox through the API server and the node API, by the
// basis fast-sandbox and other sandboxes are measured by: from a caller's call until its first
// answer comes back. The cold scenario measures a Sandbox's whole life from its create call until
// its first exec answer; the resume scenario measures waking a sleeping one, from its wake call
// until its first exec answer; the disk scenario wakes it from the node's disk, and the traffic
// scenario wakes it by a connection to its wake port, until the guest's first byte; the suspend
// scenario makes it Running again after Suspended, until its first exec answer.
// The results are a Report of per-scenario statistics, by the nearest-rank method.
package bench

import (
	"context"
	"fmt"
	"slices"
	"time"
)

// The scenarios mica-bench runs.
const (
	ScenarioCold    = "cold"
	ScenarioResume  = "resume"
	ScenarioDisk    = "disk"
	ScenarioTraffic = "traffic"
	ScenarioSuspend = "suspend"
)

// Spec is what a benchmark Machine is asked to be: the fields of a create the scenarios take from
// flags.
type Spec struct {
	Image       string
	CPU         uint32
	MemoryBytes uint64
	// WakePort is the node port and guest port, nodePort:guestPort, a Sandbox is woken through by
	// a connection; empty is none. The traffic scenario's Sandbox alone is given one.
	WakePort string
}

// Backend is the API the scenarios run through: create a Machine, wait for its first answer, put
// it to sleep and wait until it sleeps, wake it, delete it. The waits belong to the operations
// that need them, so a backend answers the phase a wait watches itself.
type Backend interface {
	// Create makes the Machine name of spec.
	Create(ctx context.Context, name string, spec Spec) error
	// FirstResponse waits until the Machine name answers an exec, and returns when it does.
	FirstResponse(ctx context.Context, name string) error
	// Sleep puts the Machine name to sleep and returns once it sleeps: a Sandbox is paused in
	// memory.
	Sleep(ctx context.Context, name string) error
	// Wake wakes the sleeping Machine name.
	Wake(ctx context.Context, name string) error
	// Delete removes the Machine name.
	Delete(ctx context.Context, name string) error
}

// DiskBackend is a Backend whose sleep deepens from memory to the node's disk, as a Sandbox's does
// after the node agent's --disk-after (ADR 0167).
type DiskBackend interface {
	Backend
	// OnDisk waits until the sleeping name sleeps on the node's disk, and returns when it does.
	OnDisk(ctx context.Context, name string) error
	// MemoryRestored waits until the woken name's Pod holds the memory request it was created
	// with again, no resize pending or in progress, and returns an error saying what it holds
	// when that does not come.
	MemoryRestored(ctx context.Context, name string) error
}

// TrafficBackend is a Backend whose sleeping Machine wakes on a connection to its wake port, as a
// Sandbox with the annotation sandbox.garam.sh/wake-ports does.
type TrafficBackend interface {
	Backend
	// FirstByte connects to the wake port of name, made with Spec.WakePort, asks the guest port
	// for an answer and returns once its first byte comes back.
	FirstByte(ctx context.Context, name string) error
	// Listening waits until the guest port of name's wake port answers.
	Listening(ctx context.Context, name string) error
}

// SuspendBackend is a Backend whose Machine can be made Suspended, its Pod ended with its VM kept
// in a snapshot on the node, and Running again, its next Pod restored from that snapshot, as a
// Sandbox's spec.operatingMode does (ADR 0118 item 2, ADR 0187).
type SuspendBackend interface {
	Backend
	// Suspend makes name Suspended and returns once its Pod is gone and the snapshot its VM was
	// kept in is named on it.
	Suspend(ctx context.Context, name string) error
	// Resume makes the Suspended name Running.
	Resume(ctx context.Context, name string) error
}

// Report is a whole benchmark: the backend that ran it and the result of each scenario that ran, a
// scenario that did not run being absent.
type Report struct {
	Backend string        `json:"backend"`
	Cold    *Scenario     `json:"cold,omitempty"`
	Resume  *Scenario     `json:"resume,omitempty"`
	Disk    *DiskScenario `json:"disk,omitempty"`
	Traffic *Scenario     `json:"traffic,omitempty"`
	Suspend *Scenario     `json:"suspend,omitempty"`
}

// Scenario is the result of one scenario: the runs that succeeded and the times they took, the
// runs that failed and their errors, which the statistics leave out, and the deletes that failed,
// each leaving a Sandbox behind. The statistics are nil, and absent from the report, when no run
// succeeded: there is no time to take them of.
type Scenario struct {
	Runs         int       `json:"runs"`
	Failed       int       `json:"failed"`
	P50          *float64  `json:"p50_ms,omitempty"`
	P95          *float64  `json:"p95_ms,omitempty"`
	Min          *float64  `json:"min_ms,omitempty"`
	Max          *float64  `json:"max_ms,omitempty"`
	RunMS        []float64 `json:"run_ms"`
	Errors       []string  `json:"errors,omitempty"`
	DeleteErrors []string  `json:"delete_errors,omitempty"`
}

// DiskScenario is the result of the disk scenario: its times, and after how many of its timed
// rounds the Pod's memory request came back, with what it held after the others.
type DiskScenario struct {
	Scenario
	MemoryRestored int      `json:"memory_restored"`
	MemoryErrors   []string `json:"memory_errors,omitempty"`
}

// RunCold runs the cold scenario n times: a Machine named bench-1, bench-2, ..., each timed from
// its create call until its first exec answer comes back, each deleted after its run, failed or
// not. A run that fails is counted with its error and left out of the statistics.
func RunCold(ctx context.Context, b Backend, spec Spec, n int) *Scenario {
	sc := &Scenario{}
	for i := range n {
		name := fmt.Sprintf("bench-%d", i+1)
		ms, err := func() (float64, error) {
			created := false
			defer func() {
				if created {
					// The Machine goes whatever ended the run, a cancel included: its
					// name is held while it lives.
					sc.deleted(b.Delete(context.WithoutCancel(ctx), name), name)
				}
			}()
			start := time.Now()
			if err := b.Create(ctx, name, spec); err != nil {
				return 0, fmt.Errorf("create %s: %w", name, err)
			}
			created = true
			if err := b.FirstResponse(ctx, name); err != nil {
				return 0, fmt.Errorf("%s: %w", name, err)
			}
			return since(start), nil
		}()
		sc.add(ms, err)
	}
	finalize(sc)
	return sc
}

// The one Machine each scenario of rounds runs on.
const (
	resumeName  = "bench-resume"
	diskName    = "bench-disk"
	trafficName = "bench-traffic"
	suspendName = "bench-suspend"
)

// RunResume runs the resume scenario n times on one Machine: it is created and answers an exec
// once, then every round puts it to sleep and waits until it sleeps, which is not timed, and
// times the round from its wake call until its first exec answer comes back.
func RunResume(ctx context.Context, b Backend, spec Spec, n int) *Scenario {
	sc := &Scenario{}
	runRounds(ctx, b, resumeName, spec, n, sc, func() (float64, error) {
		if err := sleep(ctx, b, resumeName); err != nil {
			return 0, err
		}
		return wakeToFirstResponse(ctx, b, resumeName)
	})
	finalize(sc)
	return sc
}

// RunDisk runs the disk scenario n times on one Sandbox: it is created and answers an exec once,
// then every round puts it to sleep in memory and waits until it sleeps on the node's disk, which
// is not timed, times the round from its wake call until its first exec answer comes back, and
// then waits, untimed, for its Pod's memory request to come back.
func RunDisk(ctx context.Context, b DiskBackend, spec Spec, n int) *DiskScenario {
	sc := &DiskScenario{}
	runRounds(ctx, b, diskName, spec, n, &sc.Scenario, func() (float64, error) {
		if err := sleep(ctx, b, diskName); err != nil {
			return 0, err
		}
		if err := b.OnDisk(ctx, diskName); err != nil {
			return 0, fmt.Errorf("%s on the node's disk: %w", diskName, err)
		}
		ms, err := wakeToFirstResponse(ctx, b, diskName)
		if err != nil {
			return 0, err
		}
		if err := b.MemoryRestored(ctx, diskName); err != nil {
			sc.MemoryErrors = append(sc.MemoryErrors, fmt.Sprintf("%s: %v", diskName, err))
		} else {
			sc.MemoryRestored++
		}
		return ms, nil
	})
	finalize(&sc.Scenario)
	return sc
}

// RunTraffic runs the traffic scenario n times on one Sandbox made with spec's wake port: it is
// created, answers an exec once and then its guest port, then every round puts it to sleep in
// memory and waits until it sleeps, which is not timed, and times the round from its connection to
// the wake port until the guest's first byte comes back.
func RunTraffic(ctx context.Context, b TrafficBackend, spec Spec, n int) *Scenario {
	sc := &Scenario{}
	runRounds(ctx, listeningBackend{b}, trafficName, spec, n, sc, func() (float64, error) {
		if err := sleep(ctx, b, trafficName); err != nil {
			return 0, err
		}
		start := time.Now()
		if err := b.FirstByte(ctx, trafficName); err != nil {
			return 0, fmt.Errorf("%s: the first byte: %w", trafficName, err)
		}
		return since(start), nil
	})
	finalize(sc)
	return sc
}

// listeningBackend is a TrafficBackend whose Machine counts as up once its guest port answers. An
// exec answers as soon as the image's process is started, which may not listen yet, and a Machine
// paused then has the first connection that wakes it refused.
type listeningBackend struct{ TrafficBackend }

func (b listeningBackend) FirstResponse(ctx context.Context, name string) error {
	if err := b.TrafficBackend.FirstResponse(ctx, name); err != nil {
		return err
	}
	return b.Listening(ctx, name)
}

// RunSuspend runs the suspend scenario n times on one Sandbox: it is created and answers an exec
// once, then every round makes it Suspended and waits until its Pod is gone and its snapshot is
// named, which is not timed, and times the round from the call that makes it Running until its
// first exec answer comes back, which covers the new Pod's scheduling, its start and the VM's
// restore from the snapshot.
func RunSuspend(ctx context.Context, b SuspendBackend, spec Spec, n int) *Scenario {
	sc := &Scenario{}
	runRounds(ctx, b, suspendName, spec, n, sc, func() (float64, error) {
		if err := b.Suspend(ctx, suspendName); err != nil {
			return 0, fmt.Errorf("suspend %s: %w", suspendName, err)
		}
		start := time.Now()
		if err := b.Resume(ctx, suspendName); err != nil {
			return 0, fmt.Errorf("resume %s: %w", suspendName, err)
		}
		if err := b.FirstResponse(ctx, suspendName); err != nil {
			return 0, fmt.Errorf("%s: %w", suspendName, err)
		}
		return since(start), nil
	})
	finalize(sc)
	return sc
}

// runRounds creates the Machine name of spec and waits for its first exec answer, then runs round
// n times, recording each in sc, a failed one's error naming which round it was. A round that fails
// is counted with its error and left out of the statistics; the Machine is deleted at the end,
// failed rounds and a cancel included.
func runRounds(ctx context.Context, b Backend, name string, spec Spec, n int, sc *Scenario, round func() (float64, error)) {
	err := func() error {
		if err := b.Create(ctx, name, spec); err != nil {
			return fmt.Errorf("create %s: %w", name, err)
		}
		defer func() { sc.deleted(b.Delete(context.WithoutCancel(ctx), name), name) }()
		if err := b.FirstResponse(ctx, name); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		for i := range n {
			ms, err := round()
			if err != nil {
				err = fmt.Errorf("round %d of %d: %w", i+1, n, err)
			}
			sc.add(ms, err)
		}
		return nil
	}()
	if err != nil {
		sc.Failed++
		sc.Errors = append(sc.Errors, err.Error())
	}
}

// sleep puts the Machine name to sleep and returns once it sleeps.
func sleep(ctx context.Context, b Backend, name string) error {
	if err := b.Sleep(ctx, name); err != nil {
		return fmt.Errorf("sleep %s: %w", name, err)
	}
	return nil
}

// wakeToFirstResponse times the sleeping Machine name from its wake call until its first exec
// answer comes back.
func wakeToFirstResponse(ctx context.Context, b Backend, name string) (float64, error) {
	start := time.Now()
	if err := b.Wake(ctx, name); err != nil {
		return 0, fmt.Errorf("wake %s: %w", name, err)
	}
	if err := b.FirstResponse(ctx, name); err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	return since(start), nil
}

// since answers the milliseconds since start, to the microsecond.
func since(start time.Time) float64 {
	return float64(time.Since(start).Microseconds()) / 1000
}

// add records a run that took ms, or failed with err.
func (sc *Scenario) add(ms float64, err error) {
	if err != nil {
		sc.Failed++
		sc.Errors = append(sc.Errors, err.Error())
		return
	}
	sc.Runs++
	sc.RunMS = append(sc.RunMS, ms)
}

// deleted records the delete of the Machine name that failed with err; a nil err records nothing.
func (sc *Scenario) deleted(err error, name string) {
	if err != nil {
		sc.DeleteErrors = append(sc.DeleteErrors, fmt.Sprintf("delete %s: %v", name, err))
	}
}

// finalize fills a Scenario's statistics from the times of its successful runs, and leaves them
// nil when there is none.
func finalize(sc *Scenario) {
	if len(sc.RunMS) == 0 {
		return
	}
	sc.P50 = new(Percentile(sc.RunMS, 50))
	sc.P95 = new(Percentile(sc.RunMS, 95))
	sc.Min = new(slices.Min(sc.RunMS))
	sc.Max = new(slices.Max(sc.RunMS))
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
