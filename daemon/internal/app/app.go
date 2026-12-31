// Package app is micad's composition site: the one place that constructs the
// adapters, wires them to the inside and serves the runtime API. cmd/micad
// calls Main and holds nothing else, so a test reaches the wired graph the
// binary ships (stack-go.md §1 "Project envelope").
package app

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/grpc"

	"github.com/garamsh/mica/daemon/internal/api"
	"github.com/garamsh/mica/daemon/internal/api/handover"
	"github.com/garamsh/mica/daemon/internal/boltstore"
	"github.com/garamsh/mica/daemon/internal/bootclock"
	"github.com/garamsh/mica/daemon/internal/bootsetstore"
	"github.com/garamsh/mica/daemon/internal/catalog"
	"github.com/garamsh/mica/daemon/internal/claimfile"
	"github.com/garamsh/mica/daemon/internal/events"
	"github.com/garamsh/mica/daemon/internal/fencing"
	fencingmemory "github.com/garamsh/mica/daemon/internal/fencing/memory"
	"github.com/garamsh/mica/daemon/internal/guestchannel"
	"github.com/garamsh/mica/daemon/internal/hostcapacity"
	"github.com/garamsh/mica/daemon/internal/hostdir"
	"github.com/garamsh/mica/daemon/internal/hostnet"
	imagememory "github.com/garamsh/mica/daemon/internal/image/memory"
	"github.com/garamsh/mica/daemon/internal/instrument"
	"github.com/garamsh/mica/daemon/internal/layerdir"
	"github.com/garamsh/mica/daemon/internal/machine"
	machinememory "github.com/garamsh/mica/daemon/internal/machine/memory"
	"github.com/garamsh/mica/daemon/internal/nodecapacity"
	"github.com/garamsh/mica/daemon/internal/nodecapacity/held"
	capacitymemory "github.com/garamsh/mica/daemon/internal/nodecapacity/memory"
	"github.com/garamsh/mica/daemon/internal/sharedmemory"
	"github.com/garamsh/mica/daemon/internal/supervision"
	"github.com/garamsh/mica/daemon/internal/vmmboot"
	"github.com/garamsh/mica/lib/metrics"
	handoverclient "github.com/garamsh/mica/lib/runtimeapi/handover"
	"github.com/garamsh/mica/lib/telemetry"
)

// eventsKept is how many events the node holds for a client that resumes,
// which runtime info reports (ADR 0164).
const eventsKept = 1024

// wallClock is the host's wall clock, which a restored guest is set to.
type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now() }

// Substitutes are the in-memory adapters behind the ports when the
// configuration selects the memory driver, so that what a Machine needs on the
// node can be provided: images and disks. Supervisors is nil when the
// configuration names real supervision, and Driver and Guest are nil when it
// names a real Driver. Disks, Snapshots, Images, the Registry, the
// Converter, the Cache and the conversion Driver and Supervision are nil under
// it too: they are the real adapters then. Images is what a Machine's start
// locates an image in and Cache is where a pull publishes, so under the memory
// driver a pulled image is not one a Machine can boot; a test provides the one
// it boots.
type Substitutes struct {
	Driver                *machinememory.Driver
	Network               *machinememory.Network
	Disks                 *machinememory.Disk
	Images                *machinememory.ImageStore
	Snapshots             *machinememory.SnapshotStore
	DiskSnapshots         *machinememory.DiskSnapshotStore
	Guest                 *machinememory.Guest
	Claims                *machinememory.Claims
	Supervisors           *fencingmemory.Supervisors
	Registry              *imagememory.Registry
	Converter             *imagememory.Converter
	Cache                 *imagememory.Store
	ConversionDriver      *machinememory.Driver
	ConversionSupervision *machinememory.Supervision
	Capacity              *capacitymemory.Reader
	SharedMemory          *machinememory.SharedMemory
}

