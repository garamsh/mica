// Package outbox sends messages over a connection whose peer may read slowly or not at all, without
// making the one who has a message wait.
package outbox

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/lib/computerapi/wire"
)

// ErrSlow is a peer that does not read what it is sent.
var ErrSlow = errors.New("the peer does not read what it is sent")

// Deadliner is the part of a connection that bounds a write.
type Deadliner interface{ SetWriteDeadline(time.Time) error }

// messageCost is what a message that waits is counted as besides its bytes: more than the memory a small
// one takes.
const messageCost = 256

// Cost is what a message counts against the bound of an outbox.
func Cost(m proto.Message) int { return messageCost + proto.Size(m) }

// Outbox holds the messages that wait to be sent.
type Outbox struct {
	conn    *wire.Conn
	raw     Deadliner
	timeout time.Duration
	most    int
	tell    func(m proto.Message, sent bool)
	wake    chan struct{}

	mu     sync.Mutex
	queue  []item
	queued int
	// over says that Run returned, so nothing is sent any more.
	over bool
}

type item struct {
	m     proto.Message
	files []*os.File
	cost  int
	// due is when the peer has to have read it.
	due time.Time
}

// New answers an outbox of conn over raw. A peer is too slow that has not read a message within timeout
// from when it was put here, or that lets more wait than costs most. The outbox calls tell, which may
// be nil, right before it sends a message and once that was sent.
func New(conn *wire.Conn, raw Deadliner, timeout time.Duration, most int, tell func(m proto.Message, sent bool)) *Outbox {
	if tell == nil {
		tell = func(proto.Message, bool) {}
	}
	return &Outbox{conn: conn, raw: raw, timeout: timeout, most: most, tell: tell, wake: make(chan struct{}, 1)}
}

// Put leaves a message to be sent, and its files, which are the outbox's from now on. It answers ErrSlow
// when too much waits; the caller then ends the connection, since the message is lost. One that comes
// after Run returned is lost too.
func (o *Outbox) Put(m proto.Message, files ...*os.File) error {
	i := item{m: m, files: files, cost: Cost(m), due: time.Now().Add(o.timeout)}
	o.mu.Lock()
	defer o.mu.Unlock()
	switch {
	case o.over:
		closeAll(files)
		return nil
	case o.queued+i.cost > o.most:
		closeAll(files)
		return ErrSlow
	}
	o.queue = append(o.queue, i)
	o.queued += i.cost
	select {
	case o.wake <- struct{}{}:
	default:
	}
	return nil
}

// Queued answers what the messages that wait cost, with the one that is being sent.
func (o *Outbox) Queued() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.queued
}

// next takes the message to send now, if there is one.
func (o *Outbox) next() (item, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.queue) == 0 {
		return item{}, false
	}
	i := o.queue[0]
	o.queue[0] = item{}
	o.queue = o.queue[1:]
	return i, true
}

// Run sends until over is closed or a send fails, which it answers. It closes the files that were not
// sent.
func (o *Outbox) Run(over <-chan struct{}) error {
	defer o.drop()
	for {
		i, some := o.next()
		if !some {
			select {
			case <-o.wake:
				continue
			case <-over:
				return nil
			}
		}
		o.tell(i.m, false)
		// An error is that of a connection that ended, which the send says too.
		_ = o.raw.SetWriteDeadline(i.due)
		err := o.conn.Send(i.m, i.files...)
		closeAll(i.files)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return fmt.Errorf("%w: %w", ErrSlow, err)
		}
		if err != nil {
			return fmt.Errorf("send: %w", err)
		}
		o.mu.Lock()
		o.queued -= i.cost
		o.mu.Unlock()
		o.tell(i.m, true)
	}
}

func (o *Outbox) drop() {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, i := range o.queue {
		closeAll(i.files)
	}
	o.queue, o.over = nil, true
}

func closeAll(files []*os.File) {
	for _, f := range files {
		_ = f.Close()
	}
}
