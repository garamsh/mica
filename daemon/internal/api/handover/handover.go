// Package handover keeps the descriptors micad has offered for a ticket and gives each to whoever
// brings its ticket (ADR 0236). The call that offered one has checked the client's rights; this
// package knows tickets and nothing of Machines. It is the part of the runtime API's adapter that
// gRPC cannot be.
package handover

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"

	"github.com/garamsh/mica/lib/runtimeapi/handover"
)

const (
	// ticketLife is how long a ticket is good.
	ticketLife = 10 * time.Second
	// maxOffers bounds the descriptors held for tickets nobody has brought yet, and maxOwnerOffers
	// those of one owner, so that one leaves room for the others.
	maxOffers      = 256
	maxOwnerOffers = 32
	// maxConns bounds the clients answered at once, and connTime how long each may take, so that one
	// that sends nothing keeps no other out for longer.
	maxConns = 256
	connTime = time.Second
	// acceptPause is the wait after an accept that failed.
	acceptPause = 100 * time.Millisecond
)

// ErrTooMany is an offer past maxOffers or maxOwnerOffers.
var ErrTooMany = errors.New("too many descriptors wait to be fetched")

// Desk holds the offers. The zero value is not ready: New makes one.
type Desk struct {
	mu sync.Mutex
	// offers are kept by the hash of the ticket, so the time a lookup takes says nothing of a ticket.
	offers map[[sha256.Size]byte]offer
	// owned counts the offers of each owner that has any.
	owned  map[string]int
	closed bool
}

type offer struct {
	owner string
	file  *os.File
	timer *time.Timer
}

// New returns a Desk with no offer.
func New() *Desk {
	return &Desk{offers: make(map[[sha256.Size]byte]offer), owned: make(map[string]int)}
}

// Offer takes f, which is the Desk's from now on whatever it returns, and answers the ticket it is
// given for: once, within ticketLife. It counts against the owner, which is a Machine, until then.
func (d *Desk) Offer(owner string, f *os.File) ([]byte, error) {
	ticket := make([]byte, handover.TicketBytes)
	rand.Read(ticket)
	key := sha256.Sum256(ticket)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || len(d.offers) >= maxOffers || d.owned[owner] >= maxOwnerOffers {
		err := ErrTooMany
		if d.closed {
			err = net.ErrClosed
		}
		return nil, errors.Join(err, f.Close())
	}
	d.owned[owner]++
	d.offers[key] = offer{owner: owner, file: f, timer: time.AfterFunc(ticketLife, func() {
		if old := d.take(key); old != nil {
			_ = old.Close()
		}
	})}
	return ticket, nil
}

// take returns the file offered under the key and forgets it, or nil.
func (d *Desk) take(key [sha256.Size]byte) *os.File {
	d.mu.Lock()
	defer d.mu.Unlock()
	o, ok := d.offers[key]
	if !ok {
		return nil
	}
	delete(d.offers, key)
	if d.owned[o.owner]--; d.owned[o.owner] == 0 {
		delete(d.owned, o.owner)
	}
	o.timer.Stop()
	return o.file
}

// Close closes what was offered and not fetched, and has every later Offer refused.
func (d *Desk) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
	for key, o := range d.offers {
		o.timer.Stop()
		_ = o.file.Close()
		delete(d.offers, key)
	}
}

// Serve answers the clients of l, a listener on a Unix socket, until it is closed.
func (d *Desk) Serve(l net.Listener) {
	free := make(chan struct{}, maxConns)
	var answering sync.WaitGroup
	defer answering.Wait()
	for {
		free <- struct{}{}
		conn, err := l.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			// Such as no descriptor left: the clients wait, and micad goes on.
			slog.Warn("a client of the descriptors was not accepted", "error", err)
			<-free
			time.Sleep(acceptPause)
			continue
		}
		answering.Go(func() {
			defer func() { <-free }()
			defer conn.Close()
			if err := d.answer(conn.(*net.UnixConn)); err != nil {
				// A client that left; any that reaches the socket can make as many as it likes.
				slog.Debug("a descriptor was not handed over", "error", err)
			}
		})
	}
}

func (d *Desk) answer(conn *net.UnixConn) error {
	if err := conn.SetDeadline(time.Now().Add(connTime)); err != nil {
		return err
	}
	ticket := make([]byte, handover.TicketBytes)
	if _, err := io.ReadFull(conn, ticket); err != nil {
		return err
	}
	f := d.take(sha256.Sum256(ticket))
	if f == nil {
		return handover.Refuse(conn)
	}
	defer f.Close()
	return handover.Give(conn, f)
}