// App is the wired daemon.
type App struct {
	cfg      Config
	db       *boltstore.DB
	machines machine.Service
	deadline fencing.Service
	// supervisors are the Machines' supervisors.
	supervisors fencing.Supervisors
	images      images
	server      *api.Server
	// desk gives the descriptors on the second socket.
	desk *handover.Desk
	// registry is what the metrics address serves, and telemetry the
	// providers that feed it and export to OTLP when the environment says so.
	registry    *prometheus.Registry
	telemetry   *telemetry.Telemetry
	Substitutes *Substitutes
	// closeNetwork stops the host network adapter's background work; nil
	// when the node has no network configured.
	closeNetwork func()
	// shared is the node's directory of shared memory; nil when it has none.
	shared *sharedmemory.Directory

	ready chan struct{}
	// beforeReconcile, when set, runs before the reconciliation. Tests use it
	// to hold the daemon there.
	beforeReconcile func()
	// beforeServe, when set, runs with the gRPC server after the daemon is
	// ready and before it serves. Tests use it to end the daemon there.
	beforeServe func(*grpc.Server)
}

// New builds the graph: it opens the database and constructs every adapter the
// configuration selects. Nothing is served until Serve.
func New(cfg Config) (*App, error) {
	return build(cfg, func() (fencing.Clock, error) { return bootclock.New() })
}

