package plugin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// FenceLength is how long the builder VM's own fence runs past each renewal, and FenceEvery how
// often Runtime renews it: a build whose mica is gone leaves its VM running at most FenceLength.
const (
	FenceLength = 2 * time.Minute
	FenceEvery  = 30 * time.Second
)

// writeChunk is the most one message of a WriteFile stream carries.
const writeChunk = 1 << 20

// Runtime is a node's runtime API as a build's Machines (ADR 0185): it pulls the base, creates the
// builder VM fenced, keeps its own fence renewed while the build runs, and runs commands and moves
// files through the Guest Agent. The node's deadline is its client's to arm, so Create refuses a
// node whose deadline is not armed rather than arm it.
type Runtime struct {
	Client v1alpha2.RuntimeServiceClient
	// Gateway is what the builder VM reaches the internet through; nil, it reaches nothing.
	Gateway *Gateway

	mu     sync.Mutex
	fences map[string]context.CancelFunc
	execs  int
	// prefixes are the node's Machine prefixes, which the gateway's table names.
	prefixes []string
}

// Create pulls image, a repository@sha256 reference, creates the builder VM name on it fenced,
// gives it to the gateway, arms its fence and starts it; it returns once the VM runs, with the
// fence renewed every FenceEvery until Delete.
func (r *Runtime) Create(ctx context.Context, name string, spec Spec) error {
	dl, err := r.Client.InspectDeadline(ctx, &v1alpha2.InspectDeadlineRequest{})
	if err != nil {
		return fmt.Errorf("read the node's fencing deadline: %w", err)
	}
	if dl.GetStatus().GetPhase() != v1alpha2.DeadlinePhase_DEADLINE_PHASE_ARMED {
		return fmt.Errorf("the node's fencing deadline is %s, so it starts no VM; its client arms it (ADR 0162)", dl.GetStatus().GetPhase())
	}
	if r.Gateway != nil {
		if err := r.Gateway.free(ctx); err != nil {
			return err
		}
		info, err := r.Client.GetRuntimeInfo(ctx, &v1alpha2.GetRuntimeInfoRequest{})
		if err != nil {
			return fmt.Errorf("read the node's Machine prefixes: %w", err)
		}
		r.prefixes = info.GetMachinePrefixes()
	}
	repository, digest, ok := strings.Cut(spec.Image, "@")
	if !ok {
		return fmt.Errorf("the base %q is not repository@sha256:<digest>", spec.Image)
	}
	if _, err := r.Client.PullImage(ctx, &v1alpha2.PullImageRequest{Image: &v1alpha2.ImageRef{Repository: repository, Digest: digest}}); err != nil {
		return fmt.Errorf("pull %s: %w", spec.Image, err)
	}
	created, err := r.Client.CreateMachine(ctx, &v1alpha2.CreateMachineRequest{
		MachineId: name, RequestId: name + "-create", ImageDigest: digest,
		Resources:     &v1alpha2.Resources{CpuCount: spec.CPU, MemoryBytes: spec.MemoryBytes},
		RootDiskBytes: spec.RootDiskBytes,
		Command:       []string{"/bin/sh", "-c", "exec sleep infinity"},
		Fenced:        true,
	})
	if err != nil {
		return fmt.Errorf("create the builder VM: %w", err)
	}
	if r.Gateway != nil {
		err = r.Gateway.admit(ctx, created.GetMachine(), r.prefixes)
	}
	if err == nil {
		err = r.arm(ctx, name)
	}
	if err != nil {
		// The VM exists: it is deleted on a context of its own, as the build's may have ended.
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		return errors.Join(err, r.Delete(dctx, name))
	}
	return nil
}

// arm arms the builder VM's fence, keeps it renewed and starts the VM.
func (r *Runtime) arm(ctx context.Context, name string) error {
	if err := r.renew(ctx, name, 1); err != nil {
		return err
	}
	fctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	r.mu.Lock()
	if r.fences == nil {
		r.fences = map[string]context.CancelFunc{}
	}
	r.fences[name] = cancel
	r.mu.Unlock()
	go r.keepFence(fctx, name)
	if _, err := r.Client.StartMachine(ctx, &v1alpha2.StartMachineRequest{MachineId: name}); err != nil {
		return fmt.Errorf("start the builder VM: %w", err)
	}
	return nil
}

func (r *Runtime) renew(ctx context.Context, name string, n uint64) error {
	if _, err := r.Client.RenewDeadline(ctx, &v1alpha2.RenewDeadlineRequest{
		MachineId: name, Length: durationpb.New(FenceLength), RenewalNumber: n,
	}); err != nil {
		return fmt.Errorf("renew the builder VM's fence: %w", err)
	}
	return nil
}

