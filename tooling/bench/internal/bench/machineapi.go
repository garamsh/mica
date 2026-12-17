package bench

import (
	"context"
	"fmt"
	"time"

	"github.com/garamsh/mvmd/lib/machineapi"
)

// The waits of the backends: a condition is polled every retryWait, or watchWait for one the API
// server reports, until it holds or waitCap passes, the cap a scenario waits for at most.
const (
	retryWait = 50 * time.Millisecond
	watchWait = 250 * time.Millisecond
	waitCap   = 120 * time.Second
)

// MachineAPI is the Backend that runs the scenarios through a Machine API: each operation is a
// call of the machineapi client, and the waits poll until their condition holds.
type MachineAPI struct {
	client *machineapi.Client
}

// NewMachineAPI returns the Backend that runs a client's calls.
func NewMachineAPI(client *machineapi.Client) *MachineAPI {
	return &MachineAPI{client: client}
}

// Create makes the Machine name of spec, asking for its image, CPU and memory as given.
func (b *MachineAPI) Create(ctx context.Context, name string, spec Spec) error {
	_, _, err := b.client.CreateMachine(ctx, name, machineapi.Spec{
		Image:         spec.Image,
		CPU:           spec.CPU,
		MemoryBytes:   spec.MemoryBytes,
		RootDiskBytes: spec.RootDiskBytes,
	})
	return err
}

// FirstResponse waits until the Machine name answers an exec of true, the poll covering the
// Machine's start: a server answers an exec to a Machine that is not running with an error, and
// the wait retries it until the exec succeeds or waitCap passes.
func (b *MachineAPI) FirstResponse(ctx context.Context, name string) error {
	if err := until(ctx, retryWait, waitCap, func() (bool, error) {
		_, err := b.client.Exec(ctx, name, machineapi.ExecRequest{Command: []string{"true"}})
		return err == nil, err
	}); err != nil {
		return fmt.Errorf("the first exec answer: %w", err)
	}
	return nil
}

// Sleep stops the Machine name with no grace and returns once it reports stopped, or waitCap
// passes.
func (b *MachineAPI) Sleep(ctx context.Context, name string) error {
	if _, err := b.client.StopMachine(ctx, name, machineapi.StopRequest{}); err != nil {
		return err
	}
	if err := until(ctx, retryWait, waitCap, func() (bool, error) {
		m, err := b.client.Machine(ctx, name)
		if err != nil {
			return false, err
		}
		return m.Status.Phase == machineapi.PhaseStopped, nil
	}); err != nil {
		return fmt.Errorf("waiting for the Machine to report stopped: %w", err)
	}
	return nil
}

// Wake starts the stopped Machine name.
func (b *MachineAPI) Wake(ctx context.Context, name string) error {
	_, err := b.client.StartMachine(ctx, name)
	return err
}

// Delete removes the Machine name.
func (b *MachineAPI) Delete(ctx context.Context, name string) error {
	return b.client.DeleteMachine(ctx, name)
}

// until calls cond every interval until it reports done, until ctx ends or cap passes. An error
// cond answers is a sign that the condition is not met yet, so it is retried. A ctx that ends
// returns its own error; when cap passes until returns an error saying it timed out, with the
// error cond answered last.
func until(ctx context.Context, interval, cap time.Duration, cond func() (bool, error)) error {
	deadline := time.Now().Add(cap)
	for {
		done, err := cond()
		if done {
			return nil
		}
		if !time.Now().Before(deadline) {
			if err != nil {
				return fmt.Errorf("timed out after %s: %w", cap, err)
			}
			return fmt.Errorf("timed out after %s", cap)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}
