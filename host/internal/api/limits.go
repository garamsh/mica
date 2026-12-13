package api

import (
	"context"
	"encoding/json"
	"maps"

	"github.com/garamsh/mvmd/host/internal/egresslimit"
	"github.com/garamsh/mvmd/host/internal/mvmd"
	"github.com/garamsh/mvmd/host/internal/network"
	"github.com/garamsh/mvmd/lib/hostapi"
)

// LimitsAnnotation is the mvmd annotation a Machine's egress limits are kept in (ADR 0105), so that
// they live as long as its microVM, are carried by a microVM restored from its snapshot, and are
// read again by a hostd that restarted.
const LimitsAnnotation = "mvm-hostd/egress-limits"

// limitsAnnotations are the annotations a create sets for the limits it asks for: none when it asks
// for none.
func limitsAnnotations(l *hostapi.EgressLimits) map[string]string {
	if l == nil || *l == (hostapi.EgressLimits{}) {
		return nil
	}
	raw, _ := json.Marshal(network.Limits{BandwidthMbps: l.BandwidthMbps, Connections: l.Connections})
	return map[string]string{LimitsAnnotation: string(raw)}
}

// MachineLimits are the egress limits m's create asked for. A microVM with no annotation, or one that
// does not parse, as one created outside hostd may have, asked for none and takes the host's.
func MachineLimits(m mvmd.Machine) network.Limits {
	var l network.Limits
	if raw, ok := m.Annotations[LimitsAnnotation]; ok && json.Unmarshal([]byte(raw), &l) != nil {
		return network.Limits{}
	}
	return l
}

// OwnerAnnotation is the mvmd annotation a Machine's owner is kept in (ADR 0107), which the host names
// in its record of the Machine's connections and of a stop it makes.
const OwnerAnnotation = "mvm-hostd/owner"

// createAnnotations are the annotations a create sets: its limits' and its owner's, each only when it
// names any.
func createAnnotations(r hostapi.CreateRequest) map[string]string {
	out := limitsAnnotations(r.EgressLimits)
	if o := r.Owner; o != nil && *o != (hostapi.Owner{}) {
		raw, _ := json.Marshal(egresslimit.Owner{Caller: o.Caller, Machine: o.Machine})
		if out == nil {
			out = map[string]string{}
		}
		out[OwnerAnnotation] = string(raw)
	}
	return out
}

// MachineOwner is the owner m's create named; none for a microVM with no annotation or one that does
// not parse.
func MachineOwner(m mvmd.Machine) egresslimit.Owner {
	var o egresslimit.Owner
	if raw, ok := m.Annotations[OwnerAnnotation]; ok && json.Unmarshal([]byte(raw), &o) != nil {
		return egresslimit.Owner{}
	}
	return o
}

// sameAnnotations reports whether mvmd holds for a microVM the annotations a create would set.
func sameAnnotations(have, want map[string]string) bool { return maps.Equal(have, want) }

// checkHostDirectory returns the field a request's host directory makes wrong: only a host in
// single-host mode whose mvmd allows one takes it, and only an image-form microVM has one (ADR 0110).
func (s *Server) checkHostDirectory(ctx context.Context, r hostapi.CreateRequest) []string {
	if r.HostDirectory == nil {
		return nil
	}
	if !s.deps.SingleHost || isOSForm(r) {
		return []string{"hostDirectory"}
	}
	if info, err := s.deps.Runtime.Info(ctx); err != nil || !info.HostDirectory {
		return []string{"hostDirectory"}
	}
	return nil
}

// checkLimits returns the fields a request's egress limits and owner make wrong: they are a Machine's,
// so a microVM put on a network takes neither.
func checkLimits(r hostapi.CreateRequest) []string {
	var bad []string
	if r.EgressLimits != nil && r.Network != "" {
		bad = append(bad, "egressLimits")
	}
	if r.Owner != nil && r.Network != "" {
		bad = append(bad, "owner")
	}
	return bad
}

// hostStop is the stop the host made of m on its own, while m does not run.
func (s *Server) hostStop(m mvmd.Machine) *hostapi.HostStop {
	if s.deps.EgressStops == nil || m.State == mvmd.StateRunning || m.State == mvmd.StatePaused {
		return nil
	}
	st, ok := s.deps.EgressStops.Get(m.ID)
	if !ok {
		return nil
	}
	return &hostapi.HostStop{Reason: st.Reason, Detail: st.Detail, At: st.At}
}

// clearStop forgets the host's stop of the microVM name, which was started, made or deleted. A failure
// to write it is logged: the stop is reported only while the microVM does not run.
func (s *Server) clearStop(name string) {
	if s.deps.EgressStops == nil {
		return
	}
	if err := s.deps.EgressStops.Clear(name); err != nil {
		s.deps.Log.Error("cannot forget the host's stop of a microVM", "microvm", name, "err", err.Error())
	}
}