// keepFence renews name's fence every FenceEvery until ctx ends. A renewal that fails is tried
// again at the next tick; the fence lapsing ends the VM, which the build's next call reports.
func (r *Runtime) keepFence(ctx context.Context, name string) {
	t := time.NewTicker(FenceEvery)
	defer t.Stop()
	for n := uint64(2); ; n++ {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_ = r.renew(ctx, name, n)
		}
	}
}

// Exec runs command in the VM as root, within timeout, and returns its outcome once it ends.
func (r *Runtime) Exec(ctx context.Context, name string, command []string, timeout time.Duration) (ExecResult, error) {
	r.mu.Lock()
	r.execs++
	id := fmt.Sprintf("%s-exec-%d", name, r.execs)
	r.mu.Unlock()
	started, err := r.Client.Exec(ctx, &v1alpha2.ExecRequest{
		ExecId: id, RequestId: id, MachineId: name, Command: command, TimeoutSeconds: uint32(timeout / time.Second),
	})
	if err != nil {
		return ExecResult{}, err
	}
	if started.GetRecord().GetStatus() == v1alpha2.ExecStatus_EXEC_STATUS_NOT_STARTED {
		return ExecResult{}, fmt.Errorf("the command did not start: %s", started.GetRecord().GetReason())
	}
	stream, err := r.Client.ReadExecOutput(ctx, &v1alpha2.ReadExecOutputRequest{MachineId: name, ExecId: id})
	if err != nil {
		return ExecResult{}, err
	}
	var res ExecResult
	for {
		part, err := stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = errors.New("the command's output ended before its record")
			}
			return ExecResult{}, err
		}
		if c := part.GetChunk(); c != nil {
			if c.GetStream() == v1alpha2.OutputStream_OUTPUT_STREAM_STDERR {
				res.Stderr = append(res.Stderr, c.GetData()...)
			} else {
				res.Stdout = append(res.Stdout, c.GetData()...)
			}
			continue
		}
		rec := part.GetRecord()
		if rec.GetStatus() != v1alpha2.ExecStatus_EXEC_STATUS_EXITED {
			return ExecResult{}, fmt.Errorf("the command ended %s: %s", rec.GetStatus(), rec.GetReason())
		}
		res.ExitCode, res.TimedOut = int(rec.GetExitCode()), rec.GetTimedOut()
		if rec.GetTermSignal() != 0 && !res.TimedOut {
			res.ExitCode = 128 + int(rec.GetTermSignal())
		}
		return res, nil
	}
}

// ReadFile copies the VM's file guestPath to w.
func (r *Runtime) ReadFile(ctx context.Context, name, guestPath string, w io.Writer) error {
	stream, err := r.Client.ReadFile(ctx, &v1alpha2.ReadFileRequest{MachineId: name, Path: guestPath})
	if err != nil {
		return err
	}
	for {
		part, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := w.Write(part.GetChunk()); err != nil {
			return err
		}
	}
}

// WriteFile writes content to the VM's file guestPath, root's when it is new.
func (r *Runtime) WriteFile(ctx context.Context, name, guestPath string, content []byte) error {
	stream, err := r.Client.WriteFile(ctx)
	if err != nil {
		return err
	}
	if err := stream.Send(&v1alpha2.WriteFileRequest{Part: &v1alpha2.WriteFileRequest_Start{Start: &v1alpha2.WriteFileStart{MachineId: name, Path: guestPath}}}); err != nil {
		return err
	}
	for len(content) > 0 {
		n := min(len(content), writeChunk)
		if err := stream.Send(&v1alpha2.WriteFileRequest{Part: &v1alpha2.WriteFileRequest_Chunk{Chunk: content[:n]}}); err != nil {
			return err
		}
		content = content[n:]
	}
	_, err = stream.CloseAndRecv()
	return err
}

// Delete stops the VM, deletes it, takes it from the gateway and stops renewing its fence.
func (r *Runtime) Delete(ctx context.Context, name string) error {
	r.mu.Lock()
	if cancel, ok := r.fences[name]; ok {
		cancel()
		delete(r.fences, name)
	}
	r.mu.Unlock()
	if _, err := r.Client.StopMachine(ctx, &v1alpha2.StopMachineRequest{MachineId: name, GracePeriod: durationpb.New(10 * time.Second)}); err != nil {
		return fmt.Errorf("stop the builder VM: %w", err)
	}
	if _, err := r.Client.DeleteMachine(ctx, &v1alpha2.DeleteMachineRequest{MachineId: name}); err != nil {
		return fmt.Errorf("delete the builder VM: %w", err)
	}
	if r.Gateway != nil {
		return r.Gateway.admit(ctx, nil, r.prefixes)
	}
	return nil
}
