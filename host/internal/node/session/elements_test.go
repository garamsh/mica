package session

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/host/internal/devices"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	elementsv1alpha1 "github.com/garamsh/mica/lib/computerapi/elements/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
)

// drivenTrees is the one watch of the elements.
type drivenTrees struct {
	tell   func(devices.Tree)
	latest uint64
	wholes int
	closed bool
}

func (d *driven) WatchElements(tell func(devices.Tree)) (devices.Watch, error) {
	d.trees = &drivenTrees{tell: tell, latest: 40}
	return d.trees, nil
}

func (w *drivenTrees) Whole() { w.wholes++ }
func (w *drivenTrees) Close() { w.closed = true }

// tree tells one with the nodes 1, 2 and 7, read a second before while the screen showed a picture, of
// the actions done since the one before. It answers what the devices call it.
func (w *drivenTrees) tree(picture uint64, after ...uint64) uint64 {
	w.latest++
	w.tell(devices.Tree{ID: w.latest, Picture: picture, After: after, GuestNs: 5, Message: &elementsv1alpha1.Tree{
		ReadNs: uint64(time.Second), Nodes: []*elementsv1alpha1.Node{{Id: 7}, {Id: 1}, {Id: 2, Parent: 1}},
	}})
	return w.latest
}

func watchesElements(role computerv1alpha1.Role) *computerv1alpha1.ControlRequest {
	return &computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Acquire{Acquire: &computerv1alpha1.Acquire{
		Capability: elements, Role: role, Mode: computerv1alpha1.Mode_MODE_WATCH, Ttl: durationpb.New(time.Minute),
		Watch: &computerv1alpha1.Acquire_Elements{Elements: &elementsv1alpha1.Watch{}},
	}}}
}

// tree waits for the next tree.
func (m media) tree() *computerv1alpha1.MediaEvent {
	m.t.Helper()
	for {
		if msg := m.receive(); msg.GetEvent().GetTree() != nil {
			return msg.GetEvent()
		}
	}
}

func invoking(node uint32) *elementsv1alpha1.Action {
	return &elementsv1alpha1.Action{Node: node, Action: &elementsv1alpha1.Action_Invoke{Invoke: &elementsv1alpha1.Invoke{}}}
}

func TestAWatchOfTheElements(t *testing.T) {
	onDevices(t, func(t *testing.T, c *Computer, d *driven) {
		agent := open(t, c, anAgent)
		keys := agent.controls(keyboard)
		lease := agent.must(watchesElements(roleAgent)).GetAcquired().GetLease()
		m, w := agent.media(), d.trees
		agent.must(agent.act(keys, "a", typing("a")))
		d.end(nil)
		w.tree(1, 1)
		w.tree(1)
		time.Sleep(time.Second)
		first := m.tree()
		assert.Equal(t, uint64(2*time.Second), first.GetTree().GetReadNs(), "it waited for the client too")
		assert.Len(t, first.GetTree().GetNodes(), 3)
		assert.Equal(t, []any{elements, lease, uint64(5)}, []any{first.GetHeader().GetSource(), first.GetHeader().GetStream(), first.GetHeader().GetHappenedNs()})
		if assert.Len(t, first.GetHeader().GetCauses(), 1, "of the one it was not given too") {
			assert.Equal(t, "a", first.GetHeader().GetCauses()[0].GetAction())
		}

		// One from before a new generation is not given.
		w.tree(1)
		wholes := w.wholes
		d.to.Down(monitor)
		assert.Greater(t, w.wholes, wholes)
		before, _ := m.m.next()
		assert.Nil(t, before)
		w.tree(1)
		assert.Equal(t, c.generation, m.tree().GetHeader().GetGeneration())
		more, _ := m.m.next()
		assert.Nil(t, more)

		agent.must(release(lease))
		assert.True(t, w.closed)
		w.tree(1) // It was on its way.
	})
}

