// Package door is the node agent's CSI driver for the gateway's sockets of containers that are no VM
// (ADR 0261). A Pod names an EgressPolicy in an ephemeral volume, and the one container that mounts
// the volume gets a door: a directory of its own with the gateway's socket in it, read-only.
package door

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/garamsh/sluice/egressapi"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/lib/atomicfile"
)

// DriverName is the driver's in a Pod's volume and in the CSIDriver object.
const DriverName = "gateway-socket.sandbox.garam.sh"

// What is in a door: the proxy's socket, the model APIs' socket and, where the gateway made a CA for
// the container, its certificate.
const (
	socketName      = "gateway.sock"
	llmSocketName   = "llm.sock"
	certificateName = "ca.pem"
)

// SweepInterval is how often the driver looks for doors whose Pod is gone.
const SweepInterval = time.Minute

// syncTimeout is how long a door that is taken away waits for a gateway that hangs.
const syncTimeout = 10 * time.Second

// Gateway serves the doors its DoorKeeper holds; *node.Egress is one.
type Gateway interface {
	// Sync has the gateway take the doors as they are now.
	Sync(ctx context.Context) error
	// ServeDoor answers nil once the gateway serves the door of id.
	ServeDoor(ctx context.Context, id string) error
}

// RuntimeHandlerReader reads the handler a RuntimeClass names.
type RuntimeHandlerReader interface {
	RuntimeHandler(ctx context.Context, runtimeClass string) (string, error)
}

// Options are where the driver keeps its doors and whom it serves.
type Options struct {
	// KubeletRoot is the kubelet's root directory, at the same path here as on the node.
	KubeletRoot string
	// Dir holds a directory for each door, which the gateway sees at the same path.
	Dir string
	// StateDir holds a record of each door, which outlives the node agent and a reboot.
	StateDir string
	// Node is the Node's name.
	Node string
	// VMHandlers are the runtime handlers whose Pods are VMs.
	VMHandlers []string
}

// record is what the driver keeps of a door.
type record struct {
	Volume    volume `json:"volume"`
	Namespace string `json:"namespace"`
	Pod       string `json:"pod"`
	Container string `json:"container"`
	Policy    string `json:"policy"`

	// closing is set once the door is being taken away: no table holds it any more.
	closing bool
}

// id is the container's in the gateway's table and the name of its directory. It is made of the Pod's
// uid and the container's name alone, neither of which holds a "/".
func (r record) id() string {
	sum := sha256.Sum256([]byte(r.Volume.PodUID + "/" + r.Container))
	return fmt.Sprintf("c-%x", sum[:20])
}

// Driver is the node's doors: the CSI driver the kubelet asks, and the DoorKeeper of the gateway's
// table.
type Driver struct {
	opts    Options
	pods    node.PodReader
	classes RuntimeHandlerReader
	gateway Gateway
	mounts  mounter
	log     *slog.Logger

	// changing is held while one door is made or taken away.
	changing sync.Mutex
	// mu guards held, which the gateway's table is made from while a door is being changed.
	mu   sync.Mutex
	held map[volume]record
}

// New answers the driver with the doors an earlier run recorded.
func New(opts Options, pods node.PodReader, classes RuntimeHandlerReader, gateway Gateway, log *slog.Logger) (*Driver, error) {
	if !filepath.IsAbs(opts.KubeletRoot) || filepath.Clean(opts.KubeletRoot) != opts.KubeletRoot {
		return nil, fmt.Errorf("the kubelet's root directory %q is not an absolute, clean path", opts.KubeletRoot)
	}
	if opts.Node == "" {
		return nil, errors.New("the Node has no name")
	}
	if err := os.MkdirAll(opts.StateDir, 0o700); err != nil {
		return nil, fmt.Errorf("the doors' state directory: %w", err)
	}
	d := &Driver{opts: opts, pods: pods, classes: classes, gateway: gateway, log: log, held: map[volume]record{},
		mounts: bindMounter{pods: filepath.Join(opts.KubeletRoot, "pods"), doors: opts.Dir}}
	files, err := os.ReadDir(opts.StateDir)
	if err != nil {
		return nil, fmt.Errorf("the doors' state directory: %w", err)
	}
	for _, f := range files {
		if filepath.Ext(f.Name()) != ".json" {
			continue
		}
		r, err := readRecord(filepath.Join(opts.StateDir, f.Name()))
		if err != nil {
			// The other doors are not held up by it. Its container has to be started again to
			// get its socket: one that runs sees the directory that is removed.
			log.Error("a door's record is not read: its container reaches nothing", "error", err)
			continue
		}
		d.held[r.Volume] = r
	}
	return d, nil
}

