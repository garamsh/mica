package runtimeapifake

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// featurePlugins is the Guest Agent feature Apply plugins needs; the fake serves it.
const featurePlugins = "plugins/v1"

// maxLayers is the most layers one Machine attaches (ADR 0180 item 3).
const maxLayers = 64

// layerFile is a layer the node's layer directory holds: its size and filesystem UUID.
type layerFile struct {
	sizeBytes uint64
	uuid      string
	// corrupt is a file whose content does not hash to its digest.
	corrupt bool
}

// WithLayer makes the node's layer directory hold the layer of the digest, of the size, whose
// EROFS superblock carries the filesystem UUID. Without any WithLayer the node has no layer
// directory, and every layer call is precondition failed.
func WithLayer(digest string, sizeBytes uint64, uuid string) Option {
	return func(s *Server) {
		if s.layers == nil {
			s.layers = map[string]layerFile{}
		}
		s.layers[digest] = layerFile{sizeBytes: sizeBytes, uuid: uuid}
	}
}

// WithCorruptLayer makes the node's layer directory hold a file named by the digest whose content
// does not hash to it, so its attach is precondition failed.
func WithCorruptLayer(digest string) Option {
	return func(s *Server) {
		if s.layers == nil {
			s.layers = map[string]layerFile{}
		}
		s.layers[digest] = layerFile{corrupt: true}
	}
}

// layerAt returns the index of the Machine's layer of the digest, or -1.
func layerAt(m *machine, digest string) int {
	return slices.IndexFunc(m.pb.GetLayers(), func(l *v1alpha2.Layer) bool { return l.GetDigest() == digest })
}

// layerMachine returns the Machine a layer call names, refusing a node with no layer directory
// and a Paused or Faulted Machine. s.mu is held.
func (s *Server) layerMachine(id string) (*machine, error) {
	if s.layers == nil {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "the node has no layer directory: its configuration names no layers.directory")
	}
	m, err := s.lookup(id)
	if err != nil {
		return nil, err
	}
	switch m.pb.GetState() {
	case v1alpha2.MachineState_MACHINE_STATE_PAUSED, v1alpha2.MachineState_MACHINE_STATE_FAULTED:
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+id+" is "+m.pb.GetState().String())
	}
	return m, nil
}

// AttachLayer implements v1alpha2.RuntimeServiceServer.
func (s *Server) AttachLayer(_ context.Context, req *v1alpha2.AttachLayerRequest) (*v1alpha2.AttachLayerResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, invalid(err.Error())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.layerMachine(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	if !s.capable(v1alpha2.Capability_CAPABILITY_DISK_HOTPLUG) {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_UNSUPPORTED, "the Driver cannot attach a layer: it lacks the hotplug capability")
	}
	if layerAt(m, req.GetDigest()) >= 0 {
		return &v1alpha2.AttachLayerResponse{Machine: proto.CloneOf(m.pb)}, nil
	}
	f, ok := s.layers[req.GetDigest()]
	switch {
	case !ok:
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "the node's layer directory holds no layer "+req.GetDigest())
	case f.corrupt:
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "the node's layer file of "+req.GetDigest()+" does not hash to its digest")
	case len(m.pb.GetLayers()) >= maxLayers:
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+m.pb.GetId()+" has "+strconv.Itoa(maxLayers)+" layers, the most")
	}
	m.pb.Layers = append(m.pb.Layers, &v1alpha2.Layer{Digest: req.GetDigest(), SizeBytes: f.sizeBytes, FilesystemUuid: f.uuid})
	return &v1alpha2.AttachLayerResponse{Machine: proto.CloneOf(m.pb)}, nil
}