func TestATreeIsAnObservation(t *testing.T) {
	onDevices(t, func(t *testing.T, c *Computer, d *driven) {
		agent := onHost(t, c, anAgent)
		acts, points := agent.controls(elements), agent.controls(pointer)
		agent.must(watchesElements(roleAgent))
		agent.must(watches(roleAgent))
		m := agent.media()
		// One watch has something at a time: the connection takes the watches in no order, and a
		// helper that waits for one watch's event drops the other's.
		id := d.trees.tree(1)
		tree := m.tree().GetObservation()
		d.watch.picture(t, 0, size(100, 50), nil)
		frame := m.picture().GetObservation()
		if tree == 0 {
			t.Fatal("a tree has no observation")
		}

		agent.must(agent.act(acts, "k", invoking(7), from(tree)))
		assert.Equal(t, id, d.given[len(d.given)-1].Tree, "as the devices call it")
		for _, node := range []uint32{0, 3, 6, 8} {
			agent.refused(reasonInvalid, agent.act(acts, "no such node", invoking(node), from(tree)))
		}
		agent.refused(reasonInvalid, agent.act(acts, "nothing", &elementsv1alpha1.Action{Node: 1}, from(tree)))
		agent.refused(reasonRequired, agent.act(acts, "none", invoking(1)))
		agent.refused(reasonRequired, agent.act(acts, "a frame", invoking(1), from(frame)))

		// The pointer goes to pixels of the monitor, and is asked about what the tree was read from.
		agent.must(agent.act(points, "at", moving(99, 49), from(tree)))
		agent.refused(reasonInvalid, agent.act(points, "outside", moving(100, 1), from(tree)))
		sure := moving(1, 1)
		sure.Unchanged = &monitorv1alpha1.Rect{Width: 2, Height: 2}
		agent.must(agent.act(points, "sure", sure, from(tree)))
		d.trees.tree(0)
		unknown := m.tree().GetObservation()
		agent.refused(reasonStale, agent.act(points, "nobody saw", sure, from(unknown)))
		d.set(func() { d.changed = true })
		agent.refused(reasonStale, agent.act(points, "changed", sure, from(tree)))

		// It holds for a minute, and a frame as long as its generation.
		agent.must(renew(""))
		time.Sleep(59 * time.Second)
		agent.must(renew(""))
		agent.must(agent.act(acts, "a minute", invoking(1), from(tree)))
		time.Sleep(2 * time.Second)
		agent.refused(reasonStale, agent.act(acts, "too old", invoking(1), from(tree)))
		agent.refused(reasonStale, agent.act(points, "too old", moving(1, 1), from(tree)))
		agent.must(agent.act(points, "a frame holds", moving(1, 1), from(frame)))

		d.trees.tree(1)
		tree = m.tree().GetObservation()
		d.to.Resized(size(50, 20))
		agent.refused(reasonStale, agent.act(acts, "another screen", invoking(1), from(tree)))
	})
}

// An action keeps what its element is called, however long it waits for its device.
func TestAnActionOnAnElementThatWaits(t *testing.T) {
	onDevices(t, func(t *testing.T, c *Computer, d *driven) {
		agent := open(t, c, anAgent)
		acts := agent.controls(elements)
		agent.must(watchesElements(roleAgent))
		m := agent.media()
		id := d.trees.tree(1)
		d.set(func() { d.refuse = devices.ErrDown })
		agent.must(agent.act(acts, "waits", invoking(1), from(m.tree().GetObservation())))
		for range keptTrees + 1 {
			d.trees.tree(1)
			m.tree()
		}
		d.set(func() { d.refuse = nil })
		time.Sleep(pumpAgain)
		synctest.Wait()
		assert.Equal(t, []string{"waits"}, d.keys(elements))
		assert.Equal(t, id, d.given[0].Tree)
	})
}

func TestObservations(t *testing.T) {
	tree := func(ids ...uint32) *devices.Tree {
		m := &elementsv1alpha1.Tree{}
		for _, id := range ids {
			m.Nodes = append(m.Nodes, &elementsv1alpha1.Node{Id: id})
		}
		return &devices.Tree{Message: m}
	}
	frame := &devices.Frame{Message: &monitorv1alpha1.Frame{Size: size(1, 1)}}
	o := observations{present: 1, solid: 1}
	last := uint64(0)
	for _, isTree := range []bool{true, true, false, false, true, false} {
		n := uint64(0)
		if isTree {
			n = o.tree(tree(1))
		} else {
			n = o.frame(frame)
		}
		assert.Greater(t, n, last)
		_, found := o.treeOf(n)
		assert.Equal(t, isTree, found)
		last = n
	}

	assert.Equal(t, []span{{1, 3}, {5, 5}}, spansOf(tree(5, 2, 1, 3).Message.GetNodes()))
	assert.Equal(t, []span{{1<<32 - 1, 1<<32 - 1}}, spansOf(tree(1<<32-1).Message.GetNodes()))

	// What a guest makes without end is not kept.
	first := o.tree(tree(1))
	for range keptTrees {
		o.tree(tree(1))
	}
	assert.Len(t, o.trees, keptTrees)
	assert.Equal(t, computerv1alpha1.RefusalReason_REFUSAL_REASON_OBSERVATION_STALE, o.refused(roleAgent, first).GetReason())
	apart := make([]uint32, keptSpans/2)
	for i := range apart {
		apart[i] = uint32(2*i + 1)
	}
	for range 3 {
		last = o.tree(tree(apart...))
	}
	assert.Len(t, o.trees, 2)
	assert.Equal(t, keptSpans, o.spans)
	assert.Nil(t, o.refused(roleAgent, last))
}
