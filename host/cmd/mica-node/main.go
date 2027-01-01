// Command mica-node is the node agent of a cluster node (ADR 0155): it serves
// the shim API containerd's shim calls (ADR 0126), keeps each Pod's VM on
// the micad of the Pod's runtime handler, whose fencing deadline it arms and
// renews (ADR 0195), serves the node API on those VMs
// over TLS 1.3 (ADR 0125), writes on each VM's Sandbox the node API's
// endpoint and the guest's health (ADR 0118 items 2 and 4), sleeps an idle
// VM in memory or on the node's disk (ADR 0167), gives the egress gateway
// its VMs and the hosts of their EgressPolicies (ADR 0118 items 6 and 7) and
// the ModelProviders those name (ADR 0229), serves the gateway's sockets of
// containers that are no VM as a CSI driver (ADR 0261), reclaims from each handler's micad
// what nothing owns any more after a grace (ADR 0176), and serves its metrics
// and exports its spans as ADR 0161 says.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/garamsh/sluice/egressapi"
	"google.golang.org/grpc"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/host/internal/node/door"
	"github.com/garamsh/mica/host/internal/node/nodeauth"
	"github.com/garamsh/mica/host/internal/node/oci"
	"github.com/garamsh/mica/host/internal/nodecheck"
	"github.com/garamsh/mica/lib/metrics"
	"github.com/garamsh/mica/lib/release"
	"github.com/garamsh/mica/lib/runtimeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/shimapi"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
)

// handlerSockets is the repeated --runtime flag: handler=socket pairs.
type handlerSockets map[string]string

func (h handlerSockets) String() string {
	pairs := make([]string, 0, len(h))
	for name, socket := range h {
		pairs = append(pairs, name+"="+socket)
	}
	return strings.Join(pairs, ",")
}

func (h handlerSockets) Set(v string) error {
	name, socket, ok := strings.Cut(v, "=")
	if !ok || name == "" || !filepath.IsAbs(socket) {
		return fmt.Errorf("%q is not handler=/absolute/socket", v)
	}
	if _, dup := h[name]; dup {
		return fmt.Errorf("handler %q is given twice", name)
	}
	h[name] = socket
	return nil
}

func main() {
	if err := run(); err != nil {
		slog.Error("mica-node", "error", err)
		os.Exit(1)
	}
}

