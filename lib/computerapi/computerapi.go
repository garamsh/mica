// Package computerapi is what the Computer contract, version v1alpha1, names outside its messages:
// the paths below a computer's URL and what the policy is asked. The messages are the packages
// below it, and docs/architecture/computer.md states the rules.
package computerapi

// The paths of the contract below the computer's URL.
const (
	PathDescribe = "describe/v1alpha1"
	PathControl  = "session/v1alpha1/control"
	PathMedia    = "session/v1alpha1/media"
)

// QueryRole is the query parameter of PathControl that names the session's role at its upgrade, as
// RolePerson or RoleAgent. The two are also the last part of a role's resource id.
const (
	QueryRole  = "role"
	RolePerson = "person"
	RoleAgent  = "agent"
)

// SessionProtocol is the WebSocket subprotocol of a session's connections, and the protocol their
// upgrade names on a Unix socket.
const SessionProtocol = "mica.session.v1alpha1"

// The names of the capabilities. The base ones are the node API's calls, and the others are what this
// version defines messages for.
const (
	CapabilityExec     = "exec/v1"
	CapabilityTerminal = "terminal/v1"
	CapabilityFiles    = "files/v1"
	CapabilityPorts    = "ports/v1"
	CapabilitySleep    = "sleep/v1"

	CapabilitySession    = "session/v1alpha1"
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

// The last parts of the type URIs of the problems this contract adds to the node API's:
// ProblemHalted refuses a base call while the computer is halted, ProblemLimit an upgrade past the
// sessions the computer allows, and ProblemOrigin one from a browser's page the operator did not list.
const (
	ProblemHalted = "halted"
	ProblemLimit  = "limit"
	ProblemOrigin = "origin"
)