func readRecord(path string) (record, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return record{}, err
	}
	var r record
	if err := json.Unmarshal(b, &r); err != nil {
		return record{}, fmt.Errorf("%s: %w", path, err)
	}
	if recordName(r.Volume) != filepath.Base(path) {
		return record{}, fmt.Errorf("%s is the record of the volume %q of the Pod %q", path, r.Volume.Name, r.Volume.PodUID)
	}
	return r, nil
}

func recordName(v volume) string { return v.PodUID + "." + v.Name + ".json" }

// Doors answers every open door by ID, each with its directory made, which the gateway needs to listen
// in. One whose directory cannot be made is logged and left out: the gateway refuses a whole table for
// one socket it cannot open.
func (d *Driver) Doors() []node.Door {
	d.mu.Lock()
	held := slices.Collect(maps.Values(d.held))
	d.mu.Unlock()
	var doors []node.Door
	for _, r := range held {
		if r.closing {
			continue
		}
		if err := d.makeDir(r.id()); err != nil {
			d.log.Error("a door's directory is not made: its container reaches nothing", "namespace", r.Namespace, "pod", r.Pod, "container", r.Container, "error", err)
			continue
		}
		doors = append(doors, node.Door{
			ID: r.id(), Policy: r.Policy,
			Container: egressapi.Container{PodUID: r.Volume.PodUID, Name: r.Container, Namespace: r.Namespace, Pod: r.Pod},
			Socket:    filepath.Join(d.opts.Dir, r.id(), socketName),
			LLMSocket: filepath.Join(d.opts.Dir, r.id(), llmSocketName),
		})
	}
	slices.SortFunc(doors, func(a, b node.Door) int { return strings.Compare(a.ID, b.ID) })
	return doors
}

// makeDir makes the door's directory, which everybody may enter who reaches it, below one that root
// alone enters. The modes are set apart from the making, which the process's umask narrows.
func (d *Driver) makeDir(id string) error {
	if err := os.MkdirAll(d.opts.Dir, 0o700); err != nil {
		return err
	}
	root, err := os.OpenRoot(d.opts.Dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.Chmod(".", 0o700); err != nil {
		return err
	}
	if err := root.Mkdir(id, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return root.Chmod(id, 0o755)
}

// Unlock lets everybody who reaches the door of id use its sockets.
func (d *Driver) Unlock(id string) error {
	root, err := os.OpenRoot(d.opts.Dir)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, name := range []string{socketName, llmSocketName} {
		socket := filepath.Join(id, name)
		info, err := root.Lstat(socket)
		if err != nil {
			return err
		}
		if info.Mode().Type() != fs.ModeSocket {
			return fmt.Errorf("%s is no socket", socket)
		}
		if err := root.Chmod(socket, 0o666); err != nil {
			return err
		}
	}
	return nil
}

// Trust puts the certificate into the door of id, where it is not there already, and takes away the one
// that is there where certificate is empty. Its container sees the old one or the new one and never a
// part. The gateway may write beside it, so no link is followed out of the door.
func (d *Driver) Trust(id, certificate string) error {
	doors, err := os.OpenRoot(d.opts.Dir)
	if err != nil {
		return err
	}
	defer doors.Close()
	door, err := doors.OpenRoot(id)
	if err != nil {
		return err
	}
	defer door.Close()
	if certificate == "" {
		if err := door.Remove(certificateName); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	if held, err := door.ReadFile(certificateName); err == nil && string(held) == certificate {
		return nil
	}
	const made = "." + certificateName
	if err := door.WriteFile(made, []byte(certificate), 0o644); err != nil {
		return err
	}
	if err := door.Chmod(made, 0o644); err != nil {
		return err
	}
	return door.Rename(made, certificateName)
}

// open makes r's door and mounts it.
func (d *Driver) open(ctx context.Context, r record) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := d.room(r.Volume); err != nil {
		return err
	}
	// The record comes first, so that no door is ever there that nobody knows of.
	if err := atomicfile.Write(filepath.Join(d.opts.StateDir, recordName(r.Volume)), b, 0o600); err != nil {
		return fmt.Errorf("record the door: %w", err)
	}
	d.hold(r)
	if err := d.gateway.ServeDoor(ctx, r.id()); err != nil {
		return fmt.Errorf("the gateway does not serve the sockets: %w", err)
	}
	return d.mounts.mount(r.id(), r.Volume)
}

// room answers why the node has no place for a door at v beside those it has.
func (d *Driver) room(v volume) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, held := d.held[v]; !held && len(d.held) >= node.MaxDoors {
		return fmt.Errorf("the node has %d containers with a gateway's socket, and it may have no more", node.MaxDoors)
	}
	return nil
}

// shut takes the door of v away: first its socket, so that a mount that cannot be taken away leads
// nowhere, then the mount, and the record last. What is gone already is no failure.
func (d *Driver) shut(ctx context.Context, v volume) error {
	d.mu.Lock()
	r, known := d.held[v]
	d.mu.Unlock()
	if known {
		r.closing = true
		d.hold(r)
		// A gateway that does not answer now gets its table at the node agent's next pass.
		syncing, cancel := context.WithTimeout(ctx, syncTimeout)
		err := d.gateway.Sync(syncing)
		cancel()
		if err != nil {
			d.log.Warn("the gateway still holds a door that is taken away", "door", r.id(), "error", err)
		}
		if err := d.removeDir(r.id()); err != nil {
			return fmt.Errorf("remove the door's directory: %w", err)
		}
	}
	if err := d.mounts.unmount(v); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(d.opts.StateDir, recordName(v))); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove the door's record: %w", err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.held, v)
	return nil
}

