// Command mica-host runs computers on one host without Kubernetes (ADR 0265).
// It keeps each as a Sandbox in its state directory, makes, keeps and deletes
// the VM and containers of each on the host's micads, whose fencing deadline it
// arms, serves the administration socket where programs put, read, list and
// delete the Sandboxes and the client sockets, and serves the computers on the
// latter.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	"sigs.k8s.io/agent-sandbox/api/v1beta1"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/host/internal/node/oci"
	"github.com/garamsh/mica/host/internal/onehost/administration"
	"github.com/garamsh/mica/host/internal/onehost/clientsocket"
	"github.com/garamsh/mica/host/internal/onehost/config"
	"github.com/garamsh/mica/host/internal/onehost/keeper"
	"github.com/garamsh/mica/host/internal/onehost/signatures"
	"github.com/garamsh/mica/host/internal/onehost/store"
	"github.com/garamsh/mica/host/internal/unixsocket"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// fencingDeadline is what the micads' deadline is armed for, again at each
// start and each quarter of it. No other host can run these computers, so it
// guards nothing here (ADR 0265 item 8).
const fencingDeadline = 365 * 24 * time.Hour

// stopGrace is how long the calls in progress have to end when mica-host stops.
const stopGrace = 5 * time.Second

func main() {
	path := flag.String("config", config.DefaultPath, "the configuration file, in JSON")
	flag.Parse()
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	err := run(ctx, *path, log)
	stop()
	if err != nil {
		log.Error("mica-host", "error", err)
		os.Exit(1)
	}
}

// run serves until ctx ends. The computers run on without it.
func run(ctx context.Context, path string, log *slog.Logger) error {
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	// The objects hold what their containers' variables do.
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(cfg.StateDir, 0o700); err != nil {
		return err
	}
	// Opened first: its lock keeps a second mica-host from everything below.
	sandboxes, err := store.Open(filepath.Join(cfg.StateDir, "sandboxes"))
	if err != nil {
		return err
	}
	defer sandboxes.Close()
	if err := runtimesNamed(sandboxes.List(""), cfg.Runtimes); err != nil {
		return err
	}
	checker, err := signatures.NewChecker(cfg.TrustPolicy, oci.New(&http.Client{}))
	if err != nil {
		return err
	}

	runtimes := node.Runtimes{}
	for name, socket := range cfg.Runtimes {
		conn, err := node.DialRuntime(ctx, name, socket, nil, node.RuntimeRetry, log)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return fmt.Errorf("the micad %s: %w", name, err)
		}
		defer conn.Close()
		runtimes[name] = v1alpha2.NewRuntimeServiceClient(conn)
	}
	shim, err := node.NewShim(filepath.Join(cfg.StateDir, "machines.json"), runtimes, log, 0)
	if err != nil {
		return err
	}
	defer shim.Close()
	if err := shim.SetMachineSizing(node.DefaultMachineDefaults, sandboxes); err != nil {
		return err
	}
	fencer, err := node.NewFencer(runtimes, fencingDeadline, nil, log)
	if err != nil {
		return err
	}
	if err := fencer.Arm(ctx); err != nil {
		log.Warn("the fencing deadline is not armed on every micad, which starts no computer until it is: it is tried again", "error", err)
	}
	sayUnkept(ctx, shim, runtimes, sandboxes, log)

	plugins, closeDevices, err := openPlugins(cfg, shim, sandboxes, log)
	if err != nil {
		return err
	}
	defer closeDevices()

	sockets, err := clientsocket.Open(filepath.Join(cfg.StateDir, "sockets"), cfg.SocketDir, log)
	if err != nil {
		return err
	}
	sessions, err := node.NewSessions(shim, node.SessionOptions{Authz: sockets, Pods: sandboxes, Dir: filepath.Join(cfg.StateDir, "sessions")}, log)
	if err != nil {
		return err
	}
	// The sessions end before the connections that tell their clients so.
	defer sockets.Close()
	defer sessions.Close()
	computers := node.NewNodeAPI(shim, sockets, sockets, sandboxes, node.PortOptions{Book: node.NewPortBook(sandboxes)}, log)
	// The directory of these is made first: others pass through it, and it may
	// be below the administration socket's, which is made for its user alone.
	if err := sockets.Serve(computers); err != nil {
		return err
	}
	lis, err := unixsocket.Listen(cfg.Socket.Path, cfg.Socket.Permissions())
	if err != nil {
		return err
	}
	keep := keeper.New(sandboxes, shim, checker, log)
	srv := &http.Server{
		Handler: administration.New(administration.Options{
			Store: sandboxes, Sockets: sockets, Runtimes: slices.Sorted(maps.Keys(runtimes)), Signatures: checker, Changed: keep.Nudge, Log: log,
		}),
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}

	ctx, cancel := context.WithCancel(ctx)
	var loops sync.WaitGroup
	// The loops end before the shim and the store that they write to.
	defer loops.Wait()
	defer cancel()
	// It moves no VM by itself: it finishes what an end of this program cut
	// short of a suspend or a wake, and deletes the snapshots left of them.
	slept := node.NewDiskSleeper(shim, node.DiskSleeperOptions{}, log)
	for _, loop := range []func(context.Context){keep.Run, fencer.Run, slept.Run, plugins.Run, node.NewReporter(shim, sandboxes, "", 0, log).Run} {
		loops.Go(func() { loop(ctx) })
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(lis) }()
	log.Info("serving the administration socket", "socket", cfg.Socket.Path, "runtimes", slices.Sorted(maps.Keys(runtimes)))
	select {
	case err := <-served:
		return fmt.Errorf("serve the administration socket: %w", err)
	case <-ctx.Done():
	}
	ending, end := context.WithTimeout(context.WithoutCancel(ctx), stopGrace)
	defer end()
	if err := srv.Shutdown(ending); err != nil {
		_ = srv.Close()
	}
	return nil
}

