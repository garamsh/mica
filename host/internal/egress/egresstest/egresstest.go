// Package egresstest is a fake egress gateway, sluice, for tests: it serves sluice's egressapi control API on a
// unix socket, checks each table as the gateway does (egressapi.Table.Check), keeps the last one it
// took, answers the keys a test sets, and answers a workspace's CA, a certificate of its own text, for a workspace the table gives
// an intercepted destination.
package egresstest

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/garamsh/sluice/egressapi"
)

// Gateway is the fake gateway.
type Gateway struct {
	// Socket is the unix socket the control API is served on.
	Socket string

	mu     sync.Mutex
	table  *egressapi.Table
	tables int
	cas    map[string]string
	refuse string
	down   bool
	keys   []egressapi.Key
	// epoch, seq and held are the records the gateway holds: AddRecord makes one, and a Forget drops those it covers.
	epoch string
	seq   int64
	held  []egressapi.Record
}

// SetKeys makes the gateway answer keys as the public keys of the private keys it holds.
func (g *Gateway) SetKeys(keys []egressapi.Key) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.keys = append([]egressapi.Key{}, keys...)
}

// Start serves a fake gateway until the test ends.
func Start(t testing.TB) *Gateway {
	t.Helper()
	// A unix socket's path is at most 107 bytes, which a test's own directory can pass.
	dir, err := os.MkdirTemp("", "egress")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	g := &Gateway{Socket: filepath.Join(dir, "control.sock"), cas: map[string]string{}}
	ln, err := net.Listen("unix", g.Socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: g.handler()}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return g
}

// CA is the certificate the fake answers for the workspace id.
func CA(id string) string {
	return "-----BEGIN CERTIFICATE-----\nfake CA of " + id + "\n-----END CERTIFICATE-----\n"
}

// Table returns the last table the gateway took, and false while it holds none.
func (g *Gateway) Table() (egressapi.Table, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.table == nil {
		return egressapi.Table{}, false
	}
	return *g.table, true
}

// Tables returns how many tables the gateway took.
func (g *Gateway) Tables() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.tables
}

// Restart forgets the table, as a restarted gateway holds none; its CAs stay, as its state
// directory keeps them.
func (g *Gateway) Restart() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.table = nil
}

// Refuse makes the gateway refuse every table with 400 and message until it is called with "".
func (g *Gateway) Refuse(message string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refuse = message
}

// Down makes the gateway answer every call 503, as one that cannot be reached, until it is called
// with false.
func (g *Gateway) Down(down bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.down = down
}

// AddRecord has the gateway hold rec, numbered as the gateway numbers them.
func (g *Gateway) AddRecord(rec egressapi.Record) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.seq++
	rec.Seq = g.seq
	g.held = append(g.held, rec)
}

// RestartRecords has the gateway start its records again under another epoch, as its restart does.
func (g *Gateway) RestartRecords(epoch string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.epoch, g.seq, g.held = epoch, 0, nil
}

// Held returns how many records the gateway holds.
func (g *Gateway) Held() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.held)
}

func (g *Gateway) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+egressapi.RecordsPath, func(w http.ResponseWriter, r *http.Request) {
		after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
		g.mu.Lock()
		defer g.mu.Unlock()
		if r.URL.Query().Get("epoch") != g.epoch {
			after = 0
		}
		out := egressapi.Records{Epoch: g.epoch, Records: []egressapi.Record{}}
		for _, rec := range g.held {
			if rec.Seq > after {
				out.Records = append(out.Records, rec)
			}
		}
		answer(w, http.StatusOK, out)
	})
	mux.HandleFunc("DELETE "+egressapi.RecordsPath, func(w http.ResponseWriter, r *http.Request) {
		through, _ := strconv.ParseInt(r.URL.Query().Get("through"), 10, 64)
		g.mu.Lock()
		defer g.mu.Unlock()
		if r.URL.Query().Get("epoch") == g.epoch {
			g.held = slices.DeleteFunc(g.held, func(rec egressapi.Record) bool { return rec.Seq <= through })
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT "+egressapi.TablePath, func(w http.ResponseWriter, r *http.Request) {
		var t egressapi.Table
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&t); err != nil {
			answer(w, http.StatusBadRequest, egressapi.ErrorAnswer{Message: "the body is not a table"})
			return
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		rules, err := t.Check()
		if err == nil && g.refuse != "" {
			err = errors.New(g.refuse)
		}
		if err != nil {
			answer(w, http.StatusBadRequest, egressapi.ErrorAnswer{Message: err.Error()})
			return
		}
		held := map[string]bool{}
		for a := range rules.All() {
			held[a.ID] = true
			if _, ok := g.cas[a.ID]; !ok && len(a.Intercepted) > 0 {
				g.cas[a.ID] = CA(a.ID)
			}
		}
		for id := range g.cas {
			if !held[id] {
				delete(g.cas, id)
			}
		}
		g.table, g.tables = &t, g.tables+1
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET "+egressapi.HealthPath, func(w http.ResponseWriter, _ *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		h := egressapi.Health{Table: g.table != nil}
		if g.table != nil {
			h.Workspaces = len(g.table.Workspaces)
		}
		answer(w, http.StatusOK, h)
	})
	mux.HandleFunc("GET "+egressapi.KeysPath, func(w http.ResponseWriter, _ *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		answer(w, http.StatusOK, egressapi.Keys{Keys: append([]egressapi.Key{}, g.keys...)})
	})
	mux.HandleFunc("GET "+egressapi.AuthorityPattern, func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		ca, ok := g.cas[r.PathValue("id")]
		if !ok {
			answer(w, http.StatusNotFound, egressapi.ErrorAnswer{Message: "no CA"})
			return
		}
		answer(w, http.StatusOK, egressapi.Authority{Certificate: ca})
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		down := g.down
		g.mu.Unlock()
		if down {
			answer(w, http.StatusServiceUnavailable, egressapi.ErrorAnswer{Message: "down"})
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func answer(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