// DetachLayer implements v1alpha2.RuntimeServiceServer. A layer a merged plugin names is held
// open by the guest, and its detach is precondition failed as a disk with open files is.
func (s *Server) DetachLayer(_ context.Context, req *v1alpha2.DetachLayerRequest) (*v1alpha2.DetachLayerResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, invalid(err.Error())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.layerMachine(req.GetMachineId())
	if err != nil {
		return nil, err
	}
	i := layerAt(m, req.GetDigest())
	if i < 0 {
		return &v1alpha2.DetachLayerResponse{Machine: proto.CloneOf(m.pb)}, nil
	}
	if m.pb.GetState() == v1alpha2.MachineState_MACHINE_STATE_RUNNING && slices.Contains(m.mergedLayers(), req.GetDigest()) {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "the guest of Machine "+m.pb.GetId()+" has files open on layer "+req.GetDigest())
	}
	m.pb.Layers = append(m.pb.Layers[:i:i], m.pb.Layers[i+1:]...)
	return &v1alpha2.DetachLayerResponse{Machine: proto.CloneOf(m.pb)}, nil
}

// mergedLayers are the digests of the layers the Machine's merged plugins name.
func (m *machine) mergedLayers() []string {
	var digests []string
	for _, sc := range m.scopes() {
		for _, p := range sc.plugins {
			digests = append(digests, p.GetUsrLayer())
			if p.GetEtcLayer() != "" {
				digests = append(digests, p.GetEtcLayer())
			}
		}
	}
	return digests
}

// ApplyPlugins implements v1alpha2.RuntimeServiceServer. The fake's guest takes a plugin of any
// base. It stops the services of the plugins merged before and starts each service of the list
// as an exec named "service/<plugin>/<service>/<n>", n counting the service's starts; a service
// runs the program its argv names, as an exec's command does.
func (s *Server) ApplyPlugins(_ context.Context, req *v1alpha2.ApplyPluginsRequest) (*v1alpha2.ApplyPluginsResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, invalid(err.Error())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, sc, err := s.runningGuest(req.GetMachineId(), req.GetContainer())
	if err != nil {
		return nil, err
	}
	if !slices.Contains(m.pb.GetGuestAgent().GetFeatures(), featurePlugins) {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "the Guest Agent of Machine "+m.pb.GetId()+" lacks the feature "+featurePlugins)
	}
	var missing []string
	for _, p := range req.GetPlugins() {
		for _, d := range []string{p.GetUsrLayer(), p.GetEtcLayer()} {
			if d != "" && layerAt(m, d) < 0 && !slices.Contains(missing, d) {
				missing = append(missing, d)
			}
		}
	}
	if len(missing) > 0 {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+m.pb.GetId()+" has not attached the layers "+strings.Join(missing, ", "))
	}
	for id, e := range sc.execs {
		if strings.HasPrefix(id, "service/") && e.running() {
			e.end(0, 15, false)
		}
	}
	if sc.serviceStarts == nil {
		sc.serviceStarts = map[string]int{}
	}
	resp := &v1alpha2.ApplyPluginsResponse{}
	for _, p := range req.GetPlugins() {
		for _, svc := range p.GetServices() {
			key := p.GetName() + "/" + svc.GetName()
			sc.serviceStarts[key]++
			id := "service/" + key + "/" + strconv.Itoa(sc.serviceStarts[key])
			asked := &v1alpha2.ExecRequest{MachineId: m.pb.GetId(), Container: req.GetContainer(), ExecId: id, Command: slices.Clone(svc.GetArgv())}
			e := &guestExec{record: &v1alpha2.ExecRecord{ExecId: id, Status: v1alpha2.ExecStatus_EXEC_STATUS_STARTED}, asked: asked}
			run, err := s.execRun(sc, asked)
			reason := ""
			if err != nil {
				reason = err.Error()
			} else {
				reason = s.startProgram(sc, e, asked, run)
			}
			if reason != "" {
				e.record = &v1alpha2.ExecRecord{ExecId: id, Status: v1alpha2.ExecStatus_EXEC_STATUS_NOT_STARTED, Reason: reason}
			}
			sc.execs[id] = e
			resp.Services = append(resp.Services, &v1alpha2.PluginServiceExec{Plugin: p.GetName(), Service: svc.GetName(), ExecId: id})
		}
	}
	sc.plugins = proto.CloneOf(req).GetPlugins()
	return resp, nil
}
