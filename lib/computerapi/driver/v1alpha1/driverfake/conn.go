package driverfake

import (
	"net"
	"slices"
	"time"

	"github.com/garamsh/mica/lib/computerapi"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

// Handle serves one connection until it ends.
func (d *Driver) Handle(raw net.Conn) {
	limit := wire.MaxDriver
	d.mu.Lock()
	if d.faults[faultTakesAnyLength] {
		limit *= 2
	}
	d.mu.Unlock()
	conn := wire.NewConn(raw, limit)
	defer conn.Close()
	d.mu.Lock()
	d.conns[conn] = struct{}{}
	closed := d.closed
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		delete(d.conns, conn)
	}()
	if closed {
		return
	}
	_ = raw.SetReadDeadline(time.Now().Add(preambleWait))
	p := &driverv1alpha1.Preamble{}
	if _, err := conn.Receive(p); err != nil || p.GetKind() != d.kind {
		return
	}
	_ = raw.SetReadDeadline(time.Time{})
	pair := d.join(conn, p)
	if pair == nil {
		return
	}
	defer func() {
		if p.GetChannel() == driverv1alpha1.Channel_CHANNEL_STOP && d.broken(faultOutlivesItsStop) {
			return
		}
		d.leave(pair)
	}()
	if p.GetChannel() == driverv1alpha1.Channel_CHANNEL_ACTIONS {
		d.serveActions(pair)
	} else {
		d.serveStop(pair)
	}
}

func (d *Driver) broken(f fault) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.faults[f]
}

// pair is the two connections of one host.
type pair struct {
	id            uint64
	actions, stop *wire.Conn
	born          time.Time
}

func (p *pair) complete() bool { return p.actions != nil && p.stop != nil }

// join puts a connection in its pair, a new one in place of the pair before it, or answers nil when
// it is of none.
func (d *Driver) join(conn *wire.Conn, m *driverv1alpha1.Preamble) *pair {
	d.mu.Lock()
	defer d.mu.Unlock()
	if m.GetPair() == 0 || d.closed || slices.Contains(d.ended, m.GetPair()) {
		return nil
	}
	p := d.pair
	if p == nil || p.id != m.GetPair() {
		if p != nil && d.faults[faultKeepsTheOldHost] {
			return nil
		}
		// The host that was there may be gone without the driver having seen it.
		d.drop(p)
		if d.faults[faultLetsGoForTheNextHost] {
			d.neutral()
		}
		p = &pair{id: m.GetPair(), born: time.Now()}
		d.pair, d.open, d.outbox, d.watching, d.sequence, d.after, d.asked = p, false, nil, false, 0, nil, 0
	}
	switch {
	case m.GetChannel() == driverv1alpha1.Channel_CHANNEL_ACTIONS && p.actions == nil:
		p.actions = conn
	case m.GetChannel() == driverv1alpha1.Channel_CHANNEL_STOP && p.stop == nil:
		p.stop = conn
	default:
		return nil
	}
	d.changed.Broadcast()
	return p
}

// leave ends the pair one of whose connections ended.
func (d *Driver) leave(p *pair) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pair != p && d.faults[faultOldPairEndsTheNew] {
		p = d.pair
	}
	d.drop(p)
}

// drop ends both connections of p and has the device let go, unless another pair took its place.
func (d *Driver) drop(p *pair) {
	if p == nil || d.pair != p {
		return
	}
	if !d.faults[faultForgetsOldPairs] {
		d.ended = append(d.ended, p.id)
		d.ended = d.ended[max(0, len(d.ended)-keptPairs):]
	}
	for _, conn := range []*wire.Conn{p.actions, p.stop} {
		if conn != nil {
			_ = conn.Close()
		}
	}
	d.pair, d.open, d.watching = nil, false, false
	// The host may take the memory away now, and gives new memory with the next Open.
	d.screen.unmap()
	if !d.faults[faultKeepsHeldWithoutHost] && !d.faults[faultLetsGoForTheNextHost] {
		d.neutral()
	}
	d.changed.Broadcast()
}

func (d *Driver) serveActions(p *pair) {
	go d.sendTo(p)
	for {
		m := &driverv1alpha1.HostMessage{}
		if _, err := p.actions.Receive(m); err != nil {
			return
		}
		if !d.take(p, m) {
			return
		}
	}
}