func run() error {
	runtimes := handlerSockets{}
	var (
		shimSocket = flag.String("shim-socket", shimapi.DefaultSocket, "the Unix socket the shim API is served on, reachable by root alone")
		statePath  = flag.String("state", "/var/lib/mica-node/state.json", "the file the node agent keeps its records of Pods and VMs in")
		configPath = flag.String("node-api-config", "", "the node agent's configuration file, whose nodeAPI section sets the node API's TLS, authentication and authorization and whose metricsAddress the address its metrics are served on; without it neither is served")
		apiAddress = flag.String("node-api-address", ":7443", "the TCP address the node API is served on")
		kubeletCfg = flag.String("kubelet-kubeconfig", "", "the kubelet's kubeconfig on the host, whose client certificate (system:node:<name>) reads a Pod's image pull secrets; without it, or when it is absent, a Pod that names an image pull secret has its pulls refused")
		nodeName   = flag.String("node-name", os.Getenv("NODE_NAME"), "the node's name, in each authorization decision's context")
		idleAfter  = flag.Duration("idle-after", 0, "pause a VM in memory once it has had no node API call, wake-port connection or exec for this long; 0 never pauses one for being idle")
		diskAfter  = flag.Duration("disk-after", 0, "move a VM paused in memory this long to the node's disk, ending its VMM; 0 moves one only when the wake reserve runs short")
		reserve    = flag.String("wake-reserve", "0", "the memory, as a Kubernetes quantity such as 4Gi, that kubelet's reserved memory holds back for VMs woken from the node's disk until their Pod's memory request grows back")
		sleepMem   = flag.String("disk-sleep-memory", "16Mi", "the memory request, as a Kubernetes quantity, a Pod's container is shrunk to while its VM sleeps on the node's disk")
		wakeHost   = flag.String("wake-host", "", "the address the node ports a Pod's "+node.AnnotationWakePorts+" annotation names are served on; empty is every address of the node")
		endpoint   = flag.String("node-api-endpoint", "", "the node API's address as callers reach it, written on each Sandbox the node runs in the annotation "+node.AnnotationNodeEndpoint+"; empty is https:// and $NODE_IP with --node-api-address's port")
		egressCtl  = flag.String("egress-control", "", "the egress gateway's control socket, such as /run/sluice/control.sock, where the node agent sets the gateway's table of its VMs and the hosts of their EgressPolicies; empty sets none")
		egressAt   = flag.String("egress-listen", "", "the IPv4 address the egress gateway listens on, which micad's network.gateway.address names; required with --egress-control")
		forbidden  = flag.String("egress-forbidden", "", "comma-separated prefixes no destination of the gateway's may resolve into, such as the cluster's Service, Pod and node ranges, beside the Machine prefixes each handler's micad reports; empty, no VM is given the internet")
		internal   = flag.String("egress-internal", "", "comma-separated <name>:<port> or <address>:<port> destinations that may be at an internal address for a VM whose EgressPolicy's hosts name the same one")
		secretsNS  = flag.String("egress-secret-namespace", "", "the egress gateway's namespace, whose Secrets hold the keys of the ModelProviders, which the node agent seals to the gateway's key and binds for the VMs whose EgressPolicy names them; empty binds no provider")
		doorSocket = flag.String("container-sockets", "", "the Unix socket the CSI driver "+door.DriverName+" is served on, reachable by root alone, which gives a container that is no VM a socket of the egress gateway; needs --egress-control; empty serves none")
		keepGrace  = flag.Duration("suspend-keep-grace", node.DefaultSuspendKeepGrace, "how long after a Suspended Sandbox's VM was kept the node agent keeps its snapshot though the Sandbox read does not yet name it or show it Suspended; above zero")
		reclaimAt  = flag.Duration("reclaim-after", 30*time.Minute, "how long a Machine or snapshot the node agent made stays found with no owner, its Pod, SandboxSnapshot or SandboxTemplate gone, before it is deleted from its handler's micad; above zero")
		bakeBudget = flag.String("template-disk-budget", "0", "the most disk, as a Kubernetes quantity such as 20Gi, the node's template snapshots hold together, the least used dropped first past it; 0 is no budget")
		vcpus      = flag.Uint("default-vcpus", uint(node.DefaultMachineDefaults.VCPUs), "the vCPUs of a container's VM whose container has no CPU limit")
		memory     = flag.String("default-memory", "1Gi", "the memory, as a Kubernetes quantity in whole multiples of 2Mi, of a container's VM whose container has no memory limit")
		rootDisk   = flag.String("default-root-disk", "16Gi", "the root disk, as a Kubernetes quantity in whole multiples of 1Mi, of a container's VM whose container has no ephemeral-storage limit or request")
		fenceFor   = flag.Duration("fencing-deadline", node.DefaultDeadlineLength, "the length the node agent renews each handler's fencing deadline to, a quarter of it apart: a VM outlives the node agent by at most this much, and outlives a restart of it shorter than this (ADR 0195); above zero")
		kubeletDir = flag.String("kubelet-root", node.DefaultKubeletRoot, "the kubelet's root directory on the node, its --root-dir, below which a Pod's claims are mounted")
		hostRoot   = flag.String("host-root", "/", "where the host's root file system is, whose /dev, /proc, /sys and /lib/modules the node's requirements are checked in; a Pod mounts the host's / there")
	)
	criSocket := flag.String("cri-socket", "", "the CRI socket of the node's containerd, such as /run/containerd/containerd.sock, through which prepare fetches an image for the kubelet; empty refuses prepare")
	deviceOpts := addDeviceFlags(flag.CommandLine)
	flag.Var(runtimes, "runtime", "handler=socket: the runtime API socket of the micad that runs the VMs of a containerd runtime handler, such as mica-light=/run/mica/light/micad.sock; repeated, one per handler")
	flag.Parse()
	if len(runtimes) == 0 {
		return errors.New("no --runtime is given: the node serves no handler")
	}
	diskOpts, err := diskSleeperOptions(*diskAfter, *reserve, *sleepMem)
	if err != nil {
		return err
	}
	defaults, err := machineDefaults(*vcpus, *memory, *rootDisk)
	if err != nil {
		return err
	}
	egressOpts, err := egressOptions(*egressCtl, *egressAt, *forbidden, *internal, *secretsNS)
	if err != nil {
		return err
	}
	if *doorSocket != "" && (*egressCtl == "" || !filepath.IsAbs(*doorSocket)) {
		return fmt.Errorf("--container-sockets %q is not an absolute path beside --egress-control", *doorSocket)
	}
	if *keepGrace <= 0 {
		return fmt.Errorf("--suspend-keep-grace %s is not above zero", *keepGrace)
	}
	if *reclaimAt <= 0 {
		return fmt.Errorf("--reclaim-after %s is not above zero: nothing is deleted without a grace", *reclaimAt)
	}
	budget, err := templateDiskBudget(*bakeBudget)
	if err != nil {
		return err
	}
	deviceCfg, devicesOn, err := deviceOpts.config()
	if err != nil {
		return err
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	metricsAddress := ""
	if *configPath != "" {
		if metricsAddress, err = nodeauth.LoadMetricsAddress(*configPath); err != nil {
			return err
		}
	}
	registry := metrics.New()
	tel, err := newTelemetry(ctx, registry)
	if err != nil {
		return err
	}
	defer shutdownTelemetry(ctx, tel)

	clients := node.Runtimes{}
	for name, socket := range runtimes {
		conn, err := dialRuntime(ctx, name, socket, runtimeDialOptions(tel), runtimeRetry, log)
		if err != nil {
			return fmt.Errorf("runtime of handler %s: %w", name, err)
		}
		defer conn.Close()
		clients[name] = v1alpha2.NewRuntimeServiceClient(conn)
	}
	if *fenceFor <= 0 {
		return fmt.Errorf("--fencing-deadline %s is not above zero", *fenceFor)
	}
	if err := os.MkdirAll(filepath.Dir(*statePath), 0o700); err != nil {
		return fmt.Errorf("state directory: %w", err)
	}
	shim, err := node.NewShim(*statePath, clients, log, 0)
	if err != nil {
		return err
	}
	defer shim.Close()
	if err := shim.Instrument(tel.Meters.Meter(node.TelemetryScope)); err != nil {
		return err
	}

	api, apiErr := nodeauth.InCluster()
	var pods node.PodReader
	if apiErr != nil {
		log.Warn("the node agent reaches no API server: it writes nothing on Sandboxes, every VM takes the default root disk, and the node API refuses exec, files and the terminal", "error", apiErr)
	} else {
		pods = api
	}
	shim.SetPullSecrets(pullSecretReader(*kubeletCfg, log))
	if *criSocket != "" {
		images, err := node.DialCRIImages(*criSocket)
		if err != nil {
			return fmt.Errorf("--cri-socket: %w", err)
		}
		defer images.Close()
		shim.SetImageStore(images)
	}
	if err := shim.SetMachineSizing(defaults, pods); err != nil {
		return err
	}
	var claims node.ClaimReader
	if api != nil {
		claims = api
		shim.SetPullEvents(api)
	}
	if err := shim.SetClaims(claims, *kubeletDir, *hostRoot); err != nil {
		return err
	}
	fencer, lease, err := newFencer(ctx, clients, *fenceFor, api, *nodeName, log)
	if err != nil {
		return err
	}
	// Armed before the shim API is served, so a Pod's first start is not
	// refused for a deadline not yet armed (ADR 0195).
	if err := fencer.Arm(ctx); err != nil {
		log.Warn("the fencing deadline is not armed on every handler: its micad refuses a start until a renewal reaches it, which is tried again", "error", err)
	}
	var nodeAPI *nodeauth.Server
	apiEndpoint := ""
	if *configPath != "" {
		if apiEndpoint, err = nodeAPIEndpoint(*endpoint, *apiAddress, os.Getenv("NODE_IP")); err != nil {
			log.Warn("the node API's endpoint is not written on Sandboxes", "error", err)
		}
		nodeAPI, err = nodeauth.NewServer(ctx, nodeauth.Options{
			ConfigPath:  *configPath,
			Address:     *apiAddress,
			Endpoint:    apiEndpoint,
			NodeName:    *nodeName,
			Shim:        shim,
			APIServer:   func() (*nodeauth.APIServer, error) { return api, apiErr },
			Pods:        pods,
			Log:         log,
			Middleware:  nodeAPIMiddleware(tel, *apiAddress),
			SessionsDir: filepath.Join(filepath.Dir(*statePath), "sessions"),
		})
		if err != nil {
			return fmt.Errorf("the node API: %w", err)
		}
	} else {
		log.Warn("no --node-api-config is given: the node API is not served")
	}

	var snapshots *node.Snapshotter
	var suspends *node.Suspender
	// The release window (ADR 0188): the shim's is checked at its Info, the
	// controller's read from the RuntimeClasses of the node's handlers.
	window := node.NewWindow(release.Version())
	shim.SetWindow(window)
	var windows *node.WindowReporter
	if api != nil && *nodeName != "" {
		windows = node.NewWindowReporter(window, api, api, api, *nodeName, slices.Sorted(maps.Keys(clients)), 0, log)
	}
	switch {
	case api == nil:
	case *nodeName == "":
		log.Warn("neither --node-name nor NODE_NAME names the node: SandboxSnapshots are not taken here, no VM is restored from one, and a Suspended Sandbox's VM is not kept")
	default:
		// Made before the shim API is served, so a Pod's create already
		// restores from the SandboxSnapshot its Sandbox names.
		snapshots = node.NewSnapshotter(shim, api, api, api, *nodeName, 0, log)
		// Made before the shim API is served too, so a Pod's create already
		// restores from its Suspended Sandbox's snapshot (ADR 0187).
		suspends = node.NewSuspender(shim, api, api, *nodeName, 0, *keepGrace, log)
	}
	var templates *node.Templates
	var reclaimer *node.Reclaimer
	var plugins *node.Plugins
	if api != nil {
		var computers *node.Computers
		if devicesOn {
			// Made before the shim API is served, so every sleep and wake is told to it.
			var end func()
			if computers, end, err = newComputers(shim, deviceCfg, runtimes, log); err != nil {
				return err
			}
			defer end()
		}
		if plugins, err = node.NewPlugins(shim, api, api, node.PluginOptions{
			Registry: oci.New(&http.Client{}),
			Policies: api,
			Dir:      filepath.Join(filepath.Dir(*statePath), "plugins"),
			Endpoint: apiEndpoint,

			Computers: computers,
		}, log); err != nil {
			return err
		}
		// Made before the shim API is served too, so a Pod's create already
		// starts from its template's snapshot.
		templates = node.NewTemplates(shim, api, api, node.TemplateOptions{Plugins: plugins, DiskBudget: budget}, log)
		if reclaimer, err = node.NewReclaimer(shim, api, api, api, api, node.ReclaimOptions{Grace: *reclaimAt, Node: *nodeName}, log); err != nil {
			return err
		}
	} else {
		log.Warn("the node agent reaches no API server: nothing is reclaimed from the handlers' micad, since no owner can be read")
	}

	lis, err := listenRootOnly(*shimSocket)
	if err != nil {
		return err
	}
	srv := grpc.NewServer(shimServerOptions(tel)...)
	v1alpha1.RegisterShimServiceServer(srv, shim)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make(chan error, 4)
	go func() {
		<-ctx.Done()
		stopWithin(srv, shimStopGrace)
	}()
	go func() {
		log.Info("serving the shim API", "socket", *shimSocket, "handlers", runtimes.String())
		if err := srv.Serve(lis); err != nil {
			errs <- fmt.Errorf("serve the shim API: %w", err)
			return
		}
		errs <- nil
	}()
	if lease != nil {
		go lease.Run(ctx)
	}
	go fencer.Run(ctx)
	if api != nil {
		reporter := node.NewReporter(shim, api, apiEndpoint, 0, log)
		go reporter.Run(ctx)
		wake := node.NewWakeProxy(shim, api, *wakeHost, *hostRoot, 0, log)
		go wake.Run(ctx)
		go plugins.Run(ctx)
	}
	servers := 1
	switch {
	case *egressCtl == "":
	case api == nil && *doorSocket != "":
		return fmt.Errorf("--container-sockets needs the API server: %w", apiErr)
	case api == nil:
		log.Warn("the node agent reaches no API server: it reads no EgressPolicy, and the egress gateway gets no table from it")
	default:
		if egressOpts.NodeAPI, err = node.NodeAPIService(apiEndpoint, *apiAddress, os.Getenv("NODE_IP"), egressOpts.Listen); err != nil {
			log.Warn("no workspace reaches this node's node API through the egress gateway", "error", err)
		}
		egress := node.NewEgress(shim, api, api, api, api, egressapi.NewClient(*egressCtl), egressOpts, 0, log)
		if *doorSocket != "" {
			serve, err := containerSockets(*doorSocket, door.Options{
				KubeletRoot: *kubeletDir,
				Dir:         filepath.Join(filepath.Dir(*egressCtl), "doors"),
				StateDir:    filepath.Join(filepath.Dir(*statePath), "doors"),
				Node:        *nodeName,
				VMHandlers:  slices.Sorted(maps.Keys(clients)),
			}, api, egress, log)
			if err != nil {
				return fmt.Errorf("--container-sockets: %w", err)
			}
			servers++
			go func() { errs <- serve(ctx) }()
		}
		go egress.Run(ctx)
	}
	if *idleAfter > 0 {
		go node.NewIdlePauser(shim, *idleAfter, 0, log).Run(ctx)
	}
	if api != nil {
		diskOpts.Pods, diskOpts.Resizer = api, api
	}
	go node.NewDiskSleeper(shim, diskOpts, log).Run(ctx)
	if snapshots != nil {
		go snapshots.Run(ctx)
	}
	if suspends != nil {
		go suspends.Run(ctx)
	}
	if windows != nil {
		go windows.Run(ctx)
	}
	startVMMReporter(ctx, clients, api, *nodeName, log)
	if templates != nil {
		go templates.Run(ctx)
	}
	if reclaimer != nil {
		go reclaimer.Run(ctx)
	}
	if err := startNodeCheck(ctx, *hostRoot, *nodeName, api, log); err != nil {
		log.Warn("the node's requirements are not written on the Node", "condition", nodecheck.ConditionType, "error", err)
	}
	if nodeAPI != nil {
		servers++
		go func() { errs <- nodeAPI.Serve(ctx) }()
	}
	if metricsAddress != "" {
		servers++
		go func() {
			if err := metrics.Serve(ctx, metricsAddress, registry); err != nil {
				errs <- fmt.Errorf("serve metrics on %s: %w", metricsAddress, err)
				return
			}
			errs <- nil
		}()
	}
	var first error
	for range servers {
		if err := <-errs; err != nil && first == nil {
			first = err
		}
		cancel()
	}
	return first
}

// containerSockets gives egress the doors of containers that are no VM, and
// answers what serves their CSI driver on socket until its context ends. Where
// it fails the node agent does not start: a Pod that waits for a driver nobody
// serves would not say why.
func containerSockets(socket string, opts door.Options, api *nodeauth.APIServer, egress *node.Egress, log *slog.Logger) (func(context.Context) error, error) {
	driver, err := door.New(opts, api, api, egress, log)
	if err != nil {
		return nil, err
	}
	egress.SetDoors(driver)
	lis, err := listenRootOnly(socket)
	if err != nil {
		return nil, err
	}
	srv := grpc.NewServer()
	driver.Register(srv)
	return func(ctx context.Context) error {
		go driver.Run(ctx, door.SweepInterval)
		go func() {
			<-ctx.Done()
			stopWithin(srv, shimStopGrace)
		}()
		log.Info("serving the containers' gateway sockets", "socket", socket, "driver", door.DriverName)
		if err := srv.Serve(lis); err != nil {
			return fmt.Errorf("serve the containers' gateway sockets: %w", err)
		}
		return nil
	}, nil
}

// newFencer answers the fencer of the handlers' deadlines (ADR 0195) and, with
// an API server, the node's Lease it renews by, renewed once already. Without
// an API server the node is in no cluster that could run its Pods elsewhere,
// and the deadline is renewed while the node agent runs.
func newFencer(ctx context.Context, clients node.Runtimes, length time.Duration, api *nodeauth.APIServer, nodeName string, log *slog.Logger) (*node.Fencer, *node.NodeLease, error) {
	if api == nil {
		log.Warn("the node agent reaches no API server: the fencing deadline is renewed while the node agent runs, with no Lease to prove the cluster reaches the node")
		f, err := node.NewFencer(clients, length, nil, log)
		return f, nil, err
	}
	if nodeName == "" {
		return nil, nil, errors.New("neither --node-name nor NODE_NAME names the node: the node's Lease, which the fencing deadline is renewed by, is named by it")
	}
	holder := os.Getenv("POD_NAME")
	if holder == "" {
		var err error
		if holder, err = os.Hostname(); err != nil {
			return nil, nil, fmt.Errorf("the node's Lease holder: neither POD_NAME nor the host name: %w", err)
		}
	}
	lease := node.NewNodeLease(api, nodeName, holder, length, log)
	f, err := node.NewFencer(clients, length, lease, log)
	if err != nil {
		return nil, nil, err
	}
	_ = lease.Renew(ctx)
	return f, lease, nil
}

// diskSleeperOptions answers the node-disk depth's settings from its flags.
// templateDiskBudget reads --template-disk-budget as bytes, zero for none.
func templateDiskBudget(value string) (uint64, error) {
	q, err := resource.ParseQuantity(value)
	if err != nil || q.Sign() < 0 {
		return 0, fmt.Errorf("--template-disk-budget %q is not a quantity of at least 0", value)
	}
	return uint64(q.Value()), nil
}

// machineDefaults reads --default-vcpus, --default-memory and
// --default-root-disk.
func machineDefaults(vcpus uint, memory, rootDisk string) (node.MachineDefaults, error) {
	if vcpus == 0 || vcpus > math.MaxUint32 {
		return node.MachineDefaults{}, fmt.Errorf("--default-vcpus %d is not between 1 and %d", vcpus, uint32(math.MaxUint32))
	}
	m, err := resource.ParseQuantity(memory)
	if err != nil || m.Sign() <= 0 {
		return node.MachineDefaults{}, fmt.Errorf("--default-memory %q is not a quantity above 0", memory)
	}
	d, err := resource.ParseQuantity(rootDisk)
	if err != nil || d.Sign() <= 0 {
		return node.MachineDefaults{}, fmt.Errorf("--default-root-disk %q is not a quantity above 0", rootDisk)
	}
	defaults := node.MachineDefaults{VCPUs: uint32(vcpus), MemoryBytes: uint64(m.Value()), RootDiskBytes: uint64(d.Value())}
	if err := defaults.Validate(); err != nil {
		return node.MachineDefaults{}, err
	}
	return defaults, nil
}

func diskSleeperOptions(after time.Duration, reserve, sleepMemory string) (node.DiskSleeperOptions, error) {
	if after < 0 {
		return node.DiskSleeperOptions{}, fmt.Errorf("--disk-after %s is negative", after)
	}
	r, err := resource.ParseQuantity(reserve)
	if err != nil || r.Sign() < 0 {
		return node.DiskSleeperOptions{}, fmt.Errorf("--wake-reserve %q is not a quantity of at least 0", reserve)
	}
	m, err := resource.ParseQuantity(sleepMemory)
	if err != nil || m.Sign() < 0 {
		return node.DiskSleeperOptions{}, fmt.Errorf("--disk-sleep-memory %q is not a quantity of at least 0", sleepMemory)
	}
	return node.DiskSleeperOptions{After: after, Reserve: uint64(r.Value()), SleepRequest: m}, nil
}

// egressOptions answers the gateway table's settings from their flags; with
// no control socket they are not read.
func egressOptions(control, listen, forbidden, internal, secretNamespace string) (node.EgressOptions, error) {
	if control == "" {
		return node.EgressOptions{}, nil
	}
	if !filepath.IsAbs(control) {
		return node.EgressOptions{}, fmt.Errorf("--egress-control %q is not an absolute path", control)
	}
	addr, err := netip.ParseAddr(listen)
	if err != nil || !addr.Is4() {
		return node.EgressOptions{}, fmt.Errorf("--egress-listen %q is not an IPv4 address", listen)
	}
	if secretNamespace != "" && len(validation.IsDNS1123Label(secretNamespace)) > 0 {
		return node.EgressOptions{}, fmt.Errorf("--egress-secret-namespace %q is not a namespace's name", secretNamespace)
	}
	opts := node.EgressOptions{Listen: addr, SecretNamespace: secretNamespace}
	for s := range strings.SplitSeq(forbidden, ",") {
		if s = strings.TrimSpace(s); s == "" {
			continue
		}
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return node.EgressOptions{}, fmt.Errorf("--egress-forbidden: %w", err)
		}
		if p.Addr().Is4In6() {
			return node.EgressOptions{}, fmt.Errorf("--egress-forbidden: %s is IPv4 mapped into IPv6; write it as IPv4", s)
		}
		opts.Forbidden = append(opts.Forbidden, p.Masked())
	}
	for s := range strings.SplitSeq(internal, ",") {
		if s = strings.TrimSpace(s); s == "" {
			continue
		}
		if _, err := egressapi.ParseHost(s); err != nil {
			return node.EgressOptions{}, fmt.Errorf("--egress-internal: %w", err)
		}
		if strings.HasPrefix(s, "*.") || !strings.Contains(s, ":") {
			return node.EgressOptions{}, fmt.Errorf("--egress-internal: %q is not <name>:<port> or <address>:<port> with no \"*.\"", s)
		}
		// A workspace is given each entry its hosts name, and the gateway
		// takes a bounded number of them, which a repeated one would fill.
		if slices.Contains(opts.Internal, s) {
			return node.EgressOptions{}, fmt.Errorf("--egress-internal: %q is named twice", s)
		}
		opts.Internal = append(opts.Internal, s)
	}
	return opts, nil
}

