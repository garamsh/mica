// Package config reads mica-host's configuration file (ADR 0264 item 11).
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"

	"sigs.k8s.io/json"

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
	return cfg, nil
}

// Permissions are the socket's.
func (s Socket) Permissions() fs.FileMode {
	mode, _ := strconv.ParseUint(s.Mode, 8, 32)
	return fs.FileMode(mode)
}
