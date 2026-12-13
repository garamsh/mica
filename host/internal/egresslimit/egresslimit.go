// Package egresslimit records each Machine's finished outbound connections on the host's journal
// and stops a Machine that keeps trying what its egress limits drop (ADR 0107).
package egresslimit

import (
	"net/netip"
	"time"
)

// ReasonEgressLimit is the reason of a stop for a Machine's egress tries.
const ReasonEgressLimit = "egress-limit"

// Owner is whom a Machine belongs to, as its create named it: the caller and the caller's name for
// the Machine. Either may be empty for a microVM created without one.
type Owner struct {
	Caller  string `json:"caller,omitempty"`
	Machine string `json:"machine,omitempty"`
}

// Machine is a microVM of the host on no network: its address, its name and its owner.
type Machine struct {
	Address netip.Addr
	MicroVM string
	Owner   Owner
}

// Stop is a stop the host made of a microVM on its own: why, in a code and in words, and when.
type Stop struct {
	Reason string    `json:"reason"`
	Detail string    `json:"detail"`
	At     time.Time `json:"at"`
}
