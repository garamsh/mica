package reader

import (
	"time"

	"github.com/garamsh/mica/host/internal/devices/h264"
	"github.com/garamsh/mica/host/internal/devices/readerapi"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
)

const (
	// videoTime is the least time from one picture in H.264 to the next, and videoBytes the most bytes of
	// them in a second, a quarter of what mica-node reads: an answer to a stop does not wait behind them.
	videoTime  = time.Second / 60
	videoBytes = 8 << 20
)

// video is the screen in H.264 while it is asked for. The reader's screen guards it but for encoder and
// size, which are the one goroutine's that writes.
type video struct {
	on, whole bool
	// changed are the parts that did since the picture that was written last, and all says that every
	// part may have. sequence is that of the newest picture, and fresh says that it was not written yet.
	changed    []*monitorv1alpha1.Rect
	all, fresh bool
	sequence   uint64
	// wake has room for one: there is something to write.
	wake chan struct{}

	encoder *h264.Encoder
	size    *monitorv1alpha1.Size
}

// encode turns the video on or off, and has the next picture be one that is read alone, or again only that
// there is one.
func (r *reader) encode(on, again bool) {
	r.screen.Lock()
	defer r.screen.Unlock()
	if r.video.on = on; again {
		r.video.fresh = true
	} else {
		r.video.whole = on
	}
	r.video.look()
}

func (v *video) look() {
	select {
	case v.wake <- struct{}{}:
	default:
	}
}

// show notes the newest picture and what of it changed, all of it when nothing is named and it is not
// the same. r.screen is held.
func (v *video) show(sequence uint64, changed []*monitorv1alpha1.Rect, same bool) {
	v.sequence, v.fresh = sequence, true
	if len(changed) == 0 && !same || len(v.changed)+len(changed) > maxChanged {
		v.all, v.changed = true, nil
	} else if !v.all {
		v.changed = append(v.changed, changed...)
	}
	if v.on {
		v.look()
	}
}

// film writes the newest picture again and again, and leaves out those that come faster than that goes.
func (r *reader) film() {
	var out []byte
	for {
		select {
		case <-r.video.wake:
		case <-r.ctx.Done():
			return
		}
		began := time.Now()
		sequence, whole, there := r.load()
		if !there {
			continue
		}
		out = r.video.encoder.Encode(out[:0], whole)
		for rest := out; len(rest) > 0; {
			piece := rest[:min(len(rest), readerapi.MaxPiece)]
			rest = rest[len(piece):]
			r.send(&readerapi.FromReader{Message: &readerapi.FromReader_Encoded{Encoded: &readerapi.Encoded{Sequence: sequence, Whole: whole, Data: piece, More: len(rest) > 0}}})
		}
		wait := max(videoTime-time.Since(began), time.Duration(len(out))*time.Second/videoBytes)
		select {
		case <-time.After(wait):
		case <-r.ctx.Done():
			return
		}
	}
}

// load gives the encoder the newest picture, and answers whether there is one to write.
func (r *reader) load() (sequence uint64, whole, there bool) {
	r.screen.Lock()
	defer r.screen.Unlock()
	v, size := &r.video, r.newest.size
	if !v.on {
		v.encoder = nil // Its pictures take memory.
	}
	if !v.on || r.shown == nil || !v.fresh && !v.whole {
		return 0, false, false
	}
	if v.encoder == nil || v.size.GetWidth() != size.GetWidth() || v.size.GetHeight() != size.GetHeight() {
		v.encoder, v.size = h264.New(int(size.GetWidth()), int(size.GetHeight()), readerapi.MaxEncoded), size
		v.all, v.whole = true, true
	}
	if v.all {
		v.changed = []*monitorv1alpha1.Rect{{Width: size.GetWidth(), Height: size.GetHeight()}}
	}
	for _, c := range v.changed {
		v.encoder.Load(r.newest.pixels, int(c.GetX()), int(c.GetY()), int(c.GetWidth()), int(c.GetHeight()))
	}
	whole = v.whole
	v.changed, v.all, v.fresh, v.whole = nil, false, false, false
	return v.sequence, whole, true
}
