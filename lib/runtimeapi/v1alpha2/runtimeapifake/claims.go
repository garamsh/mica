package runtimeapifake

import (
	"strconv"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// claimDisk is the disk a node keeps in a claim's filesystem: its identifier, its generation and
// the Machine whose VMM has it, empty for none.
type claimDisk struct {
	id         string
	generation uint64
	holder     string
}

// claimMark is what a snapshot records of a claim volume.
type claimMark struct {
	id         string
	generation uint64
}

// claimsOf are the claim volumes of a Machine.
func claimsOf(m *v1alpha2.Machine) []*v1alpha2.Volume {
	var claims []*v1alpha2.Volume
	for _, v := range m.GetPod().GetVolumes() {
		if v.GetMedium() == v1alpha2.VolumeMedium_VOLUME_MEDIUM_CLAIM {
			claims = append(claims, v)
		}
	}
	return claims
}

// takeClaims gives the Machine the disk of each of its claims, making one a claim has not, and
// refuses one another Machine has. s.mu is held.
func (s *Server) takeClaims(m *v1alpha2.Machine) error {
	for _, v := range claimsOf(m) {
		if d := s.claims[v.GetHostPath()]; d != nil && d.holder != "" && d.holder != m.GetId() {
			return fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "the disk of claim volume "+v.GetName()+" is in use by another VM")
		}
	}
	for _, v := range claimsOf(m) {
		d := s.claims[v.GetHostPath()]
		if d == nil {
			d = &claimDisk{id: "claim-" + strconv.Itoa(len(s.claims))}
			s.claims[v.GetHostPath()] = d
		}
		d.holder = m.GetId()
		d.generation++
	}
	return nil
}

// raiseClaims raises the generation of each claim of the Machine. s.mu is held.
func (s *Server) raiseClaims(m *v1alpha2.Machine) {
	for _, v := range claimsOf(m) {
		if d := s.claims[v.GetHostPath()]; d != nil {
			d.generation++
		}
	}
}

// giveClaims gives the claims of a Machine whose VMM ended back. s.mu is held.
func (s *Server) giveClaims(m *v1alpha2.Machine) {
	for _, d := range s.claims {
		if d.holder == m.GetId() {
			d.holder = ""
		}
	}
}

// markClaims raises the generation of each claim of a Machine being snapshotted and answers what
// the snapshot records, by volume. s.mu is held.
func (s *Server) markClaims(m *v1alpha2.Machine) map[string]claimMark {
	s.raiseClaims(m)
	marks := map[string]claimMark{}
	for _, v := range claimsOf(m) {
		if d := s.claims[v.GetHostPath()]; d != nil {
			marks[v.GetName()] = claimMark{id: d.id, generation: d.generation}
		}
	}
	return marks
}

// placeClaims sets the host path of each claim volume of m, a Machine being restored, as the
// request names it, and refuses a volume the snapshot has not and a disk that is not the one the
// snapshot marked. s.mu is held.
func (s *Server) placeClaims(m *v1alpha2.Machine, marks map[string]claimMark, paths []*v1alpha2.ClaimPath) error {
	for _, p := range paths {
		if _, ok := marks[p.GetVolume()]; !ok {
			return v1alpha2.NewStaleVolume("the snapshot has no claim volume "+p.GetVolume(), p.GetVolume())
		}
	}
	for _, v := range claimsOf(m) {
		for _, p := range paths {
			if p.GetVolume() == v.GetName() {
				v.HostPath = p.GetHostPath()
			}
		}
		if d := s.claims[v.GetHostPath()]; d == nil || (claimMark{id: d.id, generation: d.generation}) != marks[v.GetName()] {
			return v1alpha2.NewStaleVolume("the disk of claim volume "+v.GetName()+" is not the one the snapshot was made with, or was written since", v.GetName())
		}
	}
	return nil
}
