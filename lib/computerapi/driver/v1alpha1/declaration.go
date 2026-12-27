package driverv1alpha1

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// ContractVersion is the version of the Driver contract this package encodes, as a declaration
// names it.
const ContractVersion = "v1alpha1"

// MinPort is the lowest vsock port a driver may listen on; the Guest Agent has the one below it.
const MinPort = 1025

// maxPort is the highest vsock port; the number above it is VMADDR_PORT_ANY.
const maxPort = 1<<32 - 2

// The bounds of a monitor's shared memory. Two slots let the driver write one while the host copies
// the other.
const (
	MinSlots     = 2
	MaxSlots     = 16
	MaxSlotBytes = 256 << 20
	// slotAlign is what a slot's size is a multiple of, so each begins on a page.
	slotAlign = 4096
)

// maxSettingsBytes bounds the schema of a device's settings, which another party wrote and the host
// runs.
const maxSettingsBytes = 64 << 10

// deviceMonitor is the one device that is given shared memory, whatever its version.
const deviceMonitor = "monitor"

const schemaDialect = "https://json-schema.org/draft/2020-12/schema"

var versionForm = regexp.MustCompile(`^v[1-9][0-9]*((alpha|beta)[1-9][0-9]*)?$`)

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
	// SharedMemory is the memory a monitor's frames are written to; nil for another device.
	SharedMemory *SlotLayout `json:"sharedMemory,omitempty"`
}

// SlotLayout is how a monitor's shared memory is divided. The host adds what its VMM needs around it.
type SlotLayout struct {
	Slots uint32 `json:"slots"`
	// SlotBytes holds the largest picture the monitor can make.
	SlotBytes uint64 `json:"slotBytes"`
}

// Device is the kind without its version, such as "monitor".
func (d Declaration) Device() string {
	name, _, _ := strings.Cut(d.Kind, "/")
	return name
}

// ParseDeclarations answers the drivers of a plugin's config that serve this version of the
// contract, and as others the kinds of those that serve another, which a host leaves out. It refuses
// a declaration that breaks a rule of the schema, and two of one device or on one port. It ignores a
// field it does not know.
func ParseDeclarations(data []byte) (ds []Declaration, others []string, err error) {
	var raw []json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, nil, fmt.Errorf("drivers: %w", err)
	}
	devices, ports := map[string]bool{}, map[uint32]bool{}
	for i, one := range raw {
		// The fields of another version may differ, so only these two are read before it is known.
		var head struct{ Kind, Contract string }
		if err := json.Unmarshal(one, &head); err != nil {
			return nil, nil, fmt.Errorf("drivers[%d]: %w", i, err)
		}
		if !versionForm.MatchString(head.Contract) {
			return nil, nil, fmt.Errorf("drivers[%d]: contract %q is not a version", i, head.Contract)
		}
		if head.Contract != ContractVersion {
			others = append(others, head.Kind)
			continue
		}
		var d Declaration
		if err := json.Unmarshal(one, &d); err != nil {
			return nil, nil, fmt.Errorf("drivers[%d]: %w", i, err)
		}
		if err := d.validate(); err != nil {
			return nil, nil, fmt.Errorf("drivers[%d]: %w", i, err)
		}
		if devices[d.Device()] {
			return nil, nil, fmt.Errorf("drivers[%d]: the device %q is declared twice", i, d.Device())
		}
		if ports[d.Port] {
			return nil, nil, fmt.Errorf("drivers[%d]: port %d is declared twice", i, d.Port)
		}
		devices[d.Device()], ports[d.Port] = true, true
		ds = append(ds, d)
	}
	return ds, others, nil
}

func (d Declaration) validate() error {
	switch {
	case !kindForm.MatchString(d.Kind):
		return fmt.Errorf("kind %q is not <device>/<version>", d.Kind)
	case d.Service == "":
		return errors.New("service is required")
	case d.Port < MinPort || d.Port > maxPort:
		return fmt.Errorf("port %d is not %d to %d", d.Port, MinPort, uint32(maxPort))
	case (d.Device() == deviceMonitor) != (d.SharedMemory != nil):
		return errors.New("sharedMemory is for a monitor, and required there")
	}
	if m := d.SharedMemory; m != nil {
		if m.Slots < MinSlots || m.Slots > MaxSlots {
			return fmt.Errorf("sharedMemory.slots %d is not %d to %d", m.Slots, MinSlots, MaxSlots)
		}
		if m.SlotBytes == 0 || m.SlotBytes > MaxSlotBytes || m.SlotBytes%slotAlign != 0 {
			return fmt.Errorf("sharedMemory.slotBytes %d is not a multiple of %d up to %d", m.SlotBytes, slotAlign, MaxSlotBytes)
		}
	}
	return validateSettings(d.Settings)
}

func validateSettings(data json.RawMessage) error {
	if len(data) == 0 {
		return nil
	}
	if len(data) > maxSettingsBytes {
		return fmt.Errorf("settings is over %d bytes", maxSettingsBytes)
	}
	var schema map[string]any
	if err := json.Unmarshal(data, &schema); err != nil || schema == nil {
		return errors.New("settings is not a JSON schema object")
	}
	return refersInside(schema)
}

// refersInside refuses a schema that refers to anything outside itself, or that names another dialect
// at any depth, either of which a validator could try to fetch.
func refersInside(v any) error {
	switch v := v.(type) {
	case map[string]any:
		for key, value := range v {
			ref, isText := value.(string)
			if isText && (key == "$ref" || key == "$dynamicRef") && !strings.HasPrefix(ref, "#") {
				return fmt.Errorf("settings refers to %q, outside itself", ref)
			}
			if isText && key == "$schema" && ref != schemaDialect {
				return fmt.Errorf("settings names %q, which is not %s", ref, schemaDialect)
			}
			if err := refersInside(value); err != nil {
				return err
			}
		}
	case []any:
		for _, value := range v {
			if err := refersInside(value); err != nil {
				return err
			}
		}
	}
	return nil
}
