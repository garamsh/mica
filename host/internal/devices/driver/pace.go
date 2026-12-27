package driver

import (
	"time"

	"google.golang.org/protobuf/proto"

	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
)

// mica-node serves every computer of the node, so what one guest makes it take in a second is bounded
// here. What is above a bound is read late and not refused.
const (
	// returnEvery is the time between two slots a driver gets back, which bounds its frames to 60 a
	// second. A driver without a free slot waits, and writes the picture there is when it gets one.
	returnEvery = time.Second / 60
	// maxMessages and maxBytes are what else a driver may say in a second, and at once after it was
	// silent. The most that is said without being asked is a speaker's sound, 100 pieces and 200 KB a
	// second for 48 kHz in stereo and pieces of 10 ms. The bytes are four of the largest trees.
	maxMessages = 400
	maxBytes    = 4 << 20
)

// paced says whether a message counts. A frame does not, since the slots bound it. The end of an action
// and one WentNeutral for an epoch are bounded by what the host asked, and a stop waits for the ends.
func paced(m *driverv1alpha1.DriverMessage) bool {
	return m.GetActionEnd() == nil && m.GetWentNeutral() == nil && m.GetEvent().GetFrame() == nil
}

// pace is what a driver may still say now. Either is below zero after a message that was above it.
type pace struct {
	messages, bytes float64
	at              time.Time
}

func newPace() pace { return pace{messages: maxMessages, bytes: maxBytes, at: time.Now()} }

// wait answers how long the next message has to wait.
func (p *pace) wait(now time.Time) time.Duration {
	passed := now.Sub(p.at).Seconds()
	p.at = now
	p.messages = min(maxMessages, p.messages+passed*maxMessages)
	p.bytes = min(maxBytes, p.bytes+passed*maxBytes)
	late := max(-p.messages/maxMessages, -p.bytes/maxBytes, 0)
	return time.Duration(late * float64(time.Second))
}

func (p *pace) spend(m *driverv1alpha1.DriverMessage) {
	p.messages--
	p.bytes -= float64(proto.Size(m))
}

// ended lets one more message come: the state of a pointer or a keyboard, after an action changed it.
func (p *pace) ended() { p.messages = min(maxMessages, p.messages+1) }

// rest waits until the driver may say more, or a stop waits for what comes behind.
func (l *Link) rest() {
	for {
		l.mu.Lock()
		wait := l.pace.wait(time.Now())
		if l.stopping || l.err != nil {
			wait = 0
		}
		l.mu.Unlock()
		if wait == 0 {
			return
		}
		later := time.NewTimer(wait)
		select {
		case <-later.C:
		case <-l.hurry:
			later.Stop()
		case <-l.over:
			later.Stop()
		}
	}
}

// giveBack sends the slots that wait to go back, each in its time. l.mu is held.
func (l *Link) giveBack() {
	for ; len(l.returns) > 0 && !l.returning && l.err == nil; l.returns = l.returns[1:] {
		if wait := time.Until(l.nextReturn); wait > 0 {
			l.returning = true
			time.AfterFunc(wait, func() {
				l.mu.Lock()
				defer l.mu.Unlock()
				l.returning = false
				l.giveBack()
			})
			return
		}
		l.nextReturn = time.Now().Add(returnEvery)
		l.enqueue(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_ReleaseSlot{ReleaseSlot: &driverv1alpha1.ReleaseSlot{Slot: l.returns[0]}}})
	}
}
