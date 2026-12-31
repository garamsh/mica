package session

import (
	"os"
	"time"

	"github.com/garamsh/mica/host/internal/devices"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	elementsv1alpha1 "github.com/garamsh/mica/lib/computerapi/elements/v1alpha1"
)

// elementsWatch is a lease that watches the elements. c.mu guards it.
type elementsWatch struct {
	s      *Session
	l      *lease
	on     *turnedOn
	driven devices.Watch
	closed bool
	// newest is the newest tree, until the media connection takes it, came when it came, and causes are
	// since the one the client was given last.
	newest *devices.Tree
	came   time.Time
	causes []*computerv1alpha1.Cause
}

func (s *Session) watchElements(l *lease) (watch, error) {
	w := &elementsWatch{s: s, l: l, on: s.c.on}
	driven, err := w.on.driven.WatchElements(w.told)
	if err != nil {
		return nil, err
	}
	w.driven = driven
	return w, nil
}

// told takes a tree of the devices. The newest takes the place of one the client was not given.
func (w *elementsWatch) told(t devices.Tree) {
	c := w.s.c
	c.mu.Lock()
	defer c.mu.Unlock()
	if w.closed {
		return
	}
	w.causes = append(w.causes, w.on.causes(w.s, t.After)...)
	w.causes = w.causes[max(len(w.causes)-maxCauses, 0):]
	w.newest, w.came = &t, time.Now()
	w.s.media.look()
}

func (w *elementsWatch) next(m *Media) (*computerv1alpha1.MediaMessage, *os.File) {
	t := w.newest
	if t == nil {
		return nil, nil
	}
	tree := t.Message
	// It waited here too since its reading began.
	message := &elementsv1alpha1.Tree{Nodes: tree.GetNodes(), Cut: tree.GetCut(), ReadNs: tree.GetReadNs() + uint64(time.Since(w.came))}
	causes := w.causes
	w.newest, w.causes = nil, nil
	return m.observed(w.l, t.GuestNs, causes, &computerv1alpha1.MediaEvent{
		Observation: w.s.seen.tree(t), Event: &computerv1alpha1.MediaEvent_Tree{Tree: message},
	}), nil
}

func (w *elementsWatch) anew() {
	if w.closed {
		return
	}
	w.newest = nil
	w.driven.Whole()
}

func (w *elementsWatch) close() {
	if w.closed {
		return
	}
	w.closed, w.newest = true, nil
	w.driven.Close()
}

// checkElements answers why the action is not done to a node of the observation, or nil.
func (s *Session) checkElements(l *lease, observation uint64, a *elementsv1alpha1.Action) *computerv1alpha1.Refusal {
	if a.GetAction() == nil {
		return invalidAct("the action is empty")
	}
	if refused := s.seen.refused(l.role, observation); refused != nil {
		return refused
	}
	t, tree := s.seen.treeOf(observation)
	switch {
	case !tree:
		return refusal(computerv1alpha1.RefusalReason_REFUSAL_REASON_OBSERVATION_REQUIRED, "an element is named in a tree")
	case !t.has(a.GetNode()):
		return invalidAct("the tree has no such node")
	}
	return nil
}
