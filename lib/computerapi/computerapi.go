// Package computerapi is what the Computer contract, version v1alpha1, names outside its messages:
// the paths below a computer's URL and what the policy is asked. The messages are the packages
// below it, and docs/architecture/computer.md states the rules.
package computerapi

// The paths of the contract below the computer's URL.
const (
	PathDescribe = "describe"
	PathControl  = "session/v1alpha1/control"
	PathMedia    = "session/v1alpha1/media"
)

// SessionProtocol is the WebSocket subprotocol of a session's connections, and the protocol their
// upgrade names on a Unix socket.
const SessionProtocol = "mica.session.v1alpha1"

// The names of the capabilities this version defines messages for.
const (
	CapabilityProcess    = "process/v1alpha1"
	CapabilityMonitor    = "monitor/v1alpha1"
	CapabilityPointer    = "pointer/v1alpha1"
	CapabilityKeyboard   = "keyboard/v1alpha1"
	CapabilitySpeaker    = "speaker/v1alpha1"
	CapabilityMicrophone = "microphone/v1alpha1"
	CapabilityElements   = "elements/v1alpha1"
)

// Action is the name of an AuthZEN action the computer asks the policy for.
type Action string

// The actions of the contract. ActionRoleAssume is asked on a resource of the type
// ResourceTypeRole, and the others on the Sandbox.
const (
	ActionDescribe      Action = "sandbox.describe"
	ActionRoleAssume    Action = "sandbox.role.assume"
	ActionDeviceWatch   Action = "sandbox.device.watch"
	ActionDeviceControl Action = "sandbox.device.control"
	ActionProcess       Action = "sandbox.process"
	ActionHalt          Action = "sandbox.halt"
	ActionResume        Action = "sandbox.resume"
)

// ResourceTypeRole is the AuthZEN resource type of a role on one Sandbox.
const ResourceTypeRole = "sandbox-role"

// The properties an AuthZEN request carries: PropertyDevice on an action on a device, its name
// without the version, and PropertyRole on a role.
const (
	PropertyDevice = "device"
	PropertyRole   = "role"
)

// ProblemHalted is the last part of the type URI of the problem a base call is refused with while
// the computer is halted.
const ProblemHalted = "halted"
