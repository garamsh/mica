package session

import (
	"cmp"
	"slices"
	"time"

	"github.com/garamsh/mica/host/internal/devices"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	elementsv1alpha1 "github.com/garamsh/mica/lib/computerapi/elements/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
)

const (
	// keptFrames is how many of its last frames a session may name with an area that must not have
	// changed (CC-19).
	keptFrames = 1024
	// treeAge is how old a tree may be that an action names (CC-18). keptTrees and keptSpans bound what
	// a guest that makes them without end has kept of them: more than ten a second, of a screen's
	// elements each.
	treeAge   = time.Minute
	keptTrees = 1024
	keptSpans = 1 << 16
)

// observations are what a session was given to decide from. c.mu guards them.
type observations struct {
	// latest is the number of the last one: even for a frame and odd for a tree, so that one that is no
	// longer kept is still known as what it was. present and solid are the first of the generation that
	// an agent and that a person may name.
	latest, present, solid uint64
	// frames are the last ones, and frameSize the size of the last.
	frames    []observedFrame
	frameSize *monitorv1alpha1.Size
	// trees are those that are not too old, and spans how many they have in all.
	trees []observedTree
	spans int
}

type observedFrame struct{ observation, picture uint64 }

// observedTree is a tree by what its driver calls it, with the picture there was when it was read and
// the ids of its nodes.
type observedTree struct {
	observation, id, picture uint64
	at                       time.Time
	nodes                    []span
}

// span is the numbers from first to last.
type span struct{ first, last uint32 }

func isTree(observation uint64) bool { return observation%2 == 1 }

// frame counts a frame that the session is given now (CC-18).
func (o *observations) frame(f *devices.Frame) uint64 {
	o.latest = (o.latest/2 + 1) * 2
	o.frameSize = f.Message.GetSize()
	o.frames = append(o.frames, observedFrame{observation: o.latest, picture: f.Picture})
	if n := len(o.frames); n > keptFrames {
		o.frames = slices.Delete(o.frames, 0, n-keptFrames)
	}
	return o.latest
}

// tree counts a tree that the session is given now.
func (o *observations) tree(t *devices.Tree) uint64 {
	o.latest = (o.latest+1)/2*2 + 1
	nodes := spansOf(t.Message.GetNodes())
	o.trees = append(o.trees, observedTree{observation: o.latest, id: t.ID, picture: t.Picture, at: time.Now(), nodes: nodes})
	o.spans += len(nodes)
	o.forget()
	return o.latest
}

// forget lets go of the trees that are too old, or too many.
func (o *observations) forget() {
	n := 0
	for ; n < len(o.trees); n++ {
		if time.Since(o.trees[n].at) <= treeAge && len(o.trees)-n <= keptTrees && o.spans <= keptSpans {
			break
		}
		o.spans -= len(o.trees[n].nodes)
	}
	o.trees = slices.Delete(o.trees, 0, n)
}

// treeOf answers the tree an observation was, while it is kept.
func (o *observations) treeOf(observation uint64) (observedTree, bool) {
	o.forget()
	i, found := slices.BinarySearchFunc(o.trees, observation, func(t observedTree, id uint64) int { return cmp.Compare(t.observation, id) })
	if !found {
		return observedTree{}, false
	}
	return o.trees[i], true
}

// pictureOf answers the picture the screen showed at an observation, while it is kept.
func (o *observations) pictureOf(observation uint64) (uint64, bool) {
	if isTree(observation) {
		t, found := o.treeOf(observation)
		return t.picture, found
	}
	i, found := slices.BinarySearchFunc(o.frames, observation, func(f observedFrame, id uint64) int { return cmp.Compare(f.observation, id) })
	if !found {
		return 0, false
	}
	return o.frames[i].picture, true
}

// refused answers why an action in a role may not name the observation, or nil (CC-18).
func (o *observations) refused(role computerv1alpha1.Role, observation uint64) *computerv1alpha1.Refusal {
	first := o.present
	if role == rolePerson {
		first = o.solid
	}
	switch {
	case observation == 0 || observation > o.latest:
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_OBSERVATION_REQUIRED, "")
	case observation < first:
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_OBSERVATION_STALE, "")
	}
	if isTree(observation) {
		if _, kept := o.treeOf(observation); !kept {
			return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_OBSERVATION_STALE, "the tree is too old")
		}
	}
	return nil
}

// spansOf answers the ids of the nodes, in order.
func spansOf(nodes []*elementsv1alpha1.Node) []span {
	ids := make([]uint32, 0, len(nodes))
	for _, n := range nodes {
		ids = append(ids, n.GetId())
	}
	slices.Sort(ids)
	var spans []span
	for _, id := range ids {
		if n := len(spans); n > 0 && spans[n-1].last+1 == id {
			spans[n-1].last = id
			continue
		}
		spans = append(spans, span{first: id, last: id})
	}
	return spans
}

func (t observedTree) has(node uint32) bool {
	return slices.ContainsFunc(t.nodes, func(s span) bool { return s.first <= node && node <= s.last })
}