// build is New with the clock the deadline and the boot identity read named by
// newClock, so a test outside the package can end a boot between two daemons.
func build(cfg Config, newClock func() (fencing.Clock, error)) (*App, error) {
	if err := cfg.check(); err != nil {
		return nil, fmt.Errorf("configuration: %w", err)
	}
	bootTimeout, err := cfg.bootTimeout()
	if err != nil {
		return nil, fmt.Errorf("configuration: %w", err)
	}
	callTimeout, err := cfg.callTimeout()
	if err != nil {
		return nil, fmt.Errorf("configuration: %w", err)
	}
	pullTimeout, err := cfg.pullTimeout()
	if err != nil {
		return nil, fmt.Errorf("configuration: %w", err)
	}
	clock, err := newClock()
	if err != nil {
		return nil, err
	}
	db, err := boltstore.Open(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	registry := metrics.New()
	tel, err := telemetry.New(context.Background(), telemetry.Config{Service: "micad", Registry: registry})
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	meter := tel.Meters.Meter(instrument.Scope)
	// The database and the telemetry stay open only for an App that is
	// returned, so every exit below closes them without saying so.
	built := false
	defer func() {
		if !built {
			_ = db.Close()
			_ = tel.Shutdown(context.Background())
		}
	}()

	sub := &Substitutes{
		Driver: machinememory.NewDriver(machine.DriverInfo{
			Name: "memory", Version: "1", CPUModel: "memory-cpu",
			// The limit of the VMM Drivers, so a node on the memory Driver refuses what one of them would.
			Limits:       machine.DriverLimits{MaxVCPUs: vmmboot.MaxVCPUs},
			Capabilities: []machine.Capability{machine.CapabilityDiskHotplug, machine.CapabilityCPUResize, machine.CapabilityMemoryResize, machine.CapabilitySnapshot, machine.CapabilityHostDirectory, machine.CapabilityNestedVirtualization},
		}),
		Network:       machinememory.NewNetwork(),
		Disks:         machinememory.NewDisk(),
		Images:        machinememory.NewImageStore(),
		Snapshots:     machinememory.NewSnapshotStore(),
		DiskSnapshots: machinememory.NewDiskSnapshotStore(),
		Guest:         machinememory.NewGuest(0),
		Claims:        machinememory.NewClaims(),
		Supervisors:   fencingmemory.NewSupervisors(nil),
		SharedMemory:  machinememory.NewSharedMemory(),
		Capacity:      capacitymemory.NewReader(nodecapacity.Capacity{CPUs: 4, MemoryBytes: 8<<30 + 1, StateTotalBytes: 100<<30 + 1, StateAvailableBytes: 60<<30 + 1}),
	}
	var network machine.Network = sub.Network
	var closeNetwork func()
	machineLimit := cfg.VMMUIDRange.Count
	var prefixes []netip.Prefix
	if n := cfg.Network; n != nil {
		hc, err := n.toHostnet(cfg.VMMUIDRange)
		if err == nil {
			err = hc.CheckForwarding(os.ReadFile)
		}
		if err == nil {
			var hn *hostnet.Network
			hn, err = hostnet.New(hc)
			network, closeNetwork = hn, hn.Close
			machineLimit = min(machineLimit, hc.MachineAddresses())
			for _, p := range []netip.Prefix{hc.IPv4Prefix, hc.IPv6Prefix} {
				if p.IsValid() {
					prefixes = append(prefixes, p)
				}
			}
		}
		if err != nil {
			return nil, err
		}
		sub.Network = nil
	}
	var supervisors fencing.Supervisors = sub.Supervisors
	var runDirs string
	if s := cfg.Supervision; s != nil {
		dir := s.Dir
		if dir == "" {
			dir = filepath.Join(cfg.StateDir, "machines")
		}
		runDirs = dir
		real, err := supervision.New(supervision.Config{Binary: s.Binary, Dir: dir, Cgroup: s.Cgroup, VMMCgroup: s.VMMCgroup})
		if err != nil {
			return nil, err
		}
		supervisors, sub.Supervisors = real, nil
	}
	// The selected real Driver replaces the in-memory Driver, and the Guest
	// Agent channel adapter over it, once measured, replaces the in-memory
	// Guest. Its Machines' run directories are the supervisors' (driver.md).
	var driver machine.Driver = sub.Driver
	var guest machine.Guest = sub.Guest
	var capacity nodecapacity.Reader = sub.Capacity
	kernels := machinememory.Kernels()
	bootSets := machinememory.BootSets()
	var bootFiles machine.BootFileChecker = &machinememory.BootFiles{}
	var addedSets machine.BootSetStore = machinememory.NewBootSetStore()
	if f, ok := cfg.vmm(); ok {
		kernels, bootSets, bootFiles = f.offered(), f.bootSets(), pinnedBootFiles{}
		if addedSets, err = bootsetstore.New(filepath.Join(cfg.StateDir, "boot-sets")); err != nil {
			return nil, err
		}
		d, err := f.driver(cfg.Driver, supervisors)
		if err != nil {
			return nil, err
		}
		driver, guest = d, nil
		sub.Driver, sub.Guest = nil, nil
		capacity, sub.Capacity = hostcapacity.New(cfg.StateDir), nil
	}
	if driver, guest, err = measured(driver, guest, meter); err != nil {
		return nil, err
	}
	// The one allocator of VMM users: the lifecycle's Machines and the
	// conversions of pulls draw from it, so they never share a user.
	uids := machine.NewUIDs(cfg.VMMUIDRange.ToUIDRange())
	// Images: the real Registry, converter channel and Image Store replace the
	// substitutes under a real Driver, and the Image Store is what the
	// lifecycle locates an image in.
	var imgs images
	var located machine.ImageStore = sub.Images
	if cfg.Conversion != nil {
		var store machine.ImageStore
		imgs, store, err = realImages(cfg, clock, uids, pullTimeout)
		if err != nil {
			return nil, err
		}
		located, sub.Images = store, nil
	} else {
		imgs = memoryImages(sub, uids, pullTimeout)
	}
	// Disks and Snapshots: the real Disk and Snapshot Store replace the
	// substitutes under a real Driver.
	var disks machine.Disk = sub.Disks
	var snapshots machine.SnapshotStore = sub.Snapshots
	var diskSnapshots machine.DiskSnapshotStore = sub.DiskSnapshots
	var claims machine.Claims = sub.Claims
	if cfg.Disk != nil {
		claims, sub.Claims = claimfile.New(cfg.Disk.MKFS), nil
		disks, snapshots, diskSnapshots, err = realStorage(cfg)
		if err != nil {
			return nil, err
		}
		sub.Disks, sub.Snapshots, sub.DiskSnapshots = nil, nil, nil
	}
	machineOpts := []machine.Option{machine.WithClaims(claims)}
	if h := cfg.HostDirectory; h != nil {
		host, err := hostdir.New(h.Root, h.Virtiofsd, cfg.StateDir, runDirs)
		if err != nil {
			return nil, err
		}
		machineOpts = append(machineOpts, machine.WithHostDirectories(host))
	}
	var reserved uint64
	var sharedDirectory *sharedmemory.Directory
	if m := cfg.SharedMemory; m != nil {
		reserved = m.MaxBytes
		var shared machine.SharedMemory = sub.SharedMemory
		if cfg.Driver != DriverMemory {
			if sharedDirectory, err = sharedmemory.New(m.Directory, cfg.StateDir, m.MaxBytes, hostcapacity.AvailableMemory); err != nil {
				return nil, err
			}
			defer func() {
				if !built {
					_ = sharedDirectory.Close()
				}
			}()
			shared, sub.SharedMemory = sharedDirectory, nil
		}
		machineOpts = append(machineOpts, machine.WithSharedMemory(shared))
	}
	if l := cfg.Layers; l != nil {
		layers, err := layerdir.New(l.Directory)
		if err != nil {
			return nil, err
		}
		machineOpts = append(machineOpts, machine.WithLayers(layers))
	}
	log := events.NewService(eventsKept)
	deadline := fencing.NewService(clock, db.Deadline(), supervisors, log, fencing.WithFences(db.Fences()))
	nodeCatalog := catalog.NewService(located, snapshots, db.Machines(), catalog.WithCallTimeout(callTimeout), catalog.WithBootSets(bootSets), catalog.WithAddedBootSets(addedSets), catalog.WithDiskSnapshots(diskSnapshots))
	machines := machine.NewService(driver, deadline, network, disks, located, snapshots, guest, wallClock{}, db.Machines(), deadline, uids, log, append(machineOpts, machine.WithBootTimeout(bootTimeout), machine.WithCatalog(nodeCatalog), machine.WithCallTimeout(callTimeout), machine.WithKernels(kernels), machine.WithBootFiles(bootFiles), machine.WithDiskSnapshots(diskSnapshots), machine.WithBootIdentity(clock), machine.WithFences(deadline))...)

	if err := instrument.Machines(meter, machines); err != nil {
		return nil, err
	}
	machinesHeld := func() (uint32, error) {
		all, err := machines.List(context.Background())
		return uint32(len(all)), err
	}
	desk := handover.New()
	built = true
	return &App{
		cfg:          cfg,
		db:           db,
		machines:     machines,
		deadline:     deadline,
		supervisors:  supervisors,
		images:       imgs,
		server:       api.New(machines, nodeCatalog, deadline, imgs.service, reportedInfo(driver.Info(), cfg), held.New(capacity, machineLimit, machinesHeld, reserved), log, api.WithKernels(kernels), api.WithMachinePrefixes(prefixes...), api.WithDesk(desk)),
		desk:         desk,
		registry:     registry,
		telemetry:    tel,
		Substitutes:  sub,
		closeNetwork: closeNetwork,
		shared:       sharedDirectory,
		ready:        make(chan struct{}),
	}, nil
}

// Ready is closed when the socket is listening, which is after the
// reconciliation.
func (a *App) Ready() <-chan struct{} { return a.ready }

// A start waits for the VMMs that are to end at most conversionsEndBy before it
// serves, all of them together. Each step that ends some has its time by when it
// is to be done, counted from the start of the first, so that one VMM that is
// stuck leaves the later steps the time to see theirs end.
const (
	restoreEndBy     = 3 * time.Second
	expiryEndBy      = 4 * time.Second
	conversionsEndBy = 5 * time.Second
)

// Serve ends the converter VMs a previous micad left, sweeps the Image Store
// (ADR 0007), restores the Machines from the state directory and reconciles
// the fencing deadline against them, then serves the runtime API on the
// socket until the context ends or the deadline's expiry loop fails, and
// watches for VMMs that end by themselves while it serves. No call
// is served before all of that has finished: the socket does not exist until
// then. It closes the database before it returns.
func (a *App) Serve(ctx context.Context) error {
	defer a.db.Close()
	defer func() {
		// Flushes what an OTLP exporter holds; the serving context has ended.
		flush, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = a.telemetry.Shutdown(flush)
	}()
	if a.closeNetwork != nil {
		defer a.closeNetwork()
	}
	if a.shared != nil {
		defer a.shared.Close()
	}
	if a.beforeReconcile != nil {
		a.beforeReconcile()
	}
	// A supervisor this micad does not speak to is found before anything is
	// changed, and the start is refused (ADR 0070).
	// A listing that fails is no list: the stage checks what it can list, and
	// Restore and the deadline's Reconcile list again and fault as they did.
	live, _ := a.supervisors.Live(ctx)
	if err := supervision.Incompatible(live); err != nil {
		return err
	}
	// What still ends is waited for once, over all the steps before the socket
	// opens. Watch goes on with it.
	began := time.Now()
	if err := a.machines.Restore(ctx, began.Add(restoreEndBy)); err != nil {
		return fmt.Errorf("restore the Machines: %w", err)
	}
	for _, id := range a.machines.Orphans(ctx) {
		slog.Warn("a supervisor no record holds was found and left running", "machine", id)
	}
	if err := a.deadline.Reconcile(ctx, a.machines, began.Add(expiryEndBy)); err != nil {
		return fmt.Errorf("reconcile the fencing deadline: %w", err)
	}
	// After Restore, which takes the users of the Machines from the allocator
	// that a converter's user is held in. No pull is running, so none is mistaken
	// for a leftover.
	if err := a.images.service.Sweep(ctx, began.Add(conversionsEndBy)); err != nil {
		return fmt.Errorf("sweep the Image Store: %w", err)
	}
	l, err := listen(a.cfg.Socket)
	if err != nil {
		return err
	}
	beside := a.cfg.Socket
	beside.Path = handoverclient.Socket(beside.Path)
	descriptors, err := listen(beside)
	if err != nil {
		_ = l.Close()
		return err
	}
	defer a.desk.Close()

	g := grpc.NewServer(
		grpc.UnaryInterceptor(api.Interceptor),
		grpc.StreamInterceptor(api.StreamInterceptor),
		grpc.StatsHandler(otelgrpc.NewServerHandler(
			otelgrpc.WithMeterProvider(a.telemetry.Meters),
			otelgrpc.WithTracerProvider(a.telemetry.Tracers),
			otelgrpc.WithPropagators(a.telemetry.Propagator),
		)),
	)
	a.server.Register(g)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Before a call is served, so that each waits its turn behind the guest's.
	a.machines.FindRestored(ctx)

	var wg sync.WaitGroup
	errs := make(chan error, 3)
	if addr := a.cfg.MetricsAddress; addr != "" {
		wg.Go(func() {
			if err := metrics.Serve(ctx, addr, a.registry); err != nil {
				errs <- fmt.Errorf("serve metrics on %s: %w", addr, err)
				cancel()
			}
		})
	}
	wg.Go(func() { a.images.service.Watch(ctx) })
	context.AfterFunc(ctx, func() { _ = descriptors.Close() })
	wg.Go(func() { a.desk.Serve(descriptors) })
	wg.Add(3)
	go func() {
		defer wg.Done()
		a.machines.Watch(ctx)
	}()
	go func() {
		defer wg.Done()
		if err := a.deadline.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			errs <- fmt.Errorf("fencing deadline: %w", err)
		}
		cancel()
	}()
	go func() {
		defer wg.Done()
		<-ctx.Done()
		a.server.Stop()
		g.GracefulStop()
	}()
	close(a.ready)
	if a.beforeServe != nil {
		a.beforeServe(g)
	}
	serveErr := g.Serve(l)
	if errors.Is(serveErr, grpc.ErrServerStopped) && ctx.Err() != nil {
		// The context ended, and the stopper above stopped the server,
		// before Serve began: that is a shutdown, not a failure.
		serveErr = nil
	}
	cancel()
	wg.Wait()
	close(errs)
	return errors.Join(append([]error{serveErr}, drain(errs)...)...)
}

