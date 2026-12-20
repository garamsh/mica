package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/garamsh/mvmd/lib/nodeapi"
)

// AnnotationWakePorts is the Pod annotation that names the node ports the
// node agent serves for the Pod's VM, as comma-separated nodePort:guestPort
// pairs such as "30080:8080". A connection to a node port wakes the VM if it
// sleeps and is then passed to the guest port (ADR 0189).
const AnnotationWakePorts = "sandbox.garam.sh/wake-ports"

// wakeTimeout bounds the wake and the dial a connection waits for.
const wakeTimeout = 30 * time.Second

// DefaultWakeInterval is how often the WakeProxy looks at the node's Pods
// for the ports to serve.
const DefaultWakeInterval = 5 * time.Second

// wakePort is one nodePort:guestPort pair.
type wakePort struct {
	node, guest int
}

// parseWakePorts reads AnnotationWakePorts' value.
func parseWakePorts(value string) ([]wakePort, error) {
	var ports []wakePort
	for pair := range strings.SplitSeq(value, ",") {
		nodePort, guestPort, ok := strings.Cut(strings.TrimSpace(pair), ":")
		n, nErr := strconv.Atoi(nodePort)
		g, gErr := strconv.Atoi(guestPort)
		if !ok || nErr != nil || gErr != nil || n < 1 || n > 65535 || g < 1 || g > 65535 {
			return nil, fmt.Errorf("%q is not nodePort:guestPort", pair)
		}
		ports = append(ports, wakePort{node: n, guest: g})
	}
	return ports, nil
}

// wakeTarget is what one node port serves: a guest port of a Sandbox's VM,
// for the Pod of uid.
type wakeTarget struct {
	sandbox nodeapi.Sandbox
	uid     string
	guest   int
}

// WakeProxy serves the node ports each Pod's AnnotationWakePorts names: it
// holds each connection while it wakes the Pod's VM, then passes it to the
// guest port at the VM's address. A connection is a use of the VM while it
// is open, so the IdlePauser leaves the VM running.
type WakeProxy struct {
	shim     *Shim
	pods     PodReader
	host     string
	interval time.Duration
	log      *slog.Logger

	// ports holds, by Pod uid, the ports its annotation names, read once.
	ports map[string][]wakePort
	// serving holds, by node port, the listener and what it serves.
	serving map[int]*wakeListener
	conns   sync.WaitGroup
}

type wakeListener struct {
	target wakeTarget
	lis    net.Listener
}

// NewWakeProxy answers a WakeProxy over shim's VMs, listening on host (empty
// for every address of the node) and reading each Pod's annotation through
// pods. interval zero is DefaultWakeInterval.
func NewWakeProxy(shim *Shim, pods PodReader, host string, interval time.Duration, log *slog.Logger) *WakeProxy {
	if interval == 0 {
		interval = DefaultWakeInterval
	}
	return &WakeProxy{shim: shim, pods: pods, host: host, interval: interval, log: log, ports: map[string][]wakePort{}, serving: map[int]*wakeListener{}}
}

// Run serves the node ports until ctx ends, then closes them and waits for
// the connections passed on to end.
func (p *WakeProxy) Run(ctx context.Context) {
	tick := time.NewTicker(p.interval)
	defer tick.Stop()
	for {
		p.sync(ctx)
		select {
		case <-ctx.Done():
			for port, l := range p.serving {
				_ = l.lis.Close()
				delete(p.serving, port)
			}
			p.conns.Wait()
			return
		case <-tick.C:
		}
	}
}

// sync listens on the node ports the held Pods name and closes the rest.
func (p *WakeProxy) sync(ctx context.Context) {
	want := map[int]wakeTarget{}
	named := map[int][]wakeTarget{}
	held := p.shim.heldVMs()
	uids := map[string]bool{}
	for _, sandbox := range slices.SortedFunc(maps.Keys(held), compareSandbox) {
		h := held[sandbox]
		uids[h.podUID] = true
		if h.stopped {
			continue
		}
		ports, err := p.portsOf(ctx, sandbox, h.podUID)
		if err != nil {
			p.log.Warn("wake ports of the Pod", "namespace", sandbox.Namespace, "name", sandbox.Name, "error", err)
			continue
		}
		for _, port := range ports {
			named[port.node] = append(named[port.node], wakeTarget{sandbox: sandbox, uid: h.podUID, guest: port.guest})
		}
	}
	// A port named by two Pods stays with the one it serves while that one
	// still names it, so a Pod come later takes no port from another;
	// among Pods naming a port not served, the first by namespace and name
	// takes it.
	for port, targets := range named {
		keeper := targets[0]
		if l, ok := p.serving[port]; ok && slices.Contains(targets, l.target) {
			keeper = l.target
		}
		want[port] = keeper
		for _, other := range targets {
			if other != keeper {
				p.log.Warn("a node port is named by two Pods; the Pod it serves keeps it", "port", port,
					"namespace", other.sandbox.Namespace, "name", other.sandbox.Name, "kept_by", keeper.sandbox.Namespace+"/"+keeper.sandbox.Name)
			}
		}
	}
	maps.DeleteFunc(p.ports, func(uid string, _ []wakePort) bool { return !uids[uid] })
	for port, l := range p.serving {
		if target, ok := want[port]; !ok || target != l.target {
			_ = l.lis.Close()
			delete(p.serving, port)
		}
	}
	for _, port := range slices.Sorted(maps.Keys(want)) {
		if _, ok := p.serving[port]; ok {
			continue
		}
		lis, err := net.Listen("tcp", net.JoinHostPort(p.host, strconv.Itoa(port)))
		if err != nil {
			p.log.Warn("listen on a wake port", "port", port, "error", err)
			continue
		}
		l := &wakeListener{target: want[port], lis: lis}
		p.serving[port] = l
		go p.accept(ctx, l)
	}
}

