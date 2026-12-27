package plugin

import (
	"fmt"
	"maps"
	"slices"

	libplugin "github.com/garamsh/mica/lib/plugin"
)

// Restart answers the restart policies m gives its plugin's services, customizations.mica.restart of
// devcontainer-feature.json, as the config blob holds them. It refuses a name none of services has, and
// a policy that is not known.
func Restart(m Metadata, services []string) (map[string]libplugin.RestartPolicy, error) {
	given := m.Customizations.Mica.Restart
	named := libplugin.NameServices(services)
	for _, name := range slices.Sorted(maps.Keys(given)) {
		if !slices.ContainsFunc(named, func(s libplugin.Service) bool { return s.Name == name }) {
			return nil, fmt.Errorf("feature %s: customizations.mica.restart names the service %q, which no --service of the plugin is", m.ID, name)
		}
		if !given[name].Known() {
			return nil, fmt.Errorf("feature %s: customizations.mica.restart gives the service %q the policy %q, which is not no, on-failure or always", m.ID, name, given[name])
		}
	}
	return given, nil
}
