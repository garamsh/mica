package node

import (
	"context"
	"errors"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TelemetryScope is the instrumentation scope of the node agent's own
// instruments.
const TelemetryScope = "github.com/garamsh/mvmd/host/node"

// The node agent's own instruments, catalogued in workspace.md §The node
// agent's telemetry (ADR 0161). The node API's, the shim API's and the
// runtime API's calls are measured by their servers' and client's
// instrumentation, not here.
const (
	// SandboxCount is how many Pods the node agent holds, by the state of
	// their VM.
	SandboxCount = "mvmd.node.sandbox.count"
	// WakeDuration is how long a wake of a sleeping VM took, by the depth it
	// slept at.
	WakeDuration = "mvmd.node.wake.duration"
	// PauseDuration is how long a pause of a running VM in memory took.
	PauseDuration = "mvmd.node.pause.duration"
	// SleepDuration is how long a move of a VM paused in memory to a deeper
	// depth took, by that depth.
	SleepDuration = "mvmd.node.sleep.duration"
	// DiskUsage is the bytes the handlers' mvmd lists for the Machines'
	// root disks and the snapshots it holds, by what holds them.
	DiskUsage = "mvmd.node.disk.usage"
	// Reclaimed is how many Machines, snapshots and Pods' VMs the Reclaimer
	// deleted, by what held them.
	Reclaimed = "mvmd.node.reclaimed"
)

// The instruments' attributes.
const (
	// SandboxState is the state of a Pod's VM: Created before it started,
	// Running, Paused in memory, NodeSnapshot asleep on the node's disk, or
	// Stopped.
	SandboxState = attribute.Key("mvmd.node.sandbox.state")
	// SleepDepth is the depth a woken VM slept at, or the depth a VM was
	// moved to, as ConditionSleep's reason spells it: Paused or
	// NodeSnapshot.
	SleepDepth = attribute.Key("mvmd.node.sleep.depth")
	// ErrorType is present only on a wake, pause or move that failed: timeout for
	// a deadline that passed, canceled for a context that ended, _OTHER for
	// any other error (OpenTelemetry's error.type).
	ErrorType = attribute.Key("error.type")
	// DiskHolder is what holds a Machine's root disk or a snapshot on the
	// node's disk: Machine, NodeSnapshot, SandboxSnapshot, Template,
	// Unowned (waiting out the Reclaimer's grace) or Other (not the node
	// agent's).
	DiskHolder = attribute.Key("mvmd.node.disk.holder")
)

// The states SandboxCount reports, each one every time, so a state no VM is
// in reads 0 rather than vanishing.
const (
	stateCreated = "Created"
	stateRunning = "Running"
	stateStopped = "Stopped"
)

var sandboxStates = []string{stateCreated, stateRunning, ReasonPaused, ReasonNodeSnapshot, stateStopped}

// sleepBuckets are the bucket bounds of WakeDuration, PauseDuration and
// SleepDuration, in seconds: a resume or a pause takes milliseconds, a
// snapshot to or a restore from the node's disk seconds.
var sleepBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}

// shimMetrics are the histograms a Shim records its wakes, pauses and moves
// to the node's disk on.
type shimMetrics struct {
	wake, pause, sleep metric.Float64Histogram
}

