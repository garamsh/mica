// Package manager is the part of containerd-shim-mvmd-v2 containerd runs as a
// short command: `start` launches the long-running shim process for a Pod and
// answers its socket, `delete` cleans a container up after its shim process
// is gone, and `-info` answers what the runtime is (ADR 0154).
package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/containerd/containerd/api/types"
	"github.com/containerd/containerd/api/types/runtimeoptions/v1"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/shim"
	"github.com/containerd/errdefs"
	"github.com/containerd/log"
	"github.com/containerd/typeurl/v2"

	"github.com/garamsh/mvmd/shim/internal/forward"
	"github.com/garamsh/mvmd/shim/internal/task"
)

// RuntimeType is the containerd runtime type both handlers name (ADR 0126
// item 3); containerd finds the binary containerd-shim-mvmd-v2 from it.
const RuntimeType = "io.containerd.mvmd.v2"

// sandboxAnnotation is the CRI plugin's annotation naming a container's Pod
// sandbox; the containers of one Pod share one shim process.
const sandboxAnnotation = "io.kubernetes.cri.sandbox-id"

// killed is the exit status a delete action reports for a process it could
// not ask the node agent about: killed by SIGKILL, as runc's shim reports.
const killed = 128 + uint32(syscall.SIGKILL)

// stopTimeout bounds the node agent calls of a delete action.
const stopTimeout = 30 * time.Second

// Manager implements containerd's shim manager for mvmd.
type Manager struct{}

var _ shim.Manager = Manager{}

// Name answers the runtime type.
func (Manager) Name() string { return RuntimeType }

// Start launches the long-running shim process serving the Task API on a
// socket of containerd's naming, or answers the socket of the process already
// serving the container's Pod. containerd runs it in the bundle directory.
func (Manager) Start(ctx context.Context, id string, opts shim.StartOpts) (_ shim.BootstrapParams, retErr error) {
	params := shim.BootstrapParams{Version: 3, Protocol: "ttrpc"}
	group, err := groupOf(id, "config.json")
	if err != nil {
		return params, err
	}
	address, err := shim.SocketAddress(ctx, opts.Address, group, false)
	if err != nil {
		return params, err
	}
	socket, err := shim.NewSocket(address)
	if err != nil {
		if !shim.SocketEaddrinuse(err) {
			return params, fmt.Errorf("create shim socket: %w", err)
		}
		if shim.CanConnect(address) {
			// The Pod's shim process already serves this socket.
			params.Address = address
			return params, nil
		}
		if err := shim.RemoveSocket(address); err != nil {
			return params, fmt.Errorf("remove stale shim socket: %w", err)
		}
		if socket, err = shim.NewSocket(address); err != nil {
			return params, fmt.Errorf("create shim socket: %w", err)
		}
	}
	defer func() {
		if retErr != nil {
			_ = socket.Close()
			_ = shim.RemoveSocket(address)
		}
	}()
	f, err := socket.File()
	if err != nil {
		return params, fmt.Errorf("shim socket file: %w", err)
	}
	defer f.Close()

	cmd, err := serveCommand(ctx, id, opts)
	if err != nil {
		return params, err
	}
	// The library serves on file descriptor 3.
	cmd.ExtraFiles = []*os.File{f}
	if err := cmd.Start(); err != nil {
		return params, fmt.Errorf("start shim process: %w", err)
	}
	defer func() {
		if retErr != nil {
			_ = cmd.Process.Kill()
		}
	}()
	go func() { _ = cmd.Wait() }()
	if err := shim.AdjustOOMScore(cmd.Process.Pid); err != nil {
		return params, fmt.Errorf("adjust the shim process's OOM score: %w", err)
	}
	params.Address = address
	return params, nil
}

