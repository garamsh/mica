// Package config reads mica-host's configuration file (ADR 0265 item 11).
package config

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"

	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/json"

	"github.com/garamsh/mica/host/internal/devices/confine"
	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/lib/trust"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// DefaultPath is where mica-host looks for its file.
const DefaultPath = "/etc/mica/host.json"

// Config is the file. It holds no secret.
type Config struct {
	// Socket is the administration socket.
	Socket Socket `json:"socket,omitzero"`
	// SocketDir is the directory each client socket is served in, in one of its
	// own; DefaultSocketDir when empty.
	SocketDir string `json:"socket_dir,omitempty"`
	// StateDir is the directory mica-host keeps its state in, made when there
	// is none; DefaultStateDir when empty.
	StateDir string `json:"state_dir,omitempty"`
	// Runtimes are the sockets of the micads of this host, by the
	// runtimeClassName that names each.
	Runtimes map[string]string `json:"runtimes"`
	// TrustPolicy is the signers of images that are trusted, and whether a
	// signature is required. Nothing is trusted or required without one.
	TrustPolicy workspaceapi.TrustPolicySpec `json:"trust_policy,omitzero"`
	// Devices is how the devices that plugins bring are read. No computer has
	// one without it.
	Devices *Devices `json:"devices,omitempty"`
}

// Devices is how the program runs that reads what the devices of a computer
// send, in a confined process for each computer that has any on.
type Devices struct {
	// Reader is the program mica-device-reader, alone in a directory that only
	// root writes.
	Reader string `json:"reader"`
	// Cgroup is the directory in the cgroup v2 hierarchy for those processes,
	// which nothing else uses: what runs there is ended at the start.
	Cgroup string `json:"cgroup"`
	// Users are the user numbers they run as, which nothing else on the host
	// runs as: each as another one, so Count is the most computers with
	// devices on.
	Users Users `json:"users"`
	// MemoryLimit is the most shared memory, as a Kubernetes quantity, that the
	// devices of a computer may declare; DefaultDeviceMemory when empty.
	MemoryLimit string `json:"memory_limit,omitempty"`
	// ReadersMemoryLimit is the most memory that the processes have together;
	// DefaultReadersMemory when empty.
	ReadersMemoryLimit string `json:"readers_memory_limit,omitempty"`
}

// Users is a range of user numbers.
type Users struct {
	First uint32 `json:"first"`
	Count uint32 `json:"count"`
}

// Socket is where the administration socket is, and who opens it. Who does may
// do everything mica-host can.
type Socket struct {
	// Path is DefaultSocket when empty.
	Path string `json:"path,omitempty"`
	// Mode is the socket's permissions in octal; DefaultMode when empty.
	Mode string `json:"mode,omitempty"`
}

// What a file that leaves a field out gets.
const (
	DefaultSocket    = "/run/mica-host/host.sock"
	DefaultMode      = "0600"
	DefaultSocketDir = "/run/mica-host/clients"
	DefaultStateDir  = "/var/lib/mica-host"

	DefaultDeviceMemory  = "64Mi"
	DefaultReadersMemory = "4Gi"
)

// permissions are those of a socket in octal. Every one is open to its owner,
// who would else be refused by its own socket.
var permissions = regexp.MustCompile(`^0?6[0-7]{2}$`)

// Load reads the file at path, and refuses one with a field that is unknown,
// is there twice or has no meaning.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read the configuration: %w", err)
	}
	cfg, err := parse(raw)
	if err != nil {
		return nil, fmt.Errorf("the configuration %s: %w", path, err)
	}
	return cfg, nil
}

func parse(raw []byte) (*Config, error) {
	cfg := &Config{}
	strict, err := json.UnmarshalStrict(raw, cfg)
	if err := errors.Join(append(strict, err)...); err != nil {
		return nil, err
	}
	for _, field := range []struct {
		value *string
		unset string
	}{
		{&cfg.Socket.Path, DefaultSocket}, {&cfg.Socket.Mode, DefaultMode},
		{&cfg.SocketDir, DefaultSocketDir}, {&cfg.StateDir, DefaultStateDir},
	} {
		if *field.value == "" {
			*field.value = field.unset
		}
	}
	paths := map[string]string{"socket.path": cfg.Socket.Path, "socket_dir": cfg.SocketDir, "state_dir": cfg.StateDir}
	for name, socket := range cfg.Runtimes {
		if name == "" {
			return nil, errors.New("runtimes: a micad has no name")
		}
		paths["runtimes."+name] = socket
	}
	if d := cfg.Devices; d != nil {
		paths["devices.reader"], paths["devices.cgroup"] = d.Reader, d.Cgroup
	}
	for _, field := range slices.Sorted(maps.Keys(paths)) {
		if !filepath.IsAbs(paths[field]) {
			return nil, fmt.Errorf("%s: %q is not an absolute path", field, paths[field])
		}
	}
	if len(cfg.Runtimes) == 0 {
		return nil, errors.New("runtimes: no micad is named, so no computer could run")
	}
	if !permissions.MatchString(cfg.Socket.Mode) {
		return nil, fmt.Errorf("socket.mode: %q is not the permissions of a socket in octal, such as 0660", cfg.Socket.Mode)
	}
	if _, err := trust.NewPolicy(cfg.TrustPolicy); err != nil {
		return nil, fmt.Errorf("trust_policy: %w", err)
	}
	if cfg.Devices != nil {
		if _, err := cfg.Devices.Readers(); err != nil {
			return nil, fmt.Errorf("devices.%w", err)
		}
	}
	return cfg, nil
}

// Readers is how the processes are run, or an error that begins with the name
// of the field it is about.
func (d Devices) Readers() (node.ReaderConfig, error) {
	if d.Users.First == 0 || d.Users.Count == 0 || d.Users.Count > math.MaxUint32-d.Users.First {
		return node.ReaderConfig{}, fmt.Errorf("users: %d numbers from %d are not user numbers above 0", d.Users.Count, d.Users.First)
	}
	one, err := quantity("memory_limit", cmp.Or(d.MemoryLimit, DefaultDeviceMemory))
	if err != nil {
		return node.ReaderConfig{}, err
	}
	all, err := quantity("readers_memory_limit", cmp.Or(d.ReadersMemoryLimit, DefaultReadersMemory))
	if err != nil {
		return node.ReaderConfig{}, err
	}
	cfg := node.ReaderConfig{
		Config:            confine.Config{Program: d.Reader, Cgroup: d.Cgroup, MemoryBytes: all, Users: confine.Users{First: d.Users.First, Count: d.Users.Count}},
		DeviceMemoryBytes: one,
	}
	if least := cfg.OneVM(); all < least {
		return node.ReaderConfig{}, fmt.Errorf("readers_memory_limit: it is below %d bytes, what the process of one computer may take", least)
	}
	return cfg, nil
}

func quantity(field, value string) (uint64, error) {
	q, err := resource.ParseQuantity(value)
	if err != nil || q.Sign() <= 0 {
		return 0, fmt.Errorf("%s: %q is not a quantity above 0", field, value)
	}
	return uint64(q.Value()), nil
}

// Permissions are the socket's.
func (s Socket) Permissions() fs.FileMode {
	mode, _ := strconv.ParseUint(s.Mode, 8, 32)
	return fs.FileMode(mode)
}
