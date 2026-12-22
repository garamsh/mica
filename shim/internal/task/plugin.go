package task

import (
	"github.com/containerd/containerd/v2/pkg/shim"
	"github.com/containerd/containerd/v2/pkg/shutdown"
	"github.com/containerd/containerd/v2/plugins"
	"github.com/containerd/plugin"
	"github.com/containerd/plugin/registry"

	"github.com/garamsh/mica/lib/telemetry"
)

// ServiceName is the shim's service.name in its spans' resource.
const ServiceName = "containerd-shim-mica-v2"

// Register registers the Task API with containerd's shim library as its ttrpc
// plugin "task", built from the library's event publisher and shutdown
// service, and its tracing from the environment the shim was started with
// (ADR 0161): spans only, which the shutdown flushes. The binary calls it
// before handing control to the library, with its version.
func Register(version string) {
	registry.Register(&plugin.Registration{
		Type:     plugins.TTRPCPlugin,
		ID:       "task",
		Requires: []plugin.Type{plugins.EventPlugin, plugins.InternalPlugin},
		InitFn: func(ic *plugin.InitContext) (any, error) {
			pp, err := ic.GetByID(plugins.EventPlugin, "publisher")
			if err != nil {
				return nil, err
			}
			ss, err := ic.GetByID(plugins.InternalPlugin, "shutdown")
			if err != nil {
				return nil, err
			}
			sd := ss.(shutdown.Service)
			tel, err := telemetry.NewTracing(ic.Context, ServiceName, version)
			if err != nil {
				return nil, err
			}
			sd.RegisterCallback(tel.Shutdown)
			return New(ic.Context, pp.(shim.Publisher), sd.Shutdown, tel), nil
		},
	})
}
