package node

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	"github.com/garamsh/mica/lib/plugin"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// The Guest Agent features a device needs: that of its driver's program, and for a monitor that of the
// shared memory.
const (
	featureDrivers      = "drivers/v1"
	featureSharedMemory = "shared-memory/v1"
)

// maxDetail is how much of what a guest may have written goes into a plugin's status.
const maxDetail = 256

// deviceOn is a device that the list turns on: its declaration, and the settings of the list, a JSON
// object.
type deviceOn struct {
	driverv1alpha1.Declaration
	settings string
}

func (d deviceOn) equal(o deviceOn) bool {
	return d.Kind == o.Kind && d.Port == o.Port && d.settings == o.settings && string(d.Settings) == string(o.Settings) &&
		(d.SharedMemory == nil) == (o.SharedMemory == nil) && (d.SharedMemory == nil || *d.SharedMemory == *o.SharedMemory)
}

// memoryBytes is the shared memory the device's slots take.
func (d deviceOn) memoryBytes() uint64 {
	if d.SharedMemory == nil {
		return 0
	}
	return uint64(d.SharedMemory.Slots) * d.SharedMemory.SlotBytes
}

// deviceNotes is what a plugin's status says of its devices beside those that are on.
type deviceNotes struct {
	// refused are those the list turns on and the node does not, restart those that a restart of the
	// VM lets it turn on, and left those the plugin declares and the node does not know.
	refused, restart, left []string
}

// chooseDevices sets the devices that are turned on for each plugin of apply and answers its notes. A
// computer has one driver of a device, and one on a port: the earlier plugin of the list keeps it, so
// that adding a plugin at the end turns nothing off (DC-1).
func (p *Plugins) chooseDevices(m *v1alpha2.Machine, apply []readyPlugin) []deviceNotes {
	notes := make([]deviceNotes, len(apply))
	devices, ports := map[string]string{}, map[uint32]string{}
	for i := range apply {
		r, n := &apply[i], &notes[i]
		r.on = nil
		refuse := func(kind, format string, args ...any) {
			n.refused = append(n.refused, fmt.Sprintf("%q is not turned on: ", cut(kind))+fmt.Sprintf(format, args...))
		}
		declared, unknown, err := declarations(r.pulled.config)
		if err != nil {
			n.left = append(n.left, fmt.Sprintf("none of its devices can be turned on: %s", cut(err.Error())))
		}
		if more := len(unknown) - maxDevices; more > 0 {
			unknown = unknown[:maxDevices]
			n.left = append(n.left, fmt.Sprintf("%d more devices are left out", more))
		}
		for _, u := range unknown {
			n.left = append(n.left, fmt.Sprintf("%q of the contract %q is left out, which this node does not know", cut(u.Kind), cut(u.Contract)))
		}
		for _, kind := range slices.Sorted(maps.Keys(r.want.Devices)) {
			at := slices.IndexFunc(declared, func(d driverv1alpha1.Declaration) bool { return d.Kind == kind })
			if at < 0 {
				refuse(kind, "the plugin declares no such device that this node knows")
				continue
			}
			d := deviceOn{Declaration: declared[at], settings: r.want.Devices[kind]}
			features := m.GetGuestAgent().GetFeatures()
			switch other, taken := devices[d.Device()], ports[d.Port]; {
			case p.computers == nil:
				refuse(kind, "this node turns on no devices")
			case d.memoryBytes() > p.computers.opts.MemoryBytes:
				refuse(kind, "its shared memory is %d bytes, above the %d this node allows", d.memoryBytes(), p.computers.opts.MemoryBytes)
			case other != "":
				refuse(kind, "the plugins %s and %s both have a driver of the %s", other, r.want.Name, d.Device())
			case taken != "":
				refuse(kind, "the plugins %s and %s both have a driver on the port %d", taken, r.want.Name, d.Port)
			case !slices.Contains(features, featureDrivers) || d.SharedMemory != nil && !slices.Contains(features, featureSharedMemory):
				n.restart = append(n.restart, fmt.Sprintf("%q needs a newer Guest Agent, which a restart boots", kind))
			default:
				devices[d.Device()], ports[d.Port] = r.want.Name, r.want.Name
				r.on = append(r.on, d)
			}
		}
	}
	return notes
}

// declarations answers the devices a plugin declares.
func declarations(c plugin.Config) ([]driverv1alpha1.Declaration, []driverv1alpha1.Unknown, error) {
	if len(c.Drivers) == 0 {
		return nil, nil, nil
	}
	return driverv1alpha1.ParseDeclarations(c.Drivers)
}

// driverServices names the services that are a driver's program. It reads a list that is refused and a
// declaration this node does not know too, whose programs do not run either.
func driverServices(c plugin.Config) map[string]bool {
	var all []struct {
		Service string `json:"service"`
	}
	if len(c.Drivers) == 0 || json.Unmarshal(c.Drivers, &all) != nil {
		return nil
	}
	of := map[string]bool{}
	for _, d := range all {
		of[d.Service] = true
	}
	return of
}

// deviceState answers the state of a plugin that is merged, by how its devices are, and what to say of
// them.
func (p *Plugins) deviceState(h heldVM, r readyPlugin, n deviceNotes) (PluginState, string, string) {
	state, reason := PluginApplied, ReasonPluginApplied
	var all []string
	starting := func() {
		if state == PluginApplied {
			reason = ReasonDeviceStarting
		}
	}
	if len(r.on) > 0 {
		states := p.computers.states(h.key)
		for _, d := range r.on {
			switch s := states[d.Kind]; {
			case s.Up:
				all = append(all, d.Kind+" is up")
			case s.GivenUp:
				state, reason = PluginFailed, ReasonDeviceFailed
				all = append(all, fmt.Sprintf("%s was given up until the VM wakes: %q", d.Kind, cut(s.Detail)))
			case s.Detail != "":
				starting()
				all = append(all, fmt.Sprintf("%s is down and is started again: %q", d.Kind, cut(s.Detail)))
			default:
				starting()
				all = append(all, d.Kind+" is starting")
			}
		}
	}
	if len(n.restart) > 0 {
		state, reason = PluginRestartRequired, ReasonAgentLacksDrivers
	}
	if len(n.refused) > 0 {
		state, reason = PluginFailed, ReasonDeviceRefused
	}
	return state, reason, strings.Join(slices.Concat(n.refused, n.restart, all, n.left), "; ")
}

func cut(s string) string { return strings.ToValidUTF8(s[:min(len(s), maxDetail)], "") }