// startNodeCheck checks the node's requirements now and every
// nodecheck.DefaultInterval after, and writes them on the Node as
// nodecheck.ConditionType (ADR 0120 item 5). Outside a cluster, or without
// the node's name, the check runs once and only its log says what is
// missing.
func startNodeCheck(ctx context.Context, root, nodeName string, api *nodeauth.APIServer, log *slog.Logger) error {
	machine, err := unameMachine()
	if err != nil {
		return err
	}
	host := nodecheck.Host{Root: os.DirFS(root), Machine: machine}
	if api == nil || nodeName == "" {
		report := nodecheck.Check(host, nil)
		for _, res := range report.Results {
			if !res.Met() {
				log.Warn("the node does not meet a requirement of MICA", "requirement", res.Requirement, "missing", res.Missing)
			}
		}
		if api == nil {
			return errors.New("the node agent reaches no API server")
		}
		return errors.New("neither --node-name nor NODE_NAME names the node")
	}
	go nodecheck.NewReporter(host, api, nodeName, 0, log).Run(ctx)
	return nil
}

// startVMMReporter writes the VMM of each handler of runtimes on the Node until
// ctx ends (ADR 0211), where there is an API server and a Node's name.
func startVMMReporter(ctx context.Context, runtimes node.Runtimes, api *nodeauth.APIServer, nodeName string, log *slog.Logger) {
	if api == nil || nodeName == "" {
		return
	}
	go node.NewVMMReporter(release.Version(), runtimes, api, nodeName, 0, log).Run(ctx)
}

