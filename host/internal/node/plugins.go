package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/garamsh/mica/lib/trust"
)

// AnnotationPluginsStatus is the Sandbox annotation in which the node agent
// writes the state of each plugin the Sandbox lists (ADR 0122 item 10).
const AnnotationPluginsStatus = "sandbox.garam.sh/plugins-status"

// ConditionPlugins is the Sandbox condition that is true when every plugin
// the Sandbox wants is applied and the devices it turns on are up in the VM
// that runs now, its reason the first that is not. AnnotationNodeEndpoint is
// there once it is true.
const ConditionPlugins = "sandbox.garam.sh/Plugins"

// maxPlugins is how many plugins a list may name, the most the Guest Agent
// merges.
const maxPlugins = 32

// maxDevices is how many devices a list may turn on, more than a computer has.
const maxDevices = 16

// maxMessage bounds what is said of a plugin, which holds what others wrote: the
// statuses of a list fit an annotation.
const maxMessage = 2048

// PluginState is a plugin's state in AnnotationPluginsStatus.
type PluginState string

// The states of ADR 0122 item 10.
const (
	PluginPulling         PluginState = "Pulling"
	PluginApplied         PluginState = "Applied"
	PluginDisabled        PluginState = "Disabled"
	PluginRestartRequired PluginState = "RestartRequired"
	PluginFailed          PluginState = "Failed"
)

// The reasons a plugin's status and ConditionPlugins are given.
const (
	ReasonPluginsApplied = "PluginsApplied"
	// ReasonPluginsInvalid is a list that is not ADR 0122 item 9's form, so
	// no plugin of it is acted on.
	ReasonPluginsInvalid = "PluginsInvalid"
	ReasonPluginPulling  = "Pulling"
	ReasonPluginDisabled = "Disabled"
	// ReasonPluginNotPinned is a ref that carries no sha256 digest, which
	// the node agent does not resolve: a tag could move between two nodes.
	ReasonPluginNotPinned  = "NotPinned"
	ReasonPluginPullFailed = "PullFailed"
	// ReasonPluginNotAPlugin is an artifact that is not ADR 0122 item 1's.
	ReasonPluginNotAPlugin = "NotAPlugin"
	// ReasonPluginUntrusted is a plugin the TrustPolicy refuses.
	ReasonPluginUntrusted = "Untrusted"
	// ReasonTrustPolicyUnreadable is a TrustPolicy the node agent could not
	// read, or one that requires a signature and whose signers cannot be
	// read, so no plugin is taken.
	ReasonTrustPolicyUnreadable = "TrustPolicyUnreadable"
	// ReasonPluginApplied is a plugin the VM's guest merged.
	ReasonPluginApplied = "Applied"
	// ReasonDeviceStarting is a plugin the VM's guest merged, a device of
	// which is on and not up yet, or not up again.
	ReasonDeviceStarting = "DeviceStarting"
	// ReasonWaitingForVM is a plugin the node holds for a VM that does not
	// run, such as one that sleeps.
	ReasonWaitingForVM = "WaitingForVM"
	// ReasonAgentLacksPlugins is a VM whose Guest Agent does not state
	// plugins/v1, which a restart boots (ADR 0122 item 16).
	ReasonAgentLacksPlugins = "AgentLacksPlugins"
	// ReasonNeedsHardware is a plugin that needs hardware the VM was not
	// started with (ADR 0122 item 6).
	ReasonNeedsHardware = "NeedsHardware"
	// ReasonHardwareUnsupported is a plugin whose hardware the node's runtime
	// refused at the VM's restart.
	ReasonHardwareUnsupported = "HardwareUnsupported"
	// ReasonNeedsMemory is a plugin that needs more memory than the Pod gives
	// the VM.
	ReasonNeedsMemory = "NeedsMemory"
	// ReasonAttachFailed is a layer the runtime would not attach, the slot
	// limit's refusal among them.
	ReasonAttachFailed = "AttachFailed"
	// ReasonBaseMismatch is a plugin the guest refused for its base.
	ReasonBaseMismatch = "BaseMismatch"
	// ReasonApplyFailed is a list the runtime would not apply.
	ReasonApplyFailed = "ApplyFailed"
	// ReasonDeviceRefused is a merged plugin with a device the list turns on
	// and the node does not.
	ReasonDeviceRefused = "DeviceRefused"
	// ReasonDeviceFailed is a merged plugin with a device whose driver ended
	// again and again.
	ReasonDeviceFailed = "DeviceFailed"
	// ReasonAgentLacksDrivers is a merged plugin with a device that needs a
	// Guest Agent a restart boots.
	ReasonAgentLacksDrivers = "AgentLacksDrivers"
)