func (d *Driver) sendTo(p *pair) {
	for {
		d.mu.Lock()
		for d.pair == p && len(d.outbox) == 0 {
			d.changed.Wait()
		}
		if d.pair != p {
			d.mu.Unlock()
			return
		}
		m := d.outbox[0]
		d.outbox = d.outbox[1:]
		d.mu.Unlock()
		if p.actions.Send(m) != nil {
			_ = p.actions.Close()
			return
		}
		if m.GetFault() != nil {
			_ = p.actions.Close()
		}
	}
}

// take does what one message of the host asks, and answers false when the connection is over.
func (d *Driver) take(p *pair, m *driverv1alpha1.HostMessage) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for d.pair == p && (d.stalled || !p.complete() && !d.faults[faultActsWithoutStop]) {
		d.changed.Wait()
	}
	if d.pair != p {
		return false
	}
	now := time.Now()
	d.heard = now
	if !d.open {
		o := m.GetOpen()
		if o == nil {
			return false
		}
		if err := d.mapMemory(o.GetMemory()); err != nil {
			d.send(&driverv1alpha1.DriverMessage{Message: &driverv1alpha1.DriverMessage_Fault{Fault: &driverv1alpha1.Fault{Detail: err.Error()}}})
			return true
		}
		d.open, d.epoch, d.deaf = true, o.GetEpoch(), false
		d.send(&driverv1alpha1.DriverMessage{Message: &driverv1alpha1.DriverMessage_Ready{Ready: d.description()}})
		if d.faults[faultObservesUnasked] {
			d.screen.whole()
			d.observe()
		}
		return true
	}
	switch m := m.GetMessage().(type) {
	case *driverv1alpha1.HostMessage_Watch:
		d.watch(m.Watch)
	case *driverv1alpha1.HostMessage_Perform:
		d.perform(m.Perform, now)
	case *driverv1alpha1.HostMessage_Cancel:
		d.cancel(m.Cancel.GetId())
		d.pump(now)
	case *driverv1alpha1.HostMessage_SendWhole:
		if !d.faults[faultIgnoresSendWhole] {
			if !d.faults[faultNamesNoAnswer] {
				d.asked = m.SendWhole.GetId()
			}
			d.screen.whole()
			d.observe()
		}
	case *driverv1alpha1.HostMessage_ReleaseSlot:
		delete(d.screen.busy, m.ReleaseSlot.GetSlot())
		d.observe()
	case *driverv1alpha1.HostMessage_MicrophoneSound:
		if p := d.speaking; p != nil && p.msg.GetId() == m.MicrophoneSound.GetId() {
			d.sound(p, m.MicrophoneSound.GetSound())
		} else {
			for _, p := range d.queue {
				if p.msg.GetId() == m.MicrophoneSound.GetId() {
					d.sound(p, m.MicrophoneSound.GetSound())
				}
			}
		}
	case *driverv1alpha1.HostMessage_Open:
		return false
	}
	return true
}

func (d *Driver) watch(w *driverv1alpha1.Watch) {
	var kind string
	switch w.GetWatch().(type) {
	case *driverv1alpha1.Watch_Monitor:
		kind = computerapi.CapabilityMonitor
	case *driverv1alpha1.Watch_Speaker:
		kind = computerapi.CapabilitySpeaker
	case *driverv1alpha1.Watch_Elements:
		kind = computerapi.CapabilityElements
	}
	d.watching = kind == d.kind
	d.since, d.sounds = time.Now(), 0
	if d.watching {
		d.screen.whole()
		d.observe()
	}
}

func (d *Driver) serveStop(p *pair) {
	for {
		m := &driverv1alpha1.StopRequest{}
		if _, err := p.stop.Receive(m); err != nil {
			return
		}
		d.mu.Lock()
		d.heard = time.Now()
		for (d.stalled || d.faults[faultStopWaits] && d.speaking != nil) && d.pair == p {
			d.changed.Wait()
		}
		if d.pair != p || !d.open || m.GetEpoch() <= d.epoch {
			d.mu.Unlock()
			return
		}
		if !d.faults[faultStopKeepsHeld] {
			d.neutral()
		}
		d.epoch, d.deaf = m.GetEpoch(), false
		d.mu.Unlock()
		if p.stop.Send(&driverv1alpha1.StopAnswer{Epoch: m.GetEpoch()}) != nil {
			return
		}
	}
}
