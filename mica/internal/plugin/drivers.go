package plugin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	libplugin "github.com/garamsh/mica/lib/plugin"
)

// Drivers answers the devices m declares, customizations.mica.drivers of devcontainer-feature.json, for
// the config blob, or nil when it declares none. A host passes over what it does not know, so that a
// plugin may be newer than the host. Here that is a mistake: Drivers refuses a field, a device or a
// version of the Driver contract this program does not know, beside all that a host refuses, and a
// driver whose program is not a service of the plugin or is another driver's too.
func Drivers(m Metadata, services []string) (json.RawMessage, error) {
	raw := m.Customizations.Mica.Drivers
	if len(raw) == 0 {
		return nil, nil
	}
	declared, unknown, err := driverv1alpha1.ParseDeclarations(raw)
	if err != nil {
		return nil, fmt.Errorf("feature %s: customizations.mica.%w", m.ID, err)
	}
	for _, u := range unknown {
		if u.Contract != driverv1alpha1.ContractVersion {
			return nil, fmt.Errorf("feature %s declares %s for the version %s of the Driver contract, and this mica knows %s", m.ID, u.Kind, u.Contract, driverv1alpha1.ContractVersion)
		}
		return nil, fmt.Errorf("feature %s declares %s, which is no device this mica knows: %s", m.ID, u.Kind, strings.Join(driverv1alpha1.Kinds(), ", "))
	}
	if len(declared) == 0 {
		return nil, nil
	}
	strict := json.NewDecoder(bytes.NewReader(raw))
	strict.DisallowUnknownFields()
	if err := strict.Decode(&[]declaration{}); err != nil {
		return nil, fmt.Errorf("feature %s: customizations.mica.drivers: %w", m.ID, err)
	}
	named, of := libplugin.NameServices(services), map[string]string{}
	for _, d := range declared {
		if !slices.ContainsFunc(named, func(s libplugin.Service) bool { return s.Name == d.Service }) {
			return nil, fmt.Errorf("feature %s: the driver of %s is the service %q, which no --service of the plugin is", m.ID, d.Kind, d.Service)
		}
		if other := of[d.Service]; other != "" {
			return nil, fmt.Errorf("feature %s: the drivers of %s and %s are the one service %q, and each device has a program of its own", m.ID, other, d.Kind, d.Service)
		}
		of[d.Service] = d.Kind
	}
	return json.Marshal(declared)
}

// declaration names the fields of a declaration, whose values ParseDeclarations checks.
type declaration struct {
	Kind         any `json:"kind"`
	Contract     any `json:"contract"`
	Service      any `json:"service"`
	Port         any `json:"port"`
	Settings     any `json:"settings"`
	SharedMemory struct {
		Slots     any `json:"slots"`
		SlotBytes any `json:"slotBytes"`
	} `json:"sharedMemory"`
}
