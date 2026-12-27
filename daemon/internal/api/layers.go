package api

import (
	"context"

	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

func (s *Server) AttachLayer(ctx context.Context, req *v1alpha2.AttachLayerRequest) (*v1alpha2.AttachLayerResponse, error) {
	id, err := target(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	if err := s.machines.AttachLayer(ctx, id, req.GetDigest()); err != nil {
		return nil, status(err)
	}
	m, err := s.view(ctx, id)
	return &v1alpha2.AttachLayerResponse{Machine: m}, err
}

func (s *Server) DetachLayer(ctx context.Context, req *v1alpha2.DetachLayerRequest) (*v1alpha2.DetachLayerResponse, error) {
	id, err := target(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	if err := s.machines.DetachLayer(ctx, id, req.GetDigest()); err != nil {
		return nil, status(err)
	}
	m, err := s.view(ctx, id)
	return &v1alpha2.DetachLayerResponse{Machine: m}, err
}

// restartPolicies has none for UNSPECIFIED, which is RestartNo.
var restartPolicies = map[v1alpha2.RestartPolicy]machine.RestartPolicy{
	v1alpha2.RestartPolicy_RESTART_POLICY_NO:         machine.RestartNo,
	v1alpha2.RestartPolicy_RESTART_POLICY_ON_FAILURE: machine.RestartOnFailure,
	v1alpha2.RestartPolicy_RESTART_POLICY_ALWAYS:     machine.RestartAlways,
}

func (s *Server) ApplyPlugins(ctx context.Context, req *v1alpha2.ApplyPluginsRequest) (*v1alpha2.ApplyPluginsResponse, error) {
	id, err := target(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	plugins := make([]machine.Plugin, 0, len(req.GetPlugins()))
	for _, p := range req.GetPlugins() {
		services := make([]machine.PluginService, 0, len(p.GetServices()))
		for _, svc := range p.GetServices() {
			services = append(services, machine.PluginService{Name: svc.GetName(), Argv: svc.GetArgv(), Restart: restartPolicies[svc.GetRestart()]})
		}
		b := p.GetBase()
		plugins = append(plugins, machine.Plugin{
			Name: p.GetName(), UsrLayer: p.GetUsrLayer(), EtcLayer: p.GetEtcLayer(),
			Base:     machine.PluginBase{OSID: b.GetOsId(), OSVersionID: b.GetOsVersionId(), Architecture: b.GetArchitecture()},
			Services: services,
		})
	}
	execs, err := s.machines.ApplyPlugins(machine.WithContainer(ctx, req.GetContainer()), id, plugins)
	if err != nil {
		return nil, status(err)
	}
	resp := &v1alpha2.ApplyPluginsResponse{}
	for _, e := range execs {
		svc := &v1alpha2.PluginServiceExec{Plugin: e.Plugin, Service: e.Service, ExecId: string(e.Exec), Restarts: e.Restarts}
		if e.LastEnd != nil {
			svc.LastEnd = execRecordToWire(*e.LastEnd)
		}
		resp.Services = append(resp.Services, svc)
	}
	return resp, nil
}