func (d *Driver) removeDir(id string) error {
	root, err := os.OpenRoot(d.opts.Dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	return root.RemoveAll(id)
}

func (d *Driver) hold(r record) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.held[r.Volume] = r
}

// Run takes away, at once and every interval until ctx ends, each door whose Pod the API server no
// longer has, and each door's directory that no record is of.
func (d *Driver) Run(ctx context.Context, interval time.Duration) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		d.sweep(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (d *Driver) sweep(ctx context.Context) {
	d.mu.Lock()
	held := slices.Collect(maps.Values(d.held))
	d.mu.Unlock()
	for _, r := range held {
		if err := d.sweepOne(ctx, r); err != nil && ctx.Err() == nil {
			d.log.Warn("look for a door whose Pod is gone", "namespace", r.Namespace, "pod", r.Pod, "door", r.id(), "error", err)
		}
	}
	if err := d.sweepDirs(); err != nil {
		d.log.Warn("look for the directories of doors that are gone", "error", err)
	}
}

// sweepDirs removes the directories that are no door's, such as that of a door whose record was not
// read.
func (d *Driver) sweepDirs() error {
	d.changing.Lock()
	defer d.changing.Unlock()
	left, err := os.ReadDir(d.opts.Dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	d.mu.Lock()
	known := map[string]bool{}
	for _, r := range d.held {
		known[r.id()] = true
	}
	d.mu.Unlock()
	for _, dir := range left {
		if known[dir.Name()] {
			continue
		}
		d.log.Info("a directory that is no door's is removed", "door", dir.Name())
		if err := d.removeDir(dir.Name()); err != nil {
			return err
		}
	}
	return nil
}

func (d *Driver) sweepOne(ctx context.Context, r record) error {
	pod, err := d.pods.Pod(ctx, r.Namespace, r.Pod)
	if err != nil && !errors.Is(err, node.ErrPodNotFound) {
		return err
	}
	if err == nil && pod.UID == r.Volume.PodUID {
		return nil
	}
	// A uid is never used again, so what was read holds while another door is being changed.
	d.changing.Lock()
	defer d.changing.Unlock()
	d.log.Info("a door's Pod is gone: the door is taken away", "namespace", r.Namespace, "pod", r.Pod, "door", r.id())
	return d.shut(ctx, r.Volume)
}
