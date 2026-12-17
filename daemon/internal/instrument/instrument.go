// Package instrument makes the daemon's own OpenTelemetry instruments: the count of Machines by
// state and the duration of each Driver operation. Their names, units and attributes are the
// catalogue of runtime-api.md §Telemetry; the runtime API's calls are measured by the gRPC server's
// instrumentation, not here.
package instrument

import (
	"context"
	"errors"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/garamsh/mvmd/daemon/internal/machine"
)

// Scope is the instrumentation scope of the daemon's own instruments.
const Scope = "github.com/garamsh/mvmd/daemon"

// The instruments' names.
const (
	// MachineCount is how many Machines the node holds, by state.
	MachineCount = "mvmd.machine.count"
	// DriverOperationDuration is how long a Driver operation took, by operation and outcome.
	DriverOperationDuration = "mvmd.driver.operation.duration"
)

// The instruments' attributes.
const (
	// MachineState is a Machine's state as runtime-api.md spells it: Created, Running, Paused,
	// Stopped or Faulted.
	MachineState = attribute.Key("mvmd.machine.state")
	// DriverName is the Driver's name as runtime info reports it.
	DriverName = attribute.Key("mvmd.driver.name")
	// DriverOperation is the Driver operation, the method's name in snake case.
	DriverOperation = attribute.Key("mvmd.driver.operation")
	// ErrorType is present only on an operation that failed: timeout for a deadline that passed,
	// canceled for a context that ended, _OTHER for any other error (OpenTelemetry's error.type).
	ErrorType = attribute.Key("error.type")
)

// states are the states MachineCount reports, each one every time, so a state no Machine is in
// reads 0 rather than vanishing.
var states = []machine.State{machine.StateCreated, machine.StateRunning, machine.StatePaused, machine.StateStopped, machine.StateFaulted}

// Lister lists the node's Machines; machine.Service is one.
type Lister interface {
	List(ctx context.Context) ([]machine.Machine, error)
}

// Machines registers MachineCount on meter, read from machines at each collection. A collection
// whose listing fails reports no MachineCount and returns the error to the SDK.
func Machines(meter metric.Meter, machines Lister) error {
	_, err := meter.Int64ObservableUpDownCounter(MachineCount,
		metric.WithDescription("How many Machines the node holds, by state."),
		metric.WithUnit("{machine}"),
		metric.WithInt64Callback(func(ctx context.Context, o metric.Int64Observer) error {
			all, err := machines.List(ctx)
			if err != nil {
				return err
			}
			counts := map[machine.State]int64{}
			for _, m := range all {
				counts[m.State]++
			}
			for _, s := range states {
				o.Observe(counts[s], metric.WithAttributes(MachineState.String(s.String())))
			}
			return nil
		}))
	return err
}

// errorType is the ErrorType value of a failed operation's error.
func errorType(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "_OTHER"
	}
}