// Instrument makes the node agent's own instruments on meter: SandboxCount,
// read from s's records at each collection; DiskUsage and Reclaimed, read
// from its Reclaimer's last pass; and WakeDuration, PauseDuration and
// SleepDuration, which s records from then on.
func (s *Shim) Instrument(meter metric.Meter) error {
	wake, err := meter.Float64Histogram(WakeDuration,
		metric.WithDescription("How long a wake of a VM asleep in memory or on the node's disk took; a failed one carries error.type."),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(sleepBuckets...))
	if err != nil {
		return err
	}
	pause, err := meter.Float64Histogram(PauseDuration,
		metric.WithDescription("How long a pause of a running VM in memory took; a failed one carries error.type."),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(sleepBuckets...))
	if err != nil {
		return err
	}
	sleep, err := meter.Float64Histogram(SleepDuration,
		metric.WithDescription("How long a move of a VM paused in memory to the node's disk took; a failed one carries error.type."),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(sleepBuckets...))
	if err != nil {
		return err
	}
	_, err = meter.Int64ObservableUpDownCounter(SandboxCount,
		metric.WithDescription("How many Pods the node agent holds, by the state of their VM."),
		metric.WithUnit("{sandbox}"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			counts := s.sandboxStates()
			for _, state := range sandboxStates {
				o.Observe(counts[state], metric.WithAttributes(SandboxState.String(state)))
			}
			return nil
		}))
	if err != nil {
		return err
	}
	_, err = meter.Int64ObservableUpDownCounter(DiskUsage,
		metric.WithDescription("The bytes the handlers' mvmd lists for the Machines' root disks and the snapshots it holds, by what holds them, at the Reclaimer's last pass."),
		metric.WithUnit("By"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			usage, _ := s.reclaimer.Load().diskUsage()
			for _, holder := range diskHolders {
				o.Observe(usage[holder], metric.WithAttributes(DiskHolder.String(holder)))
			}
			return nil
		}))
	if err != nil {
		return err
	}
	_, err = meter.Int64ObservableCounter(Reclaimed,
		metric.WithDescription("How many Machines, snapshots and Pods' VMs the Reclaimer deleted, by what held them."),
		metric.WithUnit("{object}"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			_, reclaimed := s.reclaimer.Load().diskUsage()
			for _, holder := range reclaimedHolders {
				o.Observe(reclaimed[holder], metric.WithAttributes(DiskHolder.String(holder)))
			}
			return nil
		}))
	if err != nil {
		return err
	}
	s.metrics.Store(&shimMetrics{wake: wake, pause: pause, sleep: sleep})
	return nil
}

// sandboxStates counts the Pods s holds by the state of their VM, read from
// its records and, for a VM paused in memory, its sleep book.
func (s *Shim) sandboxStates() map[string]int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	vms := map[string]*container{}
	for _, c := range s.recs.Containers {
		if c.Kind == kindContainer {
			vms[c.SandboxID] = c
		}
	}
	counts := map[string]int64{}
	for _, c := range s.recs.Containers {
		if c.Kind != kindSandbox {
			continue
		}
		vmc := vms[c.ID]
		switch {
		case vmc == nil || vmc.MachineID == "" || vmc.Proc.Status == statusCreated:
			counts[stateCreated]++
		case vmc.Proc.Status == statusStopped:
			counts[stateStopped]++
		case vmc.Disk != nil:
			counts[ReasonNodeSnapshot]++
		case s.sleep.sleeping(vmc.ID):
			counts[ReasonPaused]++
		default:
			counts[stateRunning]++
		}
	}
	return counts
}

// sleeping reports whether key is recorded asleep in memory, without making
// an entry for it as entry does.
func (b *sleepBook) sleeping(key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	u, ok := b.vms[key]
	return ok && u.asleep != nil
}

// recordWake records a wake from depth that started at start and ended with
// err. A Shim that was not instrumented, or none, records nothing.
func (s *Shim) recordWake(ctx context.Context, depth string, start time.Time, err error) {
	if m := s.instruments(); m != nil {
		recordDuration(ctx, m.wake, start, err, SleepDepth.String(depth))
	}
}

// recordPause records a pause in memory that started at start and ended
// with err.
func (s *Shim) recordPause(ctx context.Context, start time.Time, err error) {
	if m := s.instruments(); m != nil {
		recordDuration(ctx, m.pause, start, err)
	}
}

// recordSleep records a move of a VM paused in memory to depth that started
// at start and ended with err.
func (s *Shim) recordSleep(ctx context.Context, depth string, start time.Time, err error) {
	if m := s.instruments(); m != nil {
		recordDuration(ctx, m.sleep, start, err, SleepDepth.String(depth))
	}
}

func (s *Shim) instruments() *shimMetrics {
	if s == nil {
		return nil
	}
	return s.metrics.Load()
}

// recordDuration records on h the time since start, with error.type when err is set.
// The operation's own context may have ended; the measurement is recorded
// regardless.
func recordDuration(ctx context.Context, h metric.Float64Histogram, start time.Time, err error, attrs ...attribute.KeyValue) {
	if err != nil {
		attrs = append(attrs, ErrorType.String(errorType(err)))
	}
	h.Record(context.WithoutCancel(ctx), time.Since(start).Seconds(), metric.WithAttributes(attrs...))
}

// errorType is the ErrorType value of a failed operation's error, which may
// be the runtime API's status for a context that ended in the call.
func errorType(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded), status.Code(err) == codes.DeadlineExceeded:
		return "timeout"
	case errors.Is(err, context.Canceled), status.Code(err) == codes.Canceled:
		return "canceled"
	default:
		return "_OTHER"
	}
}
