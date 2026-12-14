package network

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
)

// Tries are a Machine's packets the chain machine_limits dropped since its element of a set of tries
// was made, which a replaced table makes again from zero (ADR 0107 item 2).
type Tries struct {
	Mail        uint64
	Connections uint64
}

// Tries reads the sets of tries of the table hostd applied: each Machine's address with its counts.
// A host whose table holds no Machine has no such set, and answers none.
func (m *Manager) Tries(ctx context.Context) (map[netip.Addr]Tries, error) {
	m.mu.Lock()
	held := m.ran && len(m.c.limited()) > 0 && m.c.TapPrefix != ""
	m.mu.Unlock()
	out := map[netip.Addr]Tries{}
	if !held {
		return out, nil
	}
	for _, set := range []string{TriesMail, TriesConnections} {
		raw, err := m.Run.Run(ctx, nil, "nft", "-j", "list", "set", "inet", "naru", set)
		if err != nil {
			return nil, err
		}
		counts, err := parseTries(raw)
		if err != nil {
			return nil, fmt.Errorf("set %s: %w", set, err)
		}
		for a, n := range counts {
			t := out[a]
			if set == TriesMail {
				t.Mail = n
			} else {
				t.Connections = n
			}
			out[a] = t
		}
	}
	return out, nil
}

// parseTries reads the elements of one set of `nft -j list set`, each an address with its counter.
func parseTries(raw []byte) (map[netip.Addr]uint64, error) {
	var doc struct {
		Nftables []struct {
			Set *struct {
				Elem []struct {
					Elem struct {
						Val     string `json:"val"`
						Counter struct {
							Packets uint64 `json:"packets"`
						} `json:"counter"`
					} `json:"elem"`
				} `json:"elem"`
			} `json:"set"`
		} `json:"nftables"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	out := map[netip.Addr]uint64{}
	for _, o := range doc.Nftables {
		if o.Set == nil {
			continue
		}
		for _, e := range o.Set.Elem {
			a, err := netip.ParseAddr(e.Elem.Val)
			if err != nil {
				return nil, fmt.Errorf("element %q: %w", e.Elem.Val, err)
			}
			out[a] = e.Elem.Counter.Packets
		}
	}
	return out, nil
}
