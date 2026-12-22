package forward

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/garamsh/mica/lib/shimapi"
)

// Config is the shim's configuration for one containerd runtime handler: the
// JSON file the handler's runtime options name (ADR 0126 item 3).
type Config struct {
	// RuntimeHandler is the handler's name, which is the RuntimeClass's,
	// such as "mica-light".
	RuntimeHandler string `json:"runtimeHandler"`
	// Socket is the node agent's shim API socket; shimapi.DefaultSocket when
	// empty.
	Socket string `json:"socket,omitempty"`
}

// LoadConfig reads the configuration at path. It refuses a field it does not
// know, a missing runtime handler and a socket path that is not absolute.
func LoadConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read shim configuration: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var cfg Config
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("shim configuration %s: %w", path, err)
	}
	if cfg.RuntimeHandler == "" {
		return Config{}, fmt.Errorf("shim configuration %s: %w", path, errors.New("runtimeHandler is empty"))
	}
	if cfg.Socket == "" {
		cfg.Socket = shimapi.DefaultSocket
	}
	if !filepath.IsAbs(cfg.Socket) {
		return Config{}, fmt.Errorf("shim configuration %s: socket %q is not absolute", path, cfg.Socket)
	}
	return cfg, nil
}

// SaveConfig writes cfg to path as LoadConfig reads it, readable by root
// alone: the shim keeps it in a container's bundle so that a later
// `containerd-shim-mica-v2 delete`, which containerd runs without the
// handler's options, finds the node agent the container was created on.
func SaveConfig(path string, cfg Config) error {
	data, err := json.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("encode shim configuration: %w", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write shim configuration: %w", err)
	}
	return nil
}
