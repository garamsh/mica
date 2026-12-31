package machine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// FeaturePlugins is the Guest Agent's feature of ApplyPlugins (guest.md
// §Hello). An agent that does not serve it refuses the call as one it does not
// know, so plugins are applied only on a guest that named it at its boot.
const FeaturePlugins = "plugins/v1"

// MaxLayers is the most layers one Machine attaches: 32 plugins of two layers
// each (ADR 0180 item 3).
const MaxLayers = 64

// Layer is a plugin layer a Machine has attached (ADR 0180): the digest it is
// named by, its size and the filesystem UUID its EROFS superblock carries,
// which the guest mounts it by.
type Layer struct {
	Digest    string
	SizeBytes uint64
	UUID      string
}

// LayerFile is a layer the node's layer directory holds, and the path of its
// file.
type LayerFile struct {
	Layer
	Path string
}

// ErrLayerAbsent is a digest the node's layer directory holds no file of.
var ErrLayerAbsent = errors.New("the node's layer directory holds no such layer")

// ErrLayerInvalid is a file of the node's layer directory that fails a check
// of ADR 0180 item 1: not regular, reached through a link, not readable by all
// or writable by its group or others, no EROFS, or a content that does not
// hash to the digest it is named by.
var ErrLayerInvalid = errors.New("the node's layer file fails its checks")

// Layers is the node's layer directory (ADR 0180 item 1). Open returns the
// layer of the digest, "sha256:<hex>", once its file is checked: a regular
// file reached through no link at its last component, readable by all,
// writable by no group or other, an EROFS, and whose content hashes to the
// digest. A digest of no file is ErrLayerAbsent; a file that fails a check is
// ErrLayerInvalid naming why; any other error is one of reading it.
type Layers interface {
	Open(ctx context.Context, digest string) (LayerFile, error)
}

// WithLayers sets the node's layer directory. Without it the node has none,
// and the layer calls and Apply plugins are ErrPreconditionFailed.
func WithLayers(l Layers) Option {
	return func(s *service) { s.layers = l }
}

// Plugin is one plugin Apply plugins names: its layers by digest, the etc
// layer empty for none, the base it was built for and its services.
type Plugin struct {
	Name     string
	UsrLayer string
	EtcLayer string
	Base     PluginBase
	Services []PluginService
}

// PluginBase is the guest a plugin was built for: os-release's ID and
// VERSION_ID and the architecture.
type PluginBase struct {
	OSID, OSVersionID, Architecture string
}

// PluginService is a program a plugin runs while it is merged.
type PluginService struct {
	Name string
	Argv []string
	// Restart is when the guest starts it again; a Guest Agent without
	// FeatureDrivers runs it once.
	Restart RestartPolicy
}

// RestartPolicy is when a service that ended is started again.
type RestartPolicy int

// RestartNo is the policy of a service that names none.
const (
	RestartNo RestartPolicy = iota
	RestartOnFailure
	RestartAlways
)

// GuestPlugin is a plugin as the guest takes it: its layers by the filesystem
// UUIDs of the Machine's record, the etc one empty for none.
type GuestPlugin struct {
	Name     string
	UsrUUID  string
	EtcUUID  string
	Base     PluginBase
	Services []PluginService
}

// PluginServiceExec is a merged plugin's service and the exec it runs under,
// "service/<plugin>/<service>/<n>", which the exec calls read.
type PluginServiceExec struct {
	Plugin, Service string
	Exec            ExecID
	// Restarts is how many times the guest started it again, and LastEnd how the
	// run before this one ended, nil when it was not.
	Restarts uint32
	LastEnd  *ExecRecord
}

// PluginRefusedError is a plugin the guest refused for its base, with the
// guest's reason; the guest changed nothing.
type PluginRefusedError struct {
	Plugin, Reason string
}

func (e *PluginRefusedError) Error() string {
	return fmt.Sprintf("the guest refused plugin %q: %s", e.Plugin, e.Reason)
}

// serviceExecPrefix starts the exec identifier of every plugin service. The
// guest refuses an Exec under it, and the exec calls read such an exec from
// the guest, as micad keeps no entry of it.
const serviceExecPrefix = "service/"

