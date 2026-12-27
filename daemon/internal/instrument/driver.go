package instrument

import (
	"context"
	"io"
	"net"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// driverBuckets are DriverOperationDuration's bucket bounds, in seconds: a pause takes
// milliseconds, a boot or a snapshot seconds.
var driverBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}

// driver is a machine.Driver that records the duration of each operation of the Driver it wraps.
// It names every method, so a method added to machine.Driver fails to build here until it is
// measured.
type driver struct {
	next     machine.Driver
	name     attribute.KeyValue
	duration metric.Float64Histogram
}

// Driver wraps d so that each operation records DriverOperationDuration on meter. Info and Observe
// are passed through unmeasured: neither calls the VMM.
func Driver(d machine.Driver, meter metric.Meter) (machine.Driver, error) {
	h, err := meter.Float64Histogram(DriverOperationDuration,
		metric.WithDescription("How long a Driver operation took; a failed one carries error.type."),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(driverBuckets...))
	if err != nil {
		return nil, err
	}
	return &driver{next: d, name: DriverName.String(d.Info().Name), duration: h}, nil
}

// record records the operation op that started at start and ended with err.
func (d *driver) record(ctx context.Context, op string, start time.Time, err error) {
	attrs := []attribute.KeyValue{d.name, DriverOperation.String(op)}
	if err != nil {
		attrs = append(attrs, ErrorType.String(errorType(err)))
	}
	// The operation's own context may have ended; the measurement is recorded regardless.
	d.duration.Record(context.WithoutCancel(ctx), time.Since(start).Seconds(), metric.WithAttributes(attrs...))
}

func (d *driver) Info() machine.DriverInfo { return d.next.Info() }

func (d *driver) Observe(report func(machine.DriverEvent)) { d.next.Observe(report) }

func (d *driver) Describe(ctx context.Context, id machine.MachineID, spec machine.BootSpec) (machine.ProcessDescription, error) {
	start := time.Now()
	p, err := d.next.Describe(ctx, id, spec)
	d.record(ctx, "describe", start, err)
	return p, err
}

func (d *driver) Boot(ctx context.Context, id machine.MachineID, spec machine.BootSpec) error {
	start := time.Now()
	err := d.next.Boot(ctx, id, spec)
	d.record(ctx, "boot", start, err)
	return err
}

func (d *driver) GuestConn(ctx context.Context, id machine.MachineID, port uint32) (net.Conn, error) {
	start := time.Now()
	c, err := d.next.GuestConn(ctx, id, port)
	d.record(ctx, "guest_conn", start, err)
	return c, err
}

func (d *driver) Console(ctx context.Context, id machine.MachineID) (io.ReadWriteCloser, error) {
	start := time.Now()
	c, err := d.next.Console(ctx, id)
	d.record(ctx, "console", start, err)
	return c, err
}

func (d *driver) ConsoleLog(ctx context.Context, id machine.MachineID) (io.ReadCloser, error) {
	start := time.Now()
	r, err := d.next.ConsoleLog(ctx, id)
	d.record(ctx, "console_log", start, err)
	return r, err
}

func (d *driver) Shutdown(ctx context.Context, id machine.MachineID, grace time.Duration) error {
	start := time.Now()
	err := d.next.Shutdown(ctx, id, grace)
	d.record(ctx, "shutdown", start, err)
	return err
}

func (d *driver) Pause(ctx context.Context, id machine.MachineID) error {
	start := time.Now()
	err := d.next.Pause(ctx, id)
	d.record(ctx, "pause", start, err)
	return err
}

func (d *driver) Resume(ctx context.Context, id machine.MachineID) error {
	start := time.Now()
	err := d.next.Resume(ctx, id)
	d.record(ctx, "resume", start, err)
	return err
}

func (d *driver) AttachDisk(ctx context.Context, id machine.MachineID, dev machine.BlockDevice) error {
	start := time.Now()
	err := d.next.AttachDisk(ctx, id, dev)
	d.record(ctx, "attach_disk", start, err)
	return err
}

func (d *driver) DetachDisk(ctx context.Context, id machine.MachineID, disk machine.DiskID) error {
	start := time.Now()
	err := d.next.DetachDisk(ctx, id, disk)
	d.record(ctx, "detach_disk", start, err)
	return err
}

func (d *driver) Drive(ctx context.Context, id machine.MachineID, disk machine.DiskID) (machine.DriveState, error) {
	start := time.Now()
	s, err := d.next.Drive(ctx, id, disk)
	d.record(ctx, "drive", start, err)
	return s, err
}

func (d *driver) ResizeDisk(ctx context.Context, id machine.MachineID, disk machine.DiskID, sizeBytes uint64) error {
	start := time.Now()
	err := d.next.ResizeDisk(ctx, id, disk, sizeBytes)
	d.record(ctx, "resize_disk", start, err)
	return err
}

func (d *driver) Resize(ctx context.Context, id machine.MachineID, target machine.Resources) error {
	start := time.Now()
	err := d.next.Resize(ctx, id, target)
	d.record(ctx, "resize", start, err)
	return err
}

func (d *driver) AttachSharedMemory(ctx context.Context, id machine.MachineID) error {
	start := time.Now()
	err := d.next.AttachSharedMemory(ctx, id)
	d.record(ctx, "attach_shared_memory", start, err)
	return err
}

func (d *driver) DetachSharedMemory(ctx context.Context, id machine.MachineID) error {
	start := time.Now()
	err := d.next.DetachSharedMemory(ctx, id)
	d.record(ctx, "detach_shared_memory", start, err)
	return err
}

func (d *driver) HasSharedMemory(ctx context.Context, id machine.MachineID) (bool, error) {
	start := time.Now()
	has, err := d.next.HasSharedMemory(ctx, id)
	d.record(ctx, "has_shared_memory", start, err)
	return has, err
}

func (d *driver) Snapshot(ctx context.Context, id machine.MachineID) (machine.DriverSnapshot, error) {
	start := time.Now()
	s, err := d.next.Snapshot(ctx, id)
	d.record(ctx, "snapshot", start, err)
	return s, err
}

func (d *driver) DescribeRestore(ctx context.Context, id machine.MachineID, spec machine.BootSpec, files []string) (machine.ProcessDescription, error) {
	start := time.Now()
	p, err := d.next.DescribeRestore(ctx, id, spec, files)
	d.record(ctx, "describe_restore", start, err)
	return p, err
}

func (d *driver) Restore(ctx context.Context, id machine.MachineID, spec machine.BootSpec) error {
	start := time.Now()
	err := d.next.Restore(ctx, id, spec)
	d.record(ctx, "restore", start, err)
	return err
}
