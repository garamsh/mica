package node

import (
	"context"
	"slices"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// sweepLater has the containers a restored VM ran and no container of the new
// Pod took stopped and deleted, once every regular container of the Pod has
// started (ADR 0193 item 1.5). The caller holds s.mu.
func (s *Shim) sweepLater(sandboxID string) {
	sandbox := s.recs.Containers[sandboxID]
	if sandbox == nil || sandbox.Swept || sandbox.Layout == nil || sandbox.FromSnapshot == nil && sandbox.FromTemplate == nil {
		return
	}
	started := 0
	for _, c := range s.recs.containersOf(sandboxID) {
		if held, ok := sandbox.Layout.find(c.KubernetesName); ok && held.Role == roleRegular && c.Proc.Status != statusCreated {
			started++
		}
	}
	if started < sandbox.Layout.regulars() {
		return
	}
	sandbox.Swept = true
	s.wg.Go(func() { s.sweep(sandboxID) })
}

// sweep stops and deletes each container of a sandbox's Machine that no
// container record of the Pod names.
func (s *Shim) sweep(sandboxID string) {
	s.mu.Lock()
	sandbox := s.recs.Containers[sandboxID]
	if sandbox == nil {
		s.mu.Unlock()
		return
	}
	runtime, machineID := s.runtimes[sandbox.Handler], sandbox.MachineID
	s.mu.Unlock()
	resp, err := runtime.InspectMachine(s.ctx, &v1alpha2.InspectMachineRequest{MachineId: machineID})
	if err != nil {
		s.log.Warn("read the containers of a restored machine", "machine", machineID, "error", err)
		return
	}
	for _, held := range resp.GetMachine().GetContainers() {
		s.mu.Lock()
		taken := slices.ContainsFunc(s.recs.containersOf(sandboxID), func(c *container) bool { return c.Name == held.GetName() })
		s.mu.Unlock()
		if taken {
			continue
		}
		if _, err := runtime.StopContainer(s.ctx, &v1alpha2.StopContainerRequest{MachineId: machineID, Name: held.GetName(), Signal: sigKill, GracePeriod: durationpb.New(0)}); err != nil {
			s.log.Warn("stop a container no create of the Pod took", "machine", machineID, "container", held.GetName(), "error", err)
			continue
		}
		if err := s.deleteMachineContainer(context.WithoutCancel(s.ctx), runtime, machineID, held.GetName()); err != nil {
			s.log.Warn("delete a container no create of the Pod took", "machine", machineID, "container", held.GetName(), "error", err)
		}
	}
}