// serveCommand is this binary run without an action, which serves the Task
// API: in the bundle directory, in a process group of its own so that a
// signal to containerd's does not reach it.
func serveCommand(ctx context.Context, id string, opts shim.StartOpts) (*exec.Cmd, error) {
	ns, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return nil, err
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	args := []string{"-namespace", ns, "-id", id, "-address", opts.Address}
	if opts.Debug {
		args = append(args, "-debug")
	}
	cmd := exec.Command(self, args...)
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), "GOMAXPROCS=2")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd, nil
}

// groupOf answers the id the shim process serving id is named for: its Pod's
// sandbox when the CRI plugin annotated the bundle at specPath, else id.
func groupOf(id, specPath string) (string, error) {
	data, err := os.ReadFile(specPath)
	if err != nil {
		return "", fmt.Errorf("read bundle: %w", err)
	}
	var spec struct {
		Annotations map[string]string `json:"annotations"`
	}
	if err := json.Unmarshal(data, &spec); err != nil {
		return "", fmt.Errorf("bundle %s: %w", specPath, err)
	}
	if sandbox := spec.Annotations[sandboxAnnotation]; sandbox != "" {
		return sandbox, nil
	}
	return id, nil
}

// Stop is the delete action containerd runs when a container's shim process
// is gone: it asks the node agent the container was created on, as the
// bundle's saved configuration names it, to kill and delete the container.
// A container whose create never reached the node agent has nothing there.
func (Manager) Stop(ctx context.Context, id string) (shim.StopStatus, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return shim.StopStatus{}, err
	}
	// containerd runs delete in the container's bundle, a directory named
	// for the container beside its Pod's other bundles.
	return stop(ctx, filepath.Join(filepath.Dir(cwd), id), id)
}

func stop(ctx context.Context, bundle, id string) (shim.StopStatus, error) {
	gone := shim.StopStatus{ExitedAt: time.Now(), ExitStatus: int(killed)}
	cfg, err := forward.LoadConfig(filepath.Join(bundle, task.BundleConfig))
	if errors.Is(err, os.ErrNotExist) {
		return gone, nil
	}
	if err != nil {
		return shim.StopStatus{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, stopTimeout)
	defer cancel()
	fwd, err := forward.Connect(ctx, cfg)
	if err != nil {
		return shim.StopStatus{}, err
	}
	defer fwd.Close()
	if err := fwd.Kill(ctx, id, "", uint32(syscall.SIGKILL), true); err != nil &&
		!errors.Is(err, forward.ErrNotFound) && !errors.Is(err, forward.ErrFailedPrecondition) {
		log.G(ctx).WithError(err).Warn("kill the container on the node agent")
	}
	pid, exit, err := fwd.Delete(ctx, id, "")
	if errors.Is(err, forward.ErrNotFound) {
		return gone, nil
	}
	if err != nil {
		return shim.StopStatus{}, err
	}
	status := shim.StopStatus{Pid: int(pid), ExitedAt: gone.ExitedAt, ExitStatus: gone.ExitStatus}
	if exit != nil {
		status.ExitStatus, status.ExitedAt = int(exit.Status), exit.At
	}
	return status, nil
}

// Info answers the runtime's name, this binary's version and the handler
// options containerd passes, as containerd's runtime introspection asks.
func (Manager) Info(ctx context.Context, optionsR io.Reader) (*types.RuntimeInfo, error) {
	info := &types.RuntimeInfo{Name: RuntimeType, Version: &types.RuntimeVersion{Version: Version()}}
	opts, err := shim.ReadRuntimeOptions[*runtimeoptions.Options](optionsR)
	if err != nil && !errors.Is(err, errdefs.ErrNotFound) {
		return nil, fmt.Errorf("read runtime options: %w", err)
	}
	if opts != nil {
		if info.Options, err = typeurl.MarshalAnyToProto(opts); err != nil {
			return nil, fmt.Errorf("encode runtime options: %w", err)
		}
	}
	return info, nil
}

// Version answers the module version the binary was built from, "(devel)"
// for a build from a checkout.
func Version() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		return bi.Main.Version
	}
	return "(devel)"
}