func serviceExec(exec ExecID) bool { return strings.HasPrefix(string(exec), serviceExecPrefix) }

// layerDisk is the disk ID a layer's drive and its guest device go by: no disk
// ID can be it, since a disk ID holds no "/".
func layerDisk(digest string) DiskID { return DiskID("layer/" + digest) }

// layerDevice is a layer's block device, read-only.
func layerDevice(f LayerFile) BlockDevice {
	return BlockDevice{Disk: layerDisk(f.Digest), Path: f.Path, ReadOnly: true}
}

// layerAttachment is how the guest finds a layer's device: read-only, mounted
// nowhere, since ApplyPlugins mounts it.
func layerAttachment(digest string) DiskAttachment {
	return DiskAttachment{Disk: layerDisk(digest), ReadOnly: true}
}

func (m Machine) layer(digest string) (Layer, bool) {
	i := slices.IndexFunc(m.Layers, func(l Layer) bool { return l.Digest == digest })
	if i < 0 {
		return Layer{}, false
	}
	return m.Layers[i], true
}

// openLayer opens the layer of the digest, as the outcome a call answers with
// when it cannot.
func (s *service) openLayer(ctx context.Context, digest string) (LayerFile, error) {
	f, err := s.layers.Open(ctx, digest)
	switch {
	case errors.Is(err, ErrLayerAbsent):
		return LayerFile{}, fail(ErrNotFound, "the node's layer directory holds no layer %s", digest)
	case errors.Is(err, ErrLayerInvalid):
		return LayerFile{}, fail(ErrPreconditionFailed, "%v", err)
	case err != nil:
		return LayerFile{}, fail(ErrFailed, "open layer %s: %v", digest, err)
	}
	return f, nil
}

// requireLayers refuses a layer call on a node with no layer directory.
func (s *service) requireLayers(call string) error {
	if s.layers == nil {
		return fail(ErrPreconditionFailed, "%s: the node has no layer directory; its configuration names no layers.directory", call)
	}
	return nil
}

// layerMachine is the record of a Machine a layer call may change: one with a
// Guest Agent, neither Faulted nor Paused.
func (s *service) layerMachine(id MachineID, call string) (*Record, Machine, error) {
	rec, err := s.machine(id)
	if err != nil {
		return nil, Machine{}, err
	}
	m := *rec.Machine
	if err := s.requireNotFaulted(m, call); err != nil {
		return nil, Machine{}, err
	}
	if err := m.requireAgent(call); err != nil {
		return nil, Machine{}, err
	}
	if m.State == StatePaused {
		return nil, Machine{}, fail(ErrPreconditionFailed, "Machine %q is Paused and its guest cannot %s; resume it first", id, call)
	}
	return rec, m, nil
}

// AttachLayer attaches the layer of the digest to the Machine, read-only
// (ADR 0180 item 3). Any number of Machines attach one layer, and none is
// given it. A Running Machine's VMM gets the drive and its guest finds the
// device; a Created or Stopped Machine's layers are plugged at its next start.
// A repeat succeeds.
func (s *service) AttachLayer(ctx context.Context, id MachineID, digest string) error {
	if err := s.requireLayers("attach layer"); err != nil {
		return err
	}
	defer s.lock(id)()
	ctx, cancel := s.accepted(ctx, 0)
	defer cancel()
	rec, m, err := s.layerMachine(id, "attach layer")
	if err != nil {
		return err
	}
	// Start plugs every attached layer, so a Driver that cannot hot-plug takes
	// no attach in any state, as a disk's attach (ADR 0041).
	if !s.driver.Info().has(CapabilityDiskHotplug) {
		return fail(ErrUnsupported, "the Driver cannot hot-plug, so it cannot attach a layer to a %s Machine", m.State)
	}
	if _, attached := m.layer(digest); attached {
		return s.convergeLayer(ctx, rec, digest)
	}
	if len(m.Layers) >= MaxLayers {
		return fail(ErrPreconditionFailed, "Machine %q has %d layers, the most it attaches", id, MaxLayers)
	}
	f, err := s.openLayer(ctx, digest)
	if err != nil {
		return err
	}
	next := m.clone()
	next.Layers = append(next.Layers, f.Layer)
	if err := s.commit(ctx, rec, next); err != nil {
		return fail(ErrFailed, "record layer %s: %v", digest, err)
	}
	if m.State == StateRunning {
		return s.plugLayer(ctx, rec, f, m)
	}
	return nil
}