// unameMachine answers the kernel's machine name, uname -m.
func unameMachine() (string, error) {
	var u syscall.Utsname
	if err := syscall.Uname(&u); err != nil {
		return "", fmt.Errorf("uname: %w", err)
	}
	b := make([]byte, 0, len(u.Machine))
	for _, c := range u.Machine {
		if c == 0 {
			break
		}
		b = append(b, byte(c))
	}
	return string(b), nil
}

// nodeAPIEndpoint answers the node API's address as callers reach it: given
// whole, or https:// and the node's IP with the port the node API listens
// on.
func nodeAPIEndpoint(given, address, nodeIP string) (string, error) {
	if given != "" {
		u, err := url.Parse(given)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.Path != "" || u.RawQuery != "" {
			return "", fmt.Errorf("--node-api-endpoint %q is not https://host:port", given)
		}
		return given, nil
	}
	if net.ParseIP(nodeIP) == nil {
		return "", fmt.Errorf("neither --node-api-endpoint nor NODE_IP (%q) gives the node's address", nodeIP)
	}
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		return "", fmt.Errorf("--node-api-address %q: %w", address, err)
	}
	return "https://" + net.JoinHostPort(nodeIP, port), nil
}

// listenRootOnly listens on a Unix socket at path that only its owner, root,
// reaches: the socket's permissions are the authentication of the shim API (ADR
// 0126 item 2) and of the CSI driver (ADR 0261). A socket left by an earlier run is removed first.
func listenRootOnly(path string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("socket directory: %w", err)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("remove the old socket: %w", err)
	}
	old := syscall.Umask(0o177)
	lis, err := net.Listen("unix", path)
	syscall.Umask(old)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", path, err)
	}
	return lis, nil
}

