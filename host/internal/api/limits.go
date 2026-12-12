package api

import (
	"encoding/json"
	"maps"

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

// sameAnnotations reports whether mvmd holds for a microVM the annotations a create would set.
func sameAnnotations(have, want map[string]string) bool { return maps.Equal(have, want) }

// checkLimits returns the field a request's egress limits make wrong: they are a Machine's, so a
// microVM put on a network takes none.
func checkLimits(r hostapi.CreateRequest) []string {
	if r.EgressLimits != nil && r.Network != "" {
		return []string{"egressLimits"}
	}
	return nil
}
