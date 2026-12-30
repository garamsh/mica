package computertest

import (
	"io"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

func poolScenarios() []Scenario {
	return []Scenario{
		{Name: "PoolIsSealed", Part: PartSession, Covers: []string{"CC-30"}, Needs: needsMonitor, Binding: wire.BindingUnix, run: checkSealed},
		{Name: "SlotsAreGivenBack", Part: PartSession, Covers: []string{"CC-31"}, Needs: needsPointer, Binding: wire.BindingUnix, run: checkSlots},
		{Name: "ReaderRemoved", Part: PartSession, Covers: []string{"CC-32"}, Needs: needsPointer, Binding: wire.BindingUnix, run: checkReaders},
	}
}

func (c *session) pool(id uint64) *computerv1alpha1.PoolOpened {
	c.Helper()
	return c.message("a pool", 0, func(m *computerv1alpha1.MediaMessage) bool {
		return m.GetPoolOpened() != nil && (id == 0 || m.GetPoolOpened().GetPool() == id)
	}).GetPoolOpened()
}

// pixels reads the picture in a slot, as a program that mapped the pool sees it.
func (c *session) pixels(slot *monitorv1alpha1.Slot) []byte {
	c.Helper()
	pool := c.pool(slot.GetPool())
	require.Less(c, slot.GetSlot(), pool.GetSlots())
	require.LessOrEqual(c, slot.GetLength(), pool.GetSlotBytes())
	c.mu.Lock()
	file := c.media.pools[slot.GetPool()]
	c.mu.Unlock()
	data := make([]byte, slot.GetLength())
	_, err := file.ReadAt(data, int64(uint64(slot.GetSlot())*pool.GetSlotBytes()))
	if err != io.EOF {
		require.NoError(c, err)
	}
	return data
}

func frames(m []*computerv1alpha1.MediaMessage) []*monitorv1alpha1.Frame {
	var got []*monitorv1alpha1.Frame
	for _, m := range m {
		if f := m.GetEvent().GetFrame(); f != nil {
			got = append(got, f)
		}
	}
	return got
}

func (c *session) frames() []*monitorv1alpha1.Frame {
	c.mu.Lock()
	defer c.mu.Unlock()
	return frames(c.media.messages)
}

func (s *suite) holding(n uint32) (*looking, uint64) {
	s.Helper()
	c := s.open(s.Agent)
	m := c.openMedia()
	m.holds = true
	l := &looking{session: c, monitor: c.acquire(computerapi.CapabilityMonitor, agent, watching, readers(n)), pointer: c.acquire(computerapi.CapabilityPointer, agent, controlling).GetLease()}
	require.Equal(s, monitorv1alpha1.Format_FORMAT_XRGB8888.String(), l.monitor.GetFormat().String())
	return l, c.frame(0, 0).GetObservation()
}

func checkSlots(s *suite) {
	c, first := s.holding(1)
	pool := c.pool(0)
	require.Equal(s, c.monitor.GetLease(), pool.GetLease())
	require.GreaterOrEqual(s, pool.GetSlots(), uint32(3), "a pool has two slots more than readers")
	f := c.frames()[0]
	assert.GreaterOrEqual(s, f.GetStride(), 4*f.GetSize().GetWidth())
	assert.Equal(s, uint64(f.GetStride())*uint64(f.GetSize().GetHeight()), f.GetSlot().GetLength())

	// Every slot is held, and what is in them stays while the picture goes on changing.
	kept := map[uint32][]byte{}
	for {
		came := c.frames()
		for _, f := range came {
			if _, known := kept[f.GetSlot().GetSlot()]; !known {
				kept[f.GetSlot().GetSlot()] = c.pixels(f.GetSlot())
			}
		}
		require.Len(s, came, len(kept), "a slot that is held came again")
		if len(kept) == int(pool.GetSlots()) {
			break
		}
		c.done(c.click(first))
		c.eventually("a frame in a slot that is free", func() bool { return len(c.frames()) > len(kept) })
	}
	// Clicks that come close together may show in one picture, and then none is left out.
	for range 4 {
		c.done(c.click(first))
		s.sleep(50 * time.Millisecond)
	}
	for slot, data := range kept {
		assert.Equal(s, data, c.pixels(&monitorv1alpha1.Slot{Pool: pool.GetPool(), Slot: slot, Length: uint64(len(data))}), "slot %d was written while it was held", slot)
	}

	before := len(c.frames())
	require.Equal(s, len(kept), before)
	giveBack(c.media, f.GetSlot())
	c.eventually("the newest frame", func() bool { return len(c.frames()) > before })
	next := c.frames()[before]
	assert.Equal(s, f.GetSlot().GetSlot(), next.GetSlot().GetSlot())
	assert.NotZero(s, next.GetSkipped(), "the frames left out are counted")
}

func checkReaders(s *suite) {
	c, first := s.holding(1)
	old := c.pool(0).GetPool()
	// The slots of the old pool stay as they are for the reader that was removed.
	slot := c.frames()[0].GetSlot()
	before := c.pixels(slot)
	set := func(lease string, n uint32) *computerv1alpha1.ControlRequest {
		return &computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_SetReaders{SetReaders: &computerv1alpha1.SetReaders{Lease: lease, Readers: n}}}
	}
	fresh := c.must(set(c.monitor.GetLease(), 2)).GetReadersSet().GetPool()
	require.NotEqual(s, old, fresh, "a change of the readers makes a new pool")
	assert.GreaterOrEqual(s, c.pool(fresh).GetSlots(), uint32(4))
	c.message("the old pool to be closed", 0, func(m *computerv1alpha1.MediaMessage) bool { return m.GetPoolClosed().GetPool() == old })
	c.done(c.click(first))
	c.message("a frame in the new pool", 0, func(m *computerv1alpha1.MediaMessage) bool {
		return m.GetEvent().GetFrame().GetSlot().GetPool() == fresh
	})
	assert.Equal(s, before, c.pixels(slot), "nothing is written to the old pool")
	c.refused(reasonGone, set("none", 1))
	most := s.capability(computerapi.CapabilityMonitor).GetMonitor().GetMaxReaders()
	require.NotZero(s, most)
	c.refused(reasonInvalid, set(c.monitor.GetLease(), most+1))
}
