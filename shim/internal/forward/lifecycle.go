package forward

import (
	"context"

	"github.com/garamsh/mvmd/lib/shimapi/v1alpha1"
)

// Create forwards a create with what the bundle says: whether the container
// is its Pod's sandbox, the sandbox it belongs to, and the Pod's cgroup, in
// which the node agent runs a sandbox's VMM.
func (f *Forwarder) Create(ctx context.Context, task CreateTask) (uint32, error) {
	b, err := readBundle(task.ID, task.Bundle)
	if err != nil {
		return 0, err
	}
	rootfs := make([]*v1alpha1.Mount, 0, len(task.Rootfs))
	for _, m := range task.Rootfs {
		rootfs = append(rootfs, &v1alpha1.Mount{Type: m.Type, Source: m.Source, Target: m.Target, Options: m.Options})
	}
	resp, err := f.api.Create(ctx, &v1alpha1.CreateRequest{
		ContainerId:    task.ID,
		Bundle:         task.Bundle,
		Kind:           b.kind,
		SandboxId:      b.sandboxID,
		RuntimeHandler: f.handler,
		CgroupPath:     b.cgroupPath,
		Spec:           b.spec,
		Rootfs:         rootfs,
		Stdio:          toStdio(task.Stdio),
	})
	if err != nil {
		return 0, translate("create", err)
	}
	return resp.GetPid(), nil
}

// Start forwards a start of a container's process, or of an exec process when
// execID is set.
func (f *Forwarder) Start(ctx context.Context, containerID, execID string) (uint32, error) {
	resp, err := f.api.Start(ctx, &v1alpha1.StartRequest{ContainerId: containerID, ExecId: execID})
	if err != nil {
		return 0, translate("start", err)
	}
	return resp.GetPid(), nil
}

// Kill forwards a signal; all also signals every exec process of the
// container.
func (f *Forwarder) Kill(ctx context.Context, containerID, execID string, signal uint32, all bool) error {
	_, err := f.api.Kill(ctx, &v1alpha1.KillRequest{ContainerId: containerID, ExecId: execID, Signal: signal, All: all})
	return translate("kill", err)
}

// Wait answers once the node agent says the process has exited.
func (f *Forwarder) Wait(ctx context.Context, containerID, execID string) (Exit, error) {
	resp, err := f.api.Wait(ctx, &v1alpha1.WaitRequest{ContainerId: containerID, ExecId: execID})
	if err != nil {
		return Exit{}, translate("wait", err)
	}
	exit := fromExit(resp.GetExit())
	if exit == nil {
		return Exit{}, nil
	}
	return *exit, nil
}

// State answers the node agent's state of a process.
func (f *Forwarder) State(ctx context.Context, containerID, execID string) (State, error) {
	resp, err := f.api.State(ctx, &v1alpha1.StateRequest{ContainerId: containerID, ExecId: execID})
	if err != nil {
		return State{}, translate("state", err)
	}
	return State{
		Status: fromStatus(resp.GetStatus()),
		Pid:    resp.GetPid(),
		Exit:   fromExit(resp.GetExit()),
		Stdio:  fromStdio(resp.GetStdio()),
		Bundle: resp.GetBundle(),
	}, nil
}

// Delete forwards a delete and answers the process's pid and, if it ran, how
// it ended.
func (f *Forwarder) Delete(ctx context.Context, containerID, execID string) (uint32, *Exit, error) {
	resp, err := f.api.Delete(ctx, &v1alpha1.DeleteRequest{ContainerId: containerID, ExecId: execID})
	if err != nil {
		return 0, nil, translate("delete", err)
	}
	return resp.GetPid(), fromExit(resp.GetExit()), nil
}
