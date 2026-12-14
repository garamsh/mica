package network_test

import (
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// packet is what the interpreter below judges: where it came in, where it goes out, its addresses,
// its TCP destination port (0 for none), whether it belongs to a flow that was allowed, and the user
// of the host's socket that sent it ("" for a packet the host did not send).
type packet struct {
	in, out     string
	src, dst    string
	dport       int
	established bool
	skuid       string
}

// verdict is what the first rule that matches decides, with its comment, or the chain's policy.
type verdict struct {
	accept bool
	rule   string
}

type rule struct {
	matches []func(packet) bool
	accept  bool
	comment string
}

// chain keeps its rules' text, which judge parses, so a chain no test judges may use what the
// interpreter does not know.
type chain struct {
	policy string
	lines  []string
}

// table is a parsed `table inet naru` script: just the part of nftables the ruleset uses.
type table struct {
	t      *testing.T
	sets   map[string][]netip.Prefix
	chains map[string]*chain
}

var (
	commentRe = regexp.MustCompile(` comment "([^"]*)"$`)
	policyRe  = regexp.MustCompile(`policy (accept|drop);`)
)

func parsePrefix(s string) netip.Prefix {
	if p, err := netip.ParsePrefix(s); err == nil {
		return p
	}
	a := netip.MustParseAddr(s)
	return netip.PrefixFrom(a, a.BitLen())
}

// parseTable reads the script the way nft would, so a test can ask what the host does with a packet.
func parseTable(t *testing.T, script string) *table {
	t.Helper()
	tb := &table{t: t, sets: map[string][]netip.Prefix{}, chains: map[string]*chain{}}
	var set string
	var ch *chain
	for l := range strings.SplitSeq(script, "\n") {
		l = strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(l, "set "):
			set = strings.Fields(l)[1]
			tb.sets[set] = nil
		case strings.HasPrefix(l, "elements = {"):
			body := strings.TrimSuffix(strings.TrimPrefix(l, "elements = {"), "}")
			for e := range strings.SplitSeq(body, ",") {
				if f := strings.Fields(e); len(f) > 0 { // "a timeout 15s" is the address a
					tb.sets[set] = append(tb.sets[set], parsePrefix(f[0]))
				}
			}
		case strings.HasPrefix(l, "chain "):
			ch = &chain{}
			tb.chains[strings.Fields(l)[1]] = ch
		case strings.HasPrefix(l, "type filter"):
			ch.policy = policyRe.FindStringSubmatch(l)[1]
		case ch != nil && (strings.Contains(l, "accept") || strings.Contains(l, "drop")) && l != "}":
			ch.lines = append(ch.lines, l)
		}
	}
	return tb
}

func in(set []netip.Prefix, a string) bool {
	x := netip.MustParseAddr(a)
	for _, p := range set {
		if p.Contains(x) {
			return true
		}
	}
	return false
}

func (tb *table) parseRule(t *testing.T, l string) rule {
	var r rule
	if m := commentRe.FindStringSubmatch(l); m != nil {
		r.comment = m[1]
		l = strings.TrimSuffix(l, m[0])
	}
	f := strings.Fields(l)
	for i := 0; i < len(f); i++ {
		switch f[i] {
		case "ct":
			r.matches = append(r.matches, func(p packet) bool { return p.established })
			i += 2
		case "iifname", "oifname":
			name := strings.Trim(f[i+1], `"`)
			prefix := strings.HasSuffix(name, "*")
			name = strings.TrimSuffix(name, "*")
			get := func(p packet) string { return p.in }
			if f[i] == "oifname" {
				get = func(p packet) string { return p.out }
			}
			r.matches = append(r.matches, func(p packet) bool {
				if prefix {
					return strings.HasPrefix(get(p), name)
				}
				return get(p) == name
			})
			i++
		case "ip", "ip6":
			// "ip" matches an IPv4 packet only and "ip6" an IPv6 one, whatever the set holds.
			v6 := f[i] == "ip6"
			get := func(p packet) string { return p.src }
			if f[i+1] == "daddr" {
				get = func(p packet) string { return p.dst }
			}
			r.matches = append(r.matches, func(p packet) bool { return netip.MustParseAddr(p.dst).Is6() == v6 })
			i += 2
			not := f[i] == "!="
			if not {
				i++
			}
			var set []netip.Prefix
			switch {
			case f[i] == "{":
				for i++; f[i] != "}"; i++ {
					set = append(set, parsePrefix(strings.TrimSuffix(f[i], ",")))
				}
			case strings.HasPrefix(f[i], "@"):
				s, ok := tb.sets[f[i][1:]]
				require.True(t, ok, "the set %s is not declared", f[i])
				set = s
			default:
				set = []netip.Prefix{parsePrefix(f[i])}
			}
			r.matches = append(r.matches, func(p packet) bool { return in(set, get(p)) != not })
		case "tcp":
			require.Equal(t, "dport", f[i+1], "the interpreter knows only tcp dport, in %q", l)
			var ports []int
			i += 2
			if f[i] == "{" {
				for i++; f[i] != "}"; i++ {
					port, err := strconv.Atoi(strings.TrimSuffix(f[i], ","))
					require.NoError(t, err, l)
					ports = append(ports, port)
				}
			} else {
				port, err := strconv.Atoi(f[i])
				require.NoError(t, err, l)
				ports = append(ports, port)
			}
			r.matches = append(r.matches, func(p packet) bool { return slices.Contains(ports, p.dport) })
		case "meta":
			require.Equal(t, "skuid", f[i+1], "the interpreter knows only meta skuid, in %q", l)
			uid := f[i+2]
			r.matches = append(r.matches, func(p packet) bool { return p.skuid == uid })
			i += 2
		case "add":
			// "add @set { ip saddr }" counts the source in a set and matches every packet.
			require.Equal(t, []string{"{", "ip", "saddr", "}"}, f[i+2:i+6], "the interpreter knows only add @set { ip saddr }, in %q", l)
			i += 5
		case "counter":
		case "accept":
			r.accept = true
		case "drop":
		default:
			t.Fatalf("the interpreter does not know %q in %q", f[i], l)
		}
	}
	return r
}

// judge runs the packet through the chain.
func (tb *table) judge(chainName string, p packet) verdict {
	tb.t.Helper()
	ch := tb.chains[chainName]
	for _, l := range ch.lines {
		r := tb.parseRule(tb.t, l)
		ok := true
		for _, m := range r.matches {
			ok = ok && m(p)
		}
		if ok {
			return verdict{r.accept, r.comment}
		}
	}
	return verdict{ch.policy == "accept", "policy " + ch.policy}
}