// portsOf answers the ports a Pod's annotation names, reading the Pod once
// per uid.
func (p *WakeProxy) portsOf(ctx context.Context, sandbox nodeapi.Sandbox, uid string) ([]wakePort, error) {
	if ports, ok := p.ports[uid]; ok {
		return ports, nil
	}
	pod, err := p.pods.Pod(ctx, sandbox.Namespace, sandbox.Name)
	if err != nil {
		return nil, err
	}
	if pod.UID != uid {
		return nil, fmt.Errorf("the API server holds Pod %s, not %s", pod.UID, uid)
	}
	var ports []wakePort
	if value, ok := pod.Annotations[AnnotationWakePorts]; ok {
		if ports, err = parseWakePorts(value); err != nil {
			return nil, fmt.Errorf("%s: %w", AnnotationWakePorts, err)
		}
	}
	p.ports[uid] = ports
	return ports, nil
}

// accept passes each connection l takes on, until l is closed.
func (p *WakeProxy) accept(ctx context.Context, l *wakeListener) {
	for {
		conn, err := l.lis.Accept()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				p.log.Warn("accept on a wake port", "address", l.lis.Addr().String(), "error", err)
			}
			return
		}
		p.conns.Go(func() { p.pass(ctx, conn, l.target) })
	}
}

// pass wakes target's VM, dials its guest port and copies both ways until
// both sides end. A connection whose VM cannot be woken or reached is closed.
func (p *WakeProxy) pass(ctx context.Context, conn net.Conn, target wakeTarget) {
	defer conn.Close()
	v, uid := p.shim.vmOf(target.sandbox)
	if v == nil || uid != target.uid {
		return
	}
	defer v.sleep.use(v.key)()
	wakeCtx, cancel := context.WithTimeout(ctx, wakeTimeout)
	defer cancel()
	m, err := wakeVM(wakeCtx, v)
	if err != nil {
		p.log.Warn("wake the VM for a connection", "namespace", target.sandbox.Namespace, "name", target.sandbox.Name, "error", err)
		return
	}
	addr, err := guestAddress(m.GetAddresses())
	if err != nil {
		p.log.Warn("reach the VM for a connection", "namespace", target.sandbox.Namespace, "name", target.sandbox.Name, "error", err)
		return
	}
	var d net.Dialer
	guest, err := d.DialContext(wakeCtx, "tcp", net.JoinHostPort(addr.String(), strconv.Itoa(target.guest)))
	if err != nil {
		p.log.Info("dial the guest port", "namespace", target.sandbox.Namespace, "name", target.sandbox.Name, "port", target.guest, "error", err)
		return
	}
	defer guest.Close()
	// The node agent's end closes what is still passed on.
	defer context.AfterFunc(ctx, func() { _ = conn.Close(); _ = guest.Close() })()
	var copies sync.WaitGroup
	copies.Go(func() { copyClosing(guest, conn) })
	copyClosing(conn, guest)
	copies.Wait()
}

// copyClosing copies from src to dst and then closes dst's writing half, so
// the far side sees the end of what src sent.
func copyClosing(dst, src net.Conn) {
	_, _ = io.Copy(dst, src)
	if cw, ok := dst.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = dst.Close()
}

// guestAddress answers the VM's first address, given bare or as a prefix.
func guestAddress(addresses []string) (netip.Addr, error) {
	for _, a := range addresses {
		if prefix, err := netip.ParsePrefix(a); err == nil {
			return prefix.Addr(), nil
		}
		if addr, err := netip.ParseAddr(a); err == nil {
			return addr, nil
		}
	}
	return netip.Addr{}, fmt.Errorf("the VM has no address (%q)", addresses)
}
