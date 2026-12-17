// Command mvm-node is the node agent of a cluster node (ADR 0155): it serves
// the shim API containerd's shim calls (ADR 0126), keeps each Pod's VM on
// the mvmd of the Pod's runtime handler, and serves the node API on those VMs
// over TLS 1.3 (ADR 0125).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"google.golang.org/grpc"

	"github.com/garamsh/mvmd/host/internal/node"
	"github.com/garamsh/mvmd/host/internal/node/nodeauth"
	"github.com/garamsh/mvmd/lib/runtimeapi"
	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mvmd/lib/shimapi"
	"github.com/garamsh/mvmd/lib/shimapi/v1alpha1"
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
		slog.Error("mvm-node", "error", err)
		os.Exit(1)
	}
}

func run() error {
	runtimes := handlerSockets{}
	var (
		shimSocket = flag.String("shim-socket", shimapi.DefaultSocket, "the Unix socket the shim API is served on, reachable by root alone")
		statePath  = flag.String("state", "/var/lib/mvm-node/state.json", "the file the node agent keeps its records of Pods and VMs in")
		configPath = flag.String("node-api-config", "", "the node agent's configuration file, whose nodeAPI section sets the node API's TLS, authentication and authorization; without it the node API is not served")
		apiAddress = flag.String("node-api-address", ":7443", "the TCP address the node API is served on")
		nodeName   = flag.String("node-name", os.Getenv("NODE_NAME"), "the node's name, in each authorization decision's context")
	)
	flag.Var(runtimes, "runtime", "handler=socket: the runtime API socket of the mvmd that runs the VMs of a containerd runtime handler, such as mvmd-light=/run/mvmd/light/mvmd.sock; repeated, one per handler")
	flag.Parse()
	if len(runtimes) == 0 {
		return errors.New("no --runtime is given: the node serves no handler")
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	clients := node.Runtimes{}
	for name, socket := range runtimes {
		conn, err := runtimeapi.Dial(ctx, socket)
		if err != nil {
			return fmt.Errorf("runtime of handler %s: %w", name, err)
		}
		defer conn.Close()
		clients[name] = v1alpha2.NewRuntimeServiceClient(conn)
	}
	if err := os.MkdirAll(filepath.Dir(*statePath), 0o700); err != nil {
		return fmt.Errorf("state directory: %w", err)
	}
	shim, err := node.NewShim(*statePath, clients, log, 0)
	if err != nil {
		return err
	}
	defer shim.Close()

	var nodeAPI *nodeauth.Server
	if *configPath != "" {
		nodeAPI, err = nodeauth.NewServer(ctx, nodeauth.Options{
			ConfigPath: *configPath,
			Address:    *apiAddress,
			NodeName:   *nodeName,
			Shim:       shim,
			APIServer:  nodeauth.InCluster,
			Log:        log,
		})
		if err != nil {
			return fmt.Errorf("the node API: %w", err)
		}
	} else {
		log.Warn("no --node-api-config is given: the node API is not served")
	}

	lis, err := listenRootOnly(*shimSocket)
	if err != nil {
		return err
	}
	srv := grpc.NewServer()
	v1alpha1.RegisterShimServiceServer(srv, shim)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make(chan error, 2)
	go func() {
		<-ctx.Done()
		srv.GracefulStop()
	}()
	go func() {
		log.Info("serving the shim API", "socket", *shimSocket, "handlers", runtimes.String())
		if err := srv.Serve(lis); err != nil {
			errs <- fmt.Errorf("serve the shim API: %w", err)
			return
		}
		errs <- nil
	}()
	servers := 1
	if nodeAPI != nil {
		servers++
		go func() { errs <- nodeAPI.Serve(ctx) }()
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

// listenRootOnly listens on a Unix socket at path that only its owner, root,
// reaches: the socket's permissions are the shim API's authentication (ADR
// 0126 item 2). A socket left by an earlier run is removed first.
func listenRootOnly(path string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("shim socket directory: %w", err)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("remove the old shim socket: %w", err)
	}
	old := syscall.Umask(0o177)
	lis, err := net.Listen("unix", path)
	syscall.Umask(old)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", path, err)
	}
	return lis, nil
}
