package egress

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/garamsh/mvmd/lib/atomicfile"
	"github.com/garamsh/mvmd/lib/egressapi"
)

// maxHeld bounds the records the host keeps for orch to read: past it the oldest are dropped, so
// an orch that does not read cannot grow the host's file.
const maxHeld = 20000

// ledger is the records the host keeps, as the file holds them (ADR 0104 item 10): the gateway's
// epoch and the last sequence of it the host took, the host's own next sequence, and the records
// numbered by it. The numbers are the host's, so they go on across a restart of the gateway.
type ledger struct {
	// ID is chosen when the ledger is first made, so a reader that kept a sequence of another ledger
	// knows this one numbers anew.
	ID      string             `json:"id"`
	Epoch   string             `json:"epoch"`
	Through int64              `json:"through"`
	Next    int64              `json:"next"`
	Records []egressapi.Record `json:"records"`
}

func (g *Gateway) recordsFile() string { return g.c.File + ".records" }

// loadLedger reads the ledger the file holds, empty when there is none.
func (g *Gateway) loadLedger() error {
	b, err := os.ReadFile(g.recordsFile())
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	default:
		if err := json.Unmarshal(b, &g.ledger); err != nil {
			return fmt.Errorf("%s: %w", g.recordsFile(), err)
		}
	}
	if g.ledger.ID == "" {
		var id [16]byte
		if _, err := rand.Read(id[:]); err != nil {
			return err
		}
		g.ledger.ID = hex.EncodeToString(id[:])
		return g.saveLedger()
	}
	return nil
}

func (g *Gateway) saveLedger() error {
	b, err := json.Marshal(g.ledger)
	if err != nil {
		return err
	}
	return atomicfile.Write(g.recordsFile(), b, 0o600)
}

// Collect takes the records the gateway holds, numbers them as the host's and keeps them in the
// file, then has the gateway forget them: a read that is lost, or a host that stops between the
// two, loses none and keeps none twice, because the next read asks after what the file holds.
func (g *Gateway) Collect(ctx context.Context) error {
	g.recMu.Lock()
	defer g.recMu.Unlock()
	for {
		rctx, cancel := context.WithTimeout(ctx, callTimeout)
		r, err := g.c.Control.Records(rctx, g.ledger.Epoch, g.ledger.Through)
		cancel()
		if err != nil {
			return err
		}
		if r.Epoch != g.ledger.Epoch {
			g.ledger.Epoch, g.ledger.Through = r.Epoch, 0
		}
		if len(r.Records) == 0 {
			return nil
		}
		for _, rec := range r.Records {
			g.ledger.Next++
			g.ledger.Through = rec.Seq
			rec.Seq = g.ledger.Next
			g.ledger.Records = append(g.ledger.Records, rec)
		}
		if over := len(g.ledger.Records) - maxHeld; over > 0 {
			g.ledger.Records = slices.Clone(g.ledger.Records[over:])
		}
		if err := g.saveLedger(); err != nil {
			return err
		}
		fctx, cancel := context.WithTimeout(ctx, callTimeout)
		err = g.c.Control.Forget(fctx, g.ledger.Epoch, g.ledger.Through)
		cancel()
		if err != nil {
			return err
		}
	}
}

// Records returns the records after the host's sequence after, and forgets those up to it, which
// the reader keeps. Its sequences only grow, so a reader that asks after the last it took reads
// each record once, when id is the ledger's: a reader that holds another id, or none, is of another
// ledger and its sequence says nothing of this one, so after is taken as 0. It also returns the ledger's id, which another ledger, made when the host's file
// was lost, does not share.
func (g *Gateway) Records(id string, after int64) (string, []egressapi.Record, error) {
	g.recMu.Lock()
	defer g.recMu.Unlock()
	if id != "" && id != g.ledger.ID {
		after = 0
	}
	i, _ := slices.BinarySearchFunc(g.ledger.Records, after, func(r egressapi.Record, s int64) int { return int(r.Seq - s) })
	if i < len(g.ledger.Records) && g.ledger.Records[i].Seq == after {
		i++
	}
	if i > 0 {
		kept := slices.Clone(g.ledger.Records[i:])
		old := g.ledger.Records
		g.ledger.Records = kept
		if err := g.saveLedger(); err != nil {
			g.ledger.Records = old
			return "", nil, err
		}
	}
	return g.ledger.ID, slices.Clone(g.ledger.Records), nil
}