// openPlugins answers what gives the computers the plugins that their Sandboxes
// list, with the devices that the configuration allows, and what ends the
// devices.
func openPlugins(cfg *config.Config, shim *node.Shim, sandboxes *store.Store, log *slog.Logger) (*node.Plugins, func(), error) {
	var computers *node.Computers
	end := func() {}
	if cfg.Devices != nil {
		readers, err := cfg.Devices.Readers()
		if err != nil {
			return nil, nil, fmt.Errorf("devices.%w", err)
		}
		if computers, end, err = node.OpenComputers(shim, readers, cfg.Runtimes, log); err != nil {
			return nil, nil, err
		}
	}
	plugins, err := node.NewPlugins(shim, sandboxes, nil, node.PluginOptions{
		Registry: oci.New(&http.Client{}), Policies: trustPolicy(cfg.TrustPolicy), Dir: filepath.Join(cfg.StateDir, "plugins"), Computers: computers,
	}, log)
	if err != nil {
		end()
		return nil, nil, err
	}
	return plugins, end, nil
}

// trustPolicy is the configuration's, for the plugins.
type trustPolicy workspaceapi.TrustPolicySpec

func (p trustPolicy) TrustPolicy(context.Context) (workspaceapi.TrustPolicySpec, bool, error) {
	return workspaceapi.TrustPolicySpec(p), true, nil
}

// runtimesNamed refuses a configuration that lacks the micad of a kept
// Sandbox, naming both: nothing could run or delete that computer.
func runtimesNamed(sandboxes []*v1beta1.Sandbox, runtimes map[string]string) error {
	var missing []error
	for _, sandbox := range sandboxes {
		name := ""
		if class := sandbox.Spec.PodTemplate.Spec.RuntimeClassName; class != nil {
			name = *class
		}
		if _, ok := runtimes[name]; !ok {
			missing = append(missing, fmt.Errorf("the configuration's runtimes have no %q, which the Sandbox %s/%s names", name, sandbox.Namespace, sandbox.Name))
		}
	}
	return errors.Join(missing...)
}

// sayUnkept logs each Machine of the micads that no Sandbox names. It is left
// alone: another program may have made it.
func sayUnkept(ctx context.Context, shim *node.Shim, runtimes node.Runtimes, sandboxes *store.Store, log *slog.Logger) {
	kept := map[string]bool{}
	for _, sandbox := range sandboxes.List("") {
		kept[string(sandbox.UID)] = true
	}
	for name, runtime := range runtimes {
		held, err := runtime.ListMachines(ctx, &v1alpha2.ListMachinesRequest{})
		if err != nil {
			log.Warn("the Machines of a micad were not listed, so one that no Sandbox names is not found", "runtime", name, "error", err)
			continue
		}
		for _, machine := range held.GetMachines() {
			if !kept[machine.GetId()] && !shim.HoldsMachine(machine.GetId()) {
				log.Warn("a Machine has no Sandbox here, and is left as it is", "runtime", name, "machine", machine.GetId())
			}
		}
	}
}
