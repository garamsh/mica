package node

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"

	"github.com/garamsh/sluice/egressapi"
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
	if _, err := egressapi.CheckHostService(at.String(), gateway); err != nil {
		return none, fmt.Errorf("%s is no address the gateway takes as a host service: %w", at, err)
	}
	return at, nil
}