// pullSecretReader answers the reader of a Pod's image pull secrets as the
// node's kubelet identity, from the kubeconfig at path, which it looks for
// again at each read until it has one; with none given, or none yet, every
// pull of a Pod that names a secret is refused, and the node agent says why.
// It reads them as nothing wider.
func pullSecretReader(path string, log *slog.Logger) node.PullSecretReader {
	if path == "" {
		return node.NoPullIdentity{Cause: errors.New("the node agent is not given the kubelet's kubeconfig (--kubelet-kubeconfig)")}
	}
	return nodeauth.NewLazyKubeletAPI(path, log)
}

// runtimeRetry is how long the node agent waits between dials of a handler's
// runtime socket that is not served yet, as while its micad starts beside it
// (ADR 0201).
const runtimeRetry = time.Second

// dialRuntime dials the runtime socket of handler, asking again every retry
// until it is served or ctx ends: the handlers' micad start beside the node
// agent and serve their socket only once their Machines are restored, so a
// socket not served yet is waited for, not a failure.
func dialRuntime(ctx context.Context, handler, socket string, opts []grpc.DialOption, retry time.Duration, log *slog.Logger) (*grpc.ClientConn, error) {
	waiting := false
	for {
		conn, err := runtimeapi.Dial(ctx, socket, opts...)
		if err == nil {
			if waiting {
				log.Info("the runtime socket is served", "handler", handler, "socket", socket)
			}
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%w: %w", ctx.Err(), err)
		}
		if !waiting {
			log.Info("waiting for the runtime socket", "handler", handler, "socket", socket, "error", err)
			waiting = true
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%w: %w", ctx.Err(), err)
		case <-time.After(retry):
		}
	}
}

// shimStopGrace is how long the node agent's stop lets the shim API's calls
// in progress finish before it closes their connections. A shim's Wait is
// open for its process's life and never finishes on its own, so a graceful
// stop alone lasts until the kubelet kills the node agent at the end of the
// Pod's termination grace (ADR 0201).
const shimStopGrace = 5 * time.Second

// stopWithin stops srv gracefully, and outright once grace has passed.
func stopWithin(srv *grpc.Server, grace time.Duration) {
	done := make(chan struct{})
	go func() {
		srv.GracefulStop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(grace):
		srv.Stop()
		<-done
	}
}
