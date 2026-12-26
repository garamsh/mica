package driverv1alpha1

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
)

// ContractVersion is the version of the Driver contract this package encodes, as a declaration
// names it.
const ContractVersion = "v1alpha1"

// MinPort is the lowest vsock port a driver may listen on; the Guest Agent has the one below it.
const MinPort = 1025

// maxPort is the highest vsock port; the number above it is VMADDR_PORT_ANY.
const maxPort = 1<<32 - 2

// kindMonitor is the one kind that is given shared memory, whatever its version.
var kindMonitor = regexp.MustCompile(`^monitor/`)

var kindForm = regexp.MustCompile(`^[a-z][a-z0-9-]*/v[1-9][0-9]*((alpha|beta)[1-9][0-9]*)?$`)

// DeclarationSchema is the JSON schema of the list a plugin's config holds under drivers.
//
//go:embed declaration.schema.json
var DeclarationSchema []byte

// Declaration is one device a plugin's config declares.
type Declaration struct {
	// Kind is the device and its version, such as "monitor/v1alpha1".
	Kind string `json:"kind"`
	// Contract is the version of the Driver contract the driver serves.
	Contract string `json:"contract"`
	// Service is the plugin's service that is the driver's program.
	Service string `json:"service"`
	// Port is the vsock port the program listens on.
	Port uint32 `json:"port"`
	// Settings is the JSON schema of the device's settings; absent when it has none.
	Settings json.RawMessage `json:"settings,omitempty"`
	// SharedMemoryBytes is the memory the device shares with the host, for a monitor.
	SharedMemoryBytes uint64 `json:"sharedMemoryBytes,omitempty"`
}

// ParseDeclarations answers the drivers of a plugin's config. It refuses a declaration that breaks
// a rule of the schema, and two of one kind or on one port. It ignores a field it does not know.
func ParseDeclarations(data []byte) ([]Declaration, error) {
	var ds []Declaration
	if err := json.Unmarshal(data, &ds); err != nil {
		return nil, fmt.Errorf("drivers: %w", err)
	}
	kinds, ports := map[string]bool{}, map[uint32]bool{}
	for i, d := range ds {
		if err := d.validate(); err != nil {
			return nil, fmt.Errorf("drivers[%d]: %w", i, err)
		}
		if kinds[d.Kind] {
			return nil, fmt.Errorf("drivers[%d]: kind %q is declared twice", i, d.Kind)
		}
		if ports[d.Port] {
			return nil, fmt.Errorf("drivers[%d]: port %d is declared twice", i, d.Port)
		}
		kinds[d.Kind], ports[d.Port] = true, true
	}
	return ds, nil
}

func (d Declaration) validate() error {
	switch {
	case !kindForm.MatchString(d.Kind):
		return fmt.Errorf("kind %q is not <device>/<version>", d.Kind)
	case d.Contract != ContractVersion:
		return fmt.Errorf("contract %q is not %s", d.Contract, ContractVersion)
	case d.Service == "":
		return errors.New("service is required")
	case d.Port < MinPort || d.Port > maxPort:
		return fmt.Errorf("port %d is not %d to %d", d.Port, MinPort, uint32(maxPort))
	case kindMonitor.MatchString(d.Kind) != (d.SharedMemoryBytes > 0):
		return errors.New("sharedMemoryBytes is for a monitor, and required there")
	}
	if len(d.Settings) > 0 {
		var schema map[string]json.RawMessage
		if err := json.Unmarshal(d.Settings, &schema); err != nil || schema == nil {
			return errors.New("settings is not a JSON schema object")
		}
	}
	return nil
}
