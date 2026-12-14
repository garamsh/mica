package hostapi

import "time"

// CreateRequest is the body of POST /v1/microvms.
type CreateRequest struct {
	Name string `json:"name"`
	// Image is repository@sha256:<64 hex digits>, which hostd has mvmd pull, or the bare digest of
	// an image mvmd already has.
	Image         string            `json:"image,omitempty"`
	CPU           uint32            `json:"cpu"`
	Memory        uint64            `json:"memory"`
	RootDiskBytes uint64            `json:"rootDiskBytes,omitempty"`
	Disks         []DiskSpec        `json:"disks,omitempty"`
	NetworkPolicy Policy            `json:"networkPolicy"`
	Env           map[string]string `json:"env,omitempty"`
	// Command replaces the image's entrypoint and Args its command; User, in the OCI form, and
	// WorkingDir replace the image's; Files are placed before the entrypoint runs. The image form's.
	Command    []string `json:"command,omitempty"`
	Args       []string `json:"args,omitempty"`
	User       string   `json:"user,omitempty"`
	WorkingDir string   `json:"workingDir,omitempty"`
	Files      []File   `json:"files,omitempty"`
	// RestartOnBoot makes mvmd start the microVM again after the host reboots, when it ran and was
	// not stopped. Absent, it is true for the OS form and false for the image form.
	RestartOnBoot *bool `json:"restartOnBoot,omitempty"`
	// Fenced gives the microVM a fence of its own. It is created and not started: the caller
	// renews the fence (POST /v1/microvms/{name}/fence), then starts it.
	Fenced bool `json:"fenced,omitempty"`
	// NoStart makes the microVM and leaves it created, not started, as a fenced one is: the caller
	// starts it (POST /v1/microvms/{name}/start). A repeat of the create leaves it as it is.
	NoStart bool `json:"noStart,omitempty"`
	// Network is the name of a declared network (PUT /v1/networks/{name}) the microVM is created on:
	// its address, which mvmd gives it. Absent,
	// the microVM is on no network and the host forwards nothing for it.
	Network string `json:"network,omitempty"`
	// Gateway is what the host's egress gateway is given for an image-form microVM on no network, a
	// Machine; it is refused with a network or the OS form.
	Gateway *Gateway `json:"gateway,omitempty"`
	// EgressLimits are what a microVM on no network, a Machine, is held to (ADR 0105): a field absent
	// or zero takes the host's own, and one above the host's most is held to that. It is refused with
	// a network.
	EgressLimits *EgressLimits `json:"egressLimits,omitempty"`
	// Owner is whom a microVM on no network, a Machine, belongs to, which the host names in its record
	// of each of the Machine's connections and of a stop it makes (ADR 0107). It is refused with a
	// network.
	Owner *Owner `json:"owner,omitempty"`
	// HostDirectory is the one directory of the host the microVM shares, read and written by its
	// guest at MountPath (ADR 0110). Only a host in single-host mode takes one, and only an image-form
	// microVM may have it; elsewhere it is 422 on hostDirectory.
	HostDirectory *HostDirectory `json:"hostDirectory,omitempty"`

	// The OS form, in place of Image, RootDiskBytes, Disks, Env and Command: a microVM that boots
	// BootSet, with Cmdline added to the kernel's command line, a data disk of DataDisk bytes, a
	// NoCloud seed whose user-data is Seed.
	BootSet  string `json:"bootSet,omitempty"`
	Cmdline  string `json:"cmdline,omitempty"`
	Seed     []byte `json:"seed,omitempty"`
	DataDisk uint64 `json:"dataDisk,omitempty"`
	// Address is the IPv4 address the OS-form microVM is to have, inside the host's Machine prefix
	// (`mvmd.machinePrefixes` of GET /v1/host). Absent, mvmd chooses. An address outside the prefix or
	// that is not a host address is 422 on address; one another microVM, the gateway or a resolver
	// holds is 409.
	Address string `json:"address,omitempty"`
}

// MicroVM is a microVM as the host API shows it.
type MicroVM struct {
	Name string `json:"name"`
	// MachineID is mvmd's identifier of the Machine, which is the name.
	MachineID string `json:"machineId"`
	State     string `json:"state"`
	// Failure is the reason of the last failure mvmd recorded. After a lapse of the microVM's own
	// fence it begins "the Machine's own fence lapsed".
	Failure       string     `json:"failure,omitempty"`
	Addresses     []string   `json:"addresses"`
	ImageDigest   string     `json:"imageDigest"`
	CPU           uint32     `json:"cpu"`
	Memory        uint64     `json:"memory"`
	RootDiskBytes uint64     `json:"rootDiskBytes"`
	Disks         []DiskSpec `json:"disks"`
	NetworkPolicy Policy     `json:"networkPolicy"`
	// BootSet and Cmdline are an OS-form microVM's.
	BootSet string `json:"bootSet,omitempty"`
	Cmdline string `json:"cmdline,omitempty"`
	// Network is the network the microVM is attached to, as the host keeps it. It is absent for a
	// microVM on no network.
	Network string `json:"network,omitempty"`
	// RestartOnBoot is whether mvmd starts the microVM again after the host reboots.
	RestartOnBoot bool `json:"restartOnBoot"`
	// Fenced is whether the microVM has a fence of its own; FenceLapsedAt is when it last lapsed
	// and ended the microVM, and is absent until it has.
	Fenced        bool      `json:"fenced"`
	FenceLapsedAt time.Time `json:"fenceLapsedAt,omitzero"`
	// HostStop is the stop the host made of the microVM on its own, while it is not running; absent
	// otherwise. A start, a create or a delete of the microVM ends it.
	HostStop *HostStop `json:"hostStop,omitempty"`
	// HostDirectory is the directory the microVM shares, Path as mvmd resolved it.
	HostDirectory *HostDirectory `json:"hostDirectory,omitempty"`
}

// HostDirectory is a directory of the host a microVM's guest mounts (ADR 0110): its absolute path
// on the host, which must lie below the root the host's mvmd allows, and where the guest mounts it.
type HostDirectory struct {
	Path      string `json:"path"`
	MountPath string `json:"mountPath"`
}

// Owner is the caller a Machine belongs to and the caller's name for it.
type Owner struct {
	Caller  string `json:"caller,omitempty"`
	Machine string `json:"machine,omitempty"`
}

// HostStop is a stop a host made of a microVM on its own: Reason is a code, Detail says why in words,
// and At is when.
type HostStop struct {
	Reason string    `json:"reason"`
	Detail string    `json:"detail"`
	At     time.Time `json:"at"`
}

// StopEgressLimit is the Reason of a stop for a Machine's egress tries: the host's most of its packets
// to a mail port, or of its new connections past its number, in the host's window (ADR 0107).
const StopEgressLimit = "egress-limit"

// EgressLimits are the limits of a Machine's egress (ADR 0105): the rate its packets leave the host
// at, in Mbit/s, and the connections it holds open at once, through the egress gateway or not. Zero
// is no value.
type EgressLimits struct {
	BandwidthMbps uint32 `json:"bandwidthMbps,omitempty"`
	Connections   uint32 `json:"connections,omitempty"`
}
