package node

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"slices"
)

// NodeAPIService answers the address and port of this node's node API that the
// gateway's table names in its hostServices: those of endpoint, the address
// callers are told, where it is nodeIP, the node's own, and the port the node
// API listens on at listen. It answers the zero value and no error for a node
// that serves no node API (endpoint empty) and for one whose endpoint is a name
// or another host's address. It answers an error for the node's own address
// where it cannot be a host service: the gateway, which listens at gateway,
// refuses a whole table that lists one.
func NodeAPIService(endpoint, listen, nodeIP string, gateway netip.Addr) (netip.AddrPort, error) {
	var none netip.AddrPort
	if endpoint == "" {
		return none, nil
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return none, fmt.Errorf("the node API's endpoint: %w", err)
	}
	addr, err := netip.ParseAddr(u.Hostname())
	if err != nil {
		return none, nil
	}
	own, err := netip.ParseAddr(nodeIP)
	if err != nil || addr.Unmap() != own.Unmap() {
		return none, nil
	}
	addr = addr.Unmap()
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return none, fmt.Errorf("the node API's listen address %q: %w", listen, err)
	}
	at, err := netip.ParseAddrPort(net.JoinHostPort(addr.String(), port))
	if err != nil || at.Port() == 0 {
		return none, fmt.Errorf("the node API's listen address %q names no port number", listen)
	}
	told := u.Port()
	if told == "" {
		told = "443"
	}
	if told != port {
		return none, fmt.Errorf("the endpoint %q names the port %s, and the node API listens on %s", endpoint, told, port)
	}
	if bound, err := netip.ParseAddr(host); host != "" && (err != nil || !bound.IsUnspecified() && bound.Unmap() != addr) {
		return none, fmt.Errorf("the node API listens at %q, not at %s", listen, addr)
	}
	if addr == gateway || addr.Zone() != "" || !mayBeHostService(addr) {
		return none, fmt.Errorf("%s is no address the gateway takes as a host service", addr)
	}
	return at, nil
}

// refusedHostServices are the ranges the gateway takes no host service in:
// loopback, link-local, multicast, the other ranges that are not globally
// reachable nor private, and the clouds' metadata services. They are a copy of
// sluice's internal/core/address.go (ADR 0019, 0037), which exports no check of
// them.
var refusedHostServices = func() (out []netip.Prefix) {
	for _, p := range []string{
		"0.0.0.0/8", "127.0.0.0/8", "169.254.0.0/16", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24",
		"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
		"2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20",
		"168.63.129.16/32", "100.100.100.200/32", "fd00:ec2::/32", "fd20:ce::254/128", "fd00:c1::a9fe:a9fe/128",
		"fd00:42::42/128", "fd00:a9fe:a9fe::1/128",
	} {
		out = append(out, netip.MustParsePrefix(p))
	}
	return out
}()

// mayBeHostService reports whether the gateway takes a, which is not mapped
// into IPv6, as a host service.
func mayBeHostService(a netip.Addr) bool {
	// IPv6 is global unicast, NAT64's well-known prefix or unique local.
	if a.Is6() && !netip.MustParsePrefix("2000::/3").Contains(a) && !netip.MustParsePrefix("fc00::/7").Contains(a) {
		if !netip.MustParsePrefix("64:ff9b::/96").Contains(a) {
			return false
		}
		b := a.As16()
		return mayBeHostService(netip.AddrFrom4([4]byte(b[12:])))
	}
	return !slices.ContainsFunc(refusedHostServices, func(p netip.Prefix) bool { return p.Contains(a) })
}