func drain(c <-chan error) []error {
	var out []error
	for err := range c {
		out = append(out, err)
	}
	return out
}

// Main is the binary: it reads the configuration named by -config, serves
// until interrupted, and returns the process's exit code. It logs once, here.
func Main(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("micad", flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("config", "", "path of the configuration file")
	check := fs.Bool("check", false, "check the configuration and the host, print what was checked, and exit without starting")
	backup := fs.String("backup", "", "copy the state directory's database to this file, which must not exist, and exit; micad must be stopped")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *path == "" {
		fmt.Fprintln(stderr, "micad: -config is required")
		return 2
	}
	cfg, err := LoadConfig(*path)
	if err != nil {
		fmt.Fprintln(stderr, "micad:", err)
		return 1
	}
	if *check {
		covered, err := cfg.CheckHost()
		if err != nil {
			fmt.Fprintln(stderr, "micad:", err)
			return 1
		}
		fmt.Fprintf(stderr, "micad: the configuration is valid; %s\n", covered)
		return 0
	}
	if *backup != "" {
		n, err := boltstore.Backup(cfg.StateDir, *backup)
		if err != nil {
			fmt.Fprintln(stderr, "micad:", err)
			return 1
		}
		fmt.Fprintf(stderr, "micad: wrote %d bytes of %s to %s\n", n, filepath.Join(cfg.StateDir, "micad.db"), *backup)
		return 0
	}
	a, err := New(cfg)
	if err != nil {
		fmt.Fprintln(stderr, "micad:", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := a.Serve(ctx); err != nil {
		fmt.Fprintln(stderr, "micad:", err)
		return 1
	}
	return 0
}

// reportedInfo is the Driver's info as the runtime API reports it: a node that
// allows no host directory does not report the capability, though its Driver
// has it, so that a client learns the node's answer without a create (ADR 0110),
// and one that shares memory with guests reports that it does.
func reportedInfo(info machine.DriverInfo, cfg Config) machine.DriverInfo {
	if cfg.HostDirectory == nil {
		info.Capabilities = slices.DeleteFunc(slices.Clone(info.Capabilities), func(c machine.Capability) bool { return c == machine.CapabilityHostDirectory })
	}
	if cfg.SharedMemory != nil && info.SharesMemory(info.Version) {
		info.Capabilities = append(slices.Clone(info.Capabilities), machine.CapabilitySharedMemory)
	}
	return info
}

// measured wraps the Machines' Driver so that each of its operations records
// mica.driver.operation.duration, and answers the Guest: the memory one as
// given, or, where guest is nil, the Guest Agent channel over the wrapped
// Driver, so that each connection the channel opens is measured as guest_conn.
func measured(driver machine.Driver, guest machine.Guest, meter metric.Meter) (machine.Driver, machine.Guest, error) {
	driver, err := instrument.Driver(driver, meter)
	if err != nil {
		return nil, nil, err
	}
	if guest == nil {
		guest = guestchannel.NewGuest(driver)
	}
	return driver, guest, nil
}