// pluginName is a plugin's name as the Guest Agent takes it.
var pluginName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,63}$`)

// wantedPlugin is one entry of a plugin list (ADR 0122 item 9). Options are
// the caller's record of what the plugin was built with; the node agent does
// not read them.
type wantedPlugin struct {
	Name    string
	Ref     string
	Enabled bool
	// Repository and Digest are Ref's repository, registry included, and
	// manifest digest; Digest is zero when Ref carries no sha256 digest.
	Repository string
	Digest     trust.Digest
	Pinned     bool
	// Container is the Kubernetes name of the container the plugin is
	// merged into; empty is the main container.
	Container string
	// Devices are the devices of the plugin that are turned on, by their
	// kind, each with its settings, a JSON object.
	Devices map[string]string
}

// pluginEntry is a list entry as JSON. An entry without "enabled" is
// enabled: listing a plugin is wanting it.
type pluginEntry struct {
	Name    string          `json:"name"`
	Ref     string          `json:"ref"`
	Options json.RawMessage `json:"options,omitempty"`
	Enabled *bool           `json:"enabled,omitempty"`
	// Container is the Pod's container whose root the plugin is merged
	// into; empty is the Pod's main container.
	Container string `json:"container,omitempty"`
	// Devices turns on devices the plugin declares, each with its settings.
	Devices map[string]json.RawMessage `json:"devices,omitempty"`
}

// CheckPlugins answers why value is no plugin list, nil when it is one.
func CheckPlugins(value string) error {
	_, err := parsePlugins(value)
	return err
}

// parsePlugins reads a plugin list: a JSON array of at most maxPlugins
// entries, each with a name the Guest Agent takes, given once, and a ref. A
// ref without a sha256 digest is kept, unpinned, so that its plugin alone is
// reported.
func parsePlugins(value string) ([]wantedPlugin, error) {
	var entries []pluginEntry
	dec := json.NewDecoder(strings.NewReader(value))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&entries); err != nil {
		return nil, fmt.Errorf("not a JSON array of {name, ref, options, enabled, container, devices}: %w", err)
	}
	if dec.More() {
		return nil, errors.New("more than one JSON value")
	}
	if len(entries) > maxPlugins {
		return nil, fmt.Errorf("%d plugins, over %d", len(entries), maxPlugins)
	}
	seen, devices := map[string]bool{}, 0
	out := make([]wantedPlugin, 0, len(entries))
	for i, e := range entries {
		if !pluginName.MatchString(e.Name) {
			return nil, fmt.Errorf("entry %d: the name %q is not 1 to 63 letters, digits, '_', '.' and '-'", i, e.Name)
		}
		if seen[e.Name] {
			return nil, fmt.Errorf("entry %d: the name %q is given twice", i, e.Name)
		}
		seen[e.Name] = true
		if e.Ref == "" {
			return nil, fmt.Errorf("entry %d (%s): no ref", i, e.Name)
		}
		p := wantedPlugin{Name: e.Name, Ref: e.Ref, Enabled: e.Enabled == nil || *e.Enabled, Container: e.Container}
		p.Repository, p.Digest, p.Pinned = splitRef(e.Ref)
		if devices += len(e.Devices); devices > maxDevices {
			return nil, fmt.Errorf("the list turns on more than %d devices", maxDevices)
		}
		for kind, settings := range e.Devices {
			var object map[string]json.RawMessage
			if err := json.Unmarshal(settings, &object); err != nil || object == nil {
				return nil, fmt.Errorf("entry %d (%s): the settings of the device %q are not a JSON object", i, e.Name, kind)
			}
			if p.Devices == nil {
				p.Devices = map[string]string{}
			}
			p.Devices[kind] = string(settings)
		}
		out = append(out, p)
	}
	return out, nil
}

// splitRef answers a reference's repository, a tag dropped, and its sha256
// digest, and false when it carries none.
func splitRef(ref string) (string, trust.Digest, bool) {
	at := strings.LastIndex(ref, "@")
	if at <= 0 {
		return "", trust.Digest{}, false
	}
	d, err := trust.ParseDigest(ref[at+1:])
	if err != nil {
		return "", trust.Digest{}, false
	}
	repo := ref[:at]
	if colon := strings.LastIndex(repo, ":"); colon > strings.LastIndex(repo, "/") {
		repo = repo[:colon]
	}
	if repo == "" || strings.ContainsAny(repo, " \t\n@") {
		return "", trust.Digest{}, false
	}
	return repo, d, true
}

// pluginStatus is one entry of AnnotationPluginsStatus.
type pluginStatus struct {
	Name    string      `json:"name"`
	Digest  string      `json:"digest,omitempty"`
	State   PluginState `json:"state"`
	Reason  string      `json:"reason"`
	Message string      `json:"message,omitempty"`
	Since   metav1.Time `json:"since"`
}

// message cuts what is said of a plugin or a list to maxMessage bytes.
func message(s string) string {
	if len(s) <= maxMessage {
		return s
	}
	return strings.ToValidUTF8(s[:maxMessage], "") + "..."
}

// sameAs reports whether s states what o does, whatever their since.
func (s pluginStatus) sameAs(o pluginStatus) bool {
	return s.Name == o.Name && s.Digest == o.Digest && s.State == o.State && s.Reason == o.Reason && s.Message == o.Message
}

// keepSince gives each entry of statuses the since of the entry of the same
// name in previous, an AnnotationPluginsStatus value, when it states the same
// thing, so since is when the state was entered. A previous value that is not
// such a list keeps nothing.
func keepSince(statuses []pluginStatus, previous string) {
	var old []pluginStatus
	if json.Unmarshal([]byte(previous), &old) != nil {
		return
	}
	byName := map[string]pluginStatus{}
	for _, o := range old {
		byName[o.Name] = o
	}
	for i, s := range statuses {
		if o, ok := byName[s.Name]; ok && s.sameAs(o) {
			statuses[i].Since = o.Since
		}
	}
}

// pluginsCondition answers ConditionPlugins for statuses: true when every
// plugin not disabled is applied with its devices up, otherwise false with the
// first that is not, unknown while that one is pulled or a device of it starts.
func pluginsCondition(statuses []pluginStatus, now time.Time) metav1.Condition {
	c := metav1.Condition{Type: ConditionPlugins, LastTransitionTime: metav1.NewTime(now)}
	applied := 0
	for _, s := range statuses {
		switch {
		case s.State == PluginApplied && s.Reason != ReasonDeviceStarting:
			applied++
			continue
		case s.State == PluginDisabled:
			continue
		case s.State == PluginPulling, s.State == PluginApplied:
			c.Status = metav1.ConditionUnknown
		default:
			c.Status = metav1.ConditionFalse
		}
		c.Reason, c.Message = s.Reason, s.Name+": "+s.Message
		return c
	}
	c.Status, c.Reason, c.Message = metav1.ConditionTrue, ReasonPluginsApplied, fmt.Sprintf("%d plugins applied", applied)
	return c
}