// plugLayer puts a layer the record lists on the running VMM and has the guest
// find it. A step that fails is undone and the record set back to without.
func (s *service) plugLayer(ctx context.Context, rec *Record, f LayerFile, without Machine) error {
	id, dev := rec.ID, layerDevice(f)
	if err := s.driver.AttachDisk(ctx, id, dev); err != nil {
		ctx, cancel := s.compensating(ctx)
		defer cancel()
		if cerr := s.commit(ctx, rec, without); cerr != nil {
			return s.unrecorded(rec, cerr)
		}
		return fail(ErrFailed, "attach layer %s: %v", f.Digest, err)
	}
	if err := s.guestFindsDisk(ctx, id, layerAttachment(f.Digest)); err != nil {
		ctx, cancel := s.compensating(ctx)
		defer cancel()
		if derr := s.driver.DetachDisk(ctx, id, dev.Disk); derr != nil {
			return s.diverged(rec, "layer %s is on the VMM, the guest could not find it (%v) and the Driver could not detach it: %v", f.Digest, err, derr)
		}
		if cerr := s.commit(ctx, rec, without); cerr != nil {
			return s.unrecorded(rec, cerr)
		}
		return fail(ErrFailed, "the guest could not find layer %s: %v", f.Digest, err)
	}
	return nil
}

// convergeLayer answers an attach of a layer the record lists, as converge
// does a disk's: on a Running Machine the VMM is asked whether it has the
// drive, and one it lacks is plugged now.
func (s *service) convergeLayer(ctx context.Context, rec *Record, digest string) error {
	m := *rec.Machine
	if m.State != StateRunning {
		return nil
	}
	state, err := s.driver.Drive(ctx, m.ID, layerDisk(digest))
	if err != nil {
		return fail(ErrFailed, "read the drive of layer %s from the VMM of Machine %q: %v", digest, m.ID, err)
	}
	switch state {
	case DriveAtBoot:
		return nil
	case DriveHotPlugged:
		if err := s.guestFindsDisk(ctx, m.ID, layerAttachment(digest)); err != nil {
			return fail(ErrFailed, "the guest of Machine %q could not find layer %s, which the VMM has: %v", m.ID, digest, err)
		}
		return nil
	}
	f, err := s.openLayer(ctx, digest)
	if err != nil {
		return err
	}
	without := m.clone()
	without.Layers = slices.DeleteFunc(without.Layers, func(l Layer) bool { return l.Digest == digest })
	return s.plugLayer(ctx, rec, f, without)
}

// DetachLayer detaches the layer of the digest from the Machine. On a Running
// Machine the guest releases the device first, and a device whose files are
// open, as a merged plugin's are, is ErrPreconditionFailed. A layer the
// Machine has not attached succeeds.
func (s *service) DetachLayer(ctx context.Context, id MachineID, digest string) error {
	if err := s.requireLayers("detach layer"); err != nil {
		return err
	}
	defer s.lock(id)()
	ctx, cancel := s.accepted(ctx, 0)
	defer cancel()
	rec, m, err := s.layerMachine(id, "detach layer")
	if err != nil {
		return err
	}
	if _, attached := m.layer(digest); !attached {
		return nil
	}
	disk := layerDisk(digest)
	if m.State == StateRunning {
		if err := s.guestReleasesDisk(ctx, id, disk, true); err != nil {
			switch {
			case errors.Is(err, ErrDiskInUse):
				return fail(ErrPreconditionFailed, "the guest of Machine %q is using layer %s: %v", id, digest, err)
			case errors.Is(err, ErrDiskUnknown):
				return fail(ErrPreconditionFailed, "the guest of Machine %q never found layer %s while it ran, so it cannot release it; stop the Machine to detach it", id, digest)
			}
			return fail(ErrFailed, "the guest could not release layer %s: %v", digest, err)
		}
		if err := s.driver.DetachDisk(ctx, id, disk); err != nil {
			ctx, cancel := s.compensating(ctx)
			defer cancel()
			_ = s.guestFindsDisk(ctx, id, layerAttachment(digest))
			return fail(ErrFailed, "detach layer %s: %v", digest, err)
		}
	}
	next := m.clone()
	next.Layers = slices.DeleteFunc(next.Layers, func(l Layer) bool { return l.Digest == digest })
	if err := s.commit(ctx, rec, next); err != nil {
		return s.unrecorded(rec, err)
	}
	return nil
}

