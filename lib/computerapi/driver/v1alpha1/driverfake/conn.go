package driverfake

import (
	"net"
	"time"

	"github.com/garamsh/mica/lib/computerapi"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

// Handle serves one connection until it ends.
func (d *Driver) Handle(raw net.Conn) {
	conn := wire.NewConn(raw, wire.MaxDriver)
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
	switch p.GetChannel() {
	case driverv1alpha1.Channel_CHANNEL_ACTIONS:
		d.serveActions(conn)
	case driverv1alpha1.Channel_CHANNEL_STOP:
		d.serveStop(conn)
	}
}

func (d *Driver) serveActions(conn *wire.Conn) {
	d.mu.Lock()
	if d.host != nil {
		if d.faults[faultKeepsTheOldHost] {
			d.mu.Unlock()
			return
		}
		// The host that was there may be gone without the driver having seen it.
		_ = d.host.Close()
		if !d.faults[faultKeepsHeldWithoutHost] {
			d.neutral()
		}
	}
	d.host, d.open, d.outbox, d.watching, d.sequence, d.after = conn, false, nil, false, 0, nil
	d.changed.Broadcast()
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.host == conn {
			d.host, d.open, d.watching = nil, false, false
			if !d.faults[faultKeepsHeldWithoutHost] {
				d.neutral()
			}
		}
		d.changed.Broadcast()
	}()
	go d.sendTo(conn)
	for {
		m := &driverv1alpha1.HostMessage{}
		if _, err := conn.Receive(m); err != nil {
			return
		}
		if !d.take(conn, m) {
			return
		}
	}
}

func (d *Driver) sendTo(conn *wire.Conn) {
	for {
		d.mu.Lock()
		for d.host == conn && len(d.outbox) == 0 {
			d.changed.Wait()
		}
		if d.host != conn {
			d.mu.Unlock()
			return
		}
		m := d.outbox[0]
		d.outbox = d.outbox[1:]
		d.mu.Unlock()
		if conn.Send(m) != nil {
			_ = conn.Close()
			return
		}
		if m.GetFault() != nil {
			_ = conn.Close()
		}
	}
}

// take does what one message of the host asks, and answers false when the connection is over.
func (d *Driver) take(conn *wire.Conn, m *driverv1alpha1.HostMessage) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.host != conn {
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

func (d *Driver) serveStop(conn *wire.Conn) {
	d.mu.Lock()
	if d.stop != nil {
		_ = d.stop.Close()
	}
	d.stop = conn
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.stop == conn {
			d.stop = nil
			if !d.faults[faultKeepsHeldWithoutHost] {
				d.neutral()
			}
		}
	}()
	for {
		m := &driverv1alpha1.StopRequest{}
		if _, err := conn.Receive(m); err != nil {
			return
		}
		d.mu.Lock()
		d.heard = time.Now()
		for d.faults[faultStopWaits] && d.speaking != nil && !d.closed {
			d.changed.Wait()
		}
		if m.GetEpoch() <= d.epoch {
			d.mu.Unlock()
			return
		}
		if !d.faults[faultStopKeepsHeld] {
			d.neutral()
		}
		d.epoch, d.deaf = m.GetEpoch(), false
		d.mu.Unlock()
		if conn.Send(&driverv1alpha1.StopAnswer{Epoch: m.GetEpoch()}) != nil {
			return
		}
	}
}
