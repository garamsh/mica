package door

import (
	"context"
	"errors"
	"slices"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/lib/release"
)

// server is the CSI service of a Driver, which the kubelet calls (Container Storage Interface 1.x).
// A volume is the Pod's own, so there is no controller service and nothing to stage.
type server struct {
	csi.UnimplementedIdentityServer
	csi.UnimplementedNodeServer
	driver *Driver
}

// Register serves the driver's CSI service on s.
func (d *Driver) Register(s grpc.ServiceRegistrar) {
	srv := server{driver: d}
	csi.RegisterIdentityServer(s, srv)
	csi.RegisterNodeServer(s, srv)
}

func (server) GetPluginInfo(context.Context, *csi.GetPluginInfoRequest) (*csi.GetPluginInfoResponse, error) {
	return &csi.GetPluginInfoResponse{Name: DriverName, VendorVersion: release.Version()}, nil
}

func (server) GetPluginCapabilities(context.Context, *csi.GetPluginCapabilitiesRequest) (*csi.GetPluginCapabilitiesResponse, error) {
	return &csi.GetPluginCapabilitiesResponse{}, nil
}

func (server) Probe(context.Context, *csi.ProbeRequest) (*csi.ProbeResponse, error) {
	return &csi.ProbeResponse{}, nil
}

func (s server) NodeGetInfo(context.Context, *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	return &csi.NodeGetInfoResponse{NodeId: s.driver.opts.Node}, nil
}

func (server) NodeGetCapabilities(context.Context, *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	return &csi.NodeGetCapabilitiesResponse{}, nil
}

// NodePublishVolume mounts a door once the gateway serves it. Until then it answers Unavailable, and
// the kubelet, which starts no container of the Pod meanwhile, asks again.
func (s server) NodePublishVolume(ctx context.Context, r *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	d := s.driver
	a, err := parsePublish(d.opts.KubeletRoot, r)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	d.changing.Lock()
	defer d.changing.Unlock()
	pod, err := d.pods.Pod(ctx, a.namespace, a.pod)
	if errors.Is(err, node.ErrPodNotFound) {
		return nil, status.Error(codes.NotFound, err.Error())
	}
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "read the Pod: %v", err)
	}
	container, err := containerOf(a, pod, d.opts.Node)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if class := pod.Spec.RuntimeClassName; class != nil && *class != "" {
		handler, err := d.classes.RuntimeHandler(ctx, *class)
		if err != nil {
			return nil, status.Errorf(codes.Unavailable, "read the RuntimeClass %s: %v", *class, err)
		}
		if slices.Contains(d.opts.VMHandlers, handler) {
			return nil, status.Errorf(codes.InvalidArgument, "the Pod is a VM of the RuntimeClass %s, which has the gateway already: name its EgressPolicy in the Pod's annotation", *class)
		}
	}
	rec := record{Volume: a.volume, Namespace: a.namespace, Pod: a.pod, Container: container, Policy: a.policy}
	if err := d.open(ctx, rec); err != nil {
		d.log.Warn("a container's door is not open yet", "namespace", a.namespace, "pod", a.pod, "container", container, "error", err)
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	return &csi.NodePublishVolumeResponse{}, nil
}

// NodeUnpublishVolume takes a door away.
func (s server) NodeUnpublishVolume(ctx context.Context, r *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	d := s.driver
	v, err := parseTarget(d.opts.KubeletRoot, r.GetTargetPath())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if r.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "the request names no volume id")
	}
	d.changing.Lock()
	defer d.changing.Unlock()
	if err := d.shut(ctx, v); err != nil {
		d.log.Warn("a door is not taken away yet", "pod_uid", v.PodUID, "volume", v.Name, "error", err)
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &csi.NodeUnpublishVolumeResponse{}, nil
}