// plugLayersAtStart puts each layer the Machine names on the VMM Start has
// booted, after its disks, and has the guest find it.
func (s *service) plugLayersAtStart(ctx context.Context, m Machine) error {
	for _, l := range m.Layers {
		if s.layers == nil {
			return fmt.Errorf("plug layer %s: the node has no layer directory", l.Digest)
		}
		f, err := s.layers.Open(ctx, l.Digest)
		if err != nil {
			return fmt.Errorf("open layer %s: %w", l.Digest, err)
		}
		if err := s.driver.AttachDisk(ctx, m.ID, layerDevice(f)); err != nil {
			return fmt.Errorf("attach layer %s: %w", l.Digest, err)
		}
		if err := s.guest.FindDisk(ctx, m.ID, layerAttachment(l.Digest)); err != nil {
			return fmt.Errorf("the guest could not find layer %s: %w", l.Digest, err)
		}
	}
	return nil
}

// pluginsAnswer is how long a guest may take to merge a list of plugins. It
// gives each service the list leaves out ten seconds to end, one after another.
// A change the call did not wait for goes on in the guest, and a repeat of the
// list answers it.
const pluginsAnswer = 2 * time.Minute

// ApplyPlugins has the guest of the Running Machine merge the plugins, the
// whole list, the first lowest (ADR 0180 item 4), and returns each service's
// exec. Every layer a plugin names must be attached; the guest takes each by
// the filesystem UUID the Machine's record holds.
func (s *service) ApplyPlugins(ctx context.Context, id MachineID, plugins []Plugin) ([]PluginServiceExec, error) {
	if err := s.requireLayers("apply plugins"); err != nil {
		return nil, err
	}
	if err := s.requireRunningIn(ctx, id, "apply plugins"); err != nil {
		return nil, err
	}
	if err := s.requireFeature(id, FeaturePlugins, "apply plugins"); err != nil {
		return nil, err
	}
	rec, err := s.machine(id)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	m := rec.Machine.clone()
	s.mu.Unlock()
	var missing []string
	uuid := func(digest string) string {
		if digest == "" {
			return ""
		}
		l, ok := m.layer(digest)
		if !ok && !slices.Contains(missing, digest) {
			missing = append(missing, digest)
		}
		return l.UUID
	}
	restarts := s.agentServes(id, FeatureDrivers)
	guest := make([]GuestPlugin, 0, len(plugins))
	for _, p := range plugins {
		services := slices.Clone(p.Services)
		for i := range services {
			if !restarts {
				services[i].Restart = RestartNo
			}
		}
		guest = append(guest, GuestPlugin{Name: p.Name, UsrUUID: uuid(p.UsrLayer), EtcUUID: uuid(p.EtcLayer), Base: p.Base, Services: services})
	}
	if len(missing) > 0 {
		return nil, fail(ErrPreconditionFailed, "Machine %q has not attached the layers %s", id, strings.Join(missing, ", "))
	}
	ctx, cancel := context.WithTimeout(ctx, s.pluginsAnswer)
	defer cancel()
	execs, err := s.guest.ApplyPlugins(ctx, id, guest)
	var refused *PluginRefusedError
	switch {
	case errors.As(err, &refused):
		return nil, fail(ErrPreconditionFailed, "%v", refused)
	case err != nil:
		return nil, guestFailure(err, "apply plugins")
	}
	return execs, nil
}
