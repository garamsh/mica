package plugin

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	libplugin "github.com/garamsh/mica/lib/plugin"
)

// Drivers answers the devices m declares, customizations.mica.drivers of devcontainer-feature.json, as
// the config blob holds them, or nil when it declares none. It refuses a list a host would refuse, one
// for a version of the Driver contract this program cannot check, and a driver whose program is not
// among the plugin's services.
func Drivers(m Metadata, services []string) (json.RawMessage, error) {
	raw := m.Customizations.Mica.Drivers
	if len(raw) == 0 {
		return nil, nil
	}
	declared, others, err := driverv1alpha1.ParseDeclarations(raw)
	if err != nil {
		return nil, fmt.Errorf("feature %s: customizations.mica.%w", m.ID, err)
	}
	if len(others) > 0 {
		return nil, fmt.Errorf("feature %s declares %s for a version of the Driver contract other than %s, which this mica knows", m.ID, strings.Join(others, ", "), driverv1alpha1.ContractVersion)
	}
	if len(declared) == 0 {
		return nil, nil
	}
	named := libplugin.NameServices(services)
	for _, d := range declared {
		if !slices.ContainsFunc(named, func(s libplugin.Service) bool { return s.Name == d.Service }) {
			return nil, fmt.Errorf("feature %s: the driver of %s is the service %q, which no --service of the plugin is", m.ID, d.Kind, d.Service)
		}
	}
	return raw, nil
}
