package computer

import (
	"slices"
	"time"

	"github.com/garamsh/mica/host/internal/devices"
	"github.com/garamsh/mica/host/internal/devices/readerapi"
	"github.com/garamsh/mica/lib/computerapi"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
)

// formats are what a watch may be given the screen in.
var formats = []monitorv1alpha1.Format{monitorv1alpha1.Format_FORMAT_XRGB8888, monitorv1alpha1.Format_FORMAT_H264}

// behindTime is how far apart the whole pictures are that slow clients need (CC-48).
const behindTime = time.Second

// video is the screen in H.264, which the process writes once for every watch.
type video struct {
	// data are the pieces that came of the picture that is not complete.
	data []byte
	// from is the number of the first picture that may be shown: those before are of another screen or
	// driver, or before one that was.
	from uint64
	// asked is when a whole picture was asked for last, and behind says that one waits to be.
	asked  time.Time
	behind bool
}

func (c *Computer) watchesVideo() bool {
	return slices.ContainsFunc(c.screens, func(w *screenWatch) bool { return w.share == nil })
}

// encode has the process begin with a whole picture where a watch needs one. c.mu is held.
func (c *Computer) encode() {
	if !c.watchesVideo() || !c.devs[computerapi.CapabilityMonitor].up {
		return // wentUp asks.
	}
	c.video.asked = time.Now()
	c.proc.send(&readerapi.Encode{On: true})
}

// videoAnew leaves out what is on its way: the screen is another. c.mu is held.
func (c *Computer) videoAnew() {
	c.video.from = c.record.last + 1
	for _, w := range c.screens {
		w.waits = true
	}
}

// encoded takes a piece of a picture. c.mu is held.
func (c *Computer) encoded(m *readerapi.Encoded) error {
	v := &c.video
	if v.data = append(v.data, m.GetData()...); len(v.data) > readerapi.MaxEncoded {
		return broken("a picture in H.264 has more than %d bytes", readerapi.MaxEncoded)
	}
	if m.GetMore() {
		return nil
	}
	data := v.data
	v.data = nil
	p, number, there := c.record.of(m.GetSequence())
	switch {
	case len(data) == 0:
		return broken("a picture in H.264 is empty")
	case !there || number < v.from:
		return nil
	}
	v.from = number
	c.taking += len(data)
	for _, w := range c.screens {
		if w.share != nil || w.waits && !m.GetWhole() {
			continue
		}
		w.waits = false
		done := w.done.shownBy(number)
		f := devices.Frame{Picture: number, After: done.ids, Before: done.before, GuestNs: p.at, Message: &monitorv1alpha1.Frame{
			Size: p.size, Format: monitorv1alpha1.Format_FORMAT_H264, Whole: m.GetWhole(), Pixels: &monitorv1alpha1.Frame_Data{Data: data},
		}}
		f.Message.Damage, f.Message.Skipped = c.record.between(w.sent, number)
		w.sent = number
		c.watch(&w.closed, func() { w.fn(f) })
	}
	return nil
}

// Behind implements devices.MonitorWatch.
func (w *screenWatch) Behind() {
	c := w.c
	c.mu.Lock()
	defer c.mu.Unlock()
	if w.closed || w.share != nil {
		return
	}
	w.waits = true
	if c.video.behind {
		return
	}
	left := behindTime - time.Since(c.video.asked)
	if left <= 0 {
		c.encode()
		return
	}
	c.video.behind = true
	time.AfterFunc(left, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.video.behind = false
		// One that came meanwhile may have been what every watch needed.
		if slices.ContainsFunc(c.screens, func(w *screenWatch) bool { return w.share == nil && w.waits }) {
			c.encode()
		}
	})
}
