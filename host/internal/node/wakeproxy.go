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
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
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

// PortRange is the node ports from First to Last, both included.
type PortRange struct {
	First, Last int
}

// DefaultWakePorts is the node ports wake ports are chosen from unless the
// operator sets another range: Kubernetes' NodePort range.
var DefaultWakePorts = PortRange{First: 30000, Last: 32767}

// ParsePortRange reads a range written first-last, such as "30000-32767".
func ParsePortRange(value string) (PortRange, error) {
	first, last, ok := strings.Cut(value, "-")
	f, fErr := strconv.Atoi(first)
	l, lErr := strconv.Atoi(last)
	if !ok || fErr != nil || lErr != nil || f < 1 || l > 65535 || f > l {
		return PortRange{}, fmt.Errorf("%q is not a port range first-last such as %s", value, DefaultWakePorts)
	}
	return PortRange{First: f, Last: l}, nil
}

// String writes the range as ParsePortRange reads it.
func (r PortRange) String() string {
	return fmt.Sprintf("%d-%d", r.First, r.Last)
}

// wakePort is one nodePort:guestPort pair.
type wakePort struct {
	node, guest int
}

// parseWakePorts reads AnnotationWakePorts' value, whose node ports are all
// of allowed.
func parseWakePorts(value string, allowed PortRange) ([]wakePort, error) {
	var ports []wakePort
	for pair := range strings.SplitSeq(value, ",") {
		nodePort, guestPort, ok := strings.Cut(strings.TrimSpace(pair), ":")
		n, nErr := strconv.Atoi(nodePort)
		g, gErr := strconv.Atoi(guestPort)
		if !ok || nErr != nil || gErr != nil || n < 1 || n > 65535 || g < 1 || g > 65535 {
			return nil, fmt.Errorf("%q is not nodePort:guestPort", pair)
		}
		if n < allowed.First || n > allowed.Last {
			return nil, fmt.Errorf("node port %d is outside %s, the range wake ports are chosen from", n, allowed)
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

// podPorts is what the node agent serves of one Pod: the node ports its
// annotation names and the TCP ports its containers declare.
type podPorts struct {
	wake      []wakePort
	container []int
}

// forwardKey is one declared port of one Pod.
type forwardKey struct {
	uid  string
	port int
}

// WakeProxy serves the node ports each Pod's AnnotationWakePorts names, and
// each TCP port a Pod's containers declare on 127.0.0.1 in the Pod's network
// namespace, where the CRI plugin's port-forward dials it: it holds each
// connection while it wakes the Pod's VM, then passes it to the guest port at
// the VM's address. A connection is a use of the VM while it is open, so the
// IdlePauser leaves the VM running.
type WakeProxy struct {
	shim     *Shim
	pods     PodReader
	host     string
	hostRoot string
	interval time.Duration
	log      *slog.Logger
	// allowed is the node ports a Pod's wake ports are chosen from.
	allowed PortRange
	// listenIn listens on an address in the network namespace at a path.
	listenIn func(path, address string) (net.Listener, error)
	// dialGuest dials a port of a VM, marked as the client's own connection.
	dialGuest func(ctx context.Context, address string) (net.Conn, error)

	// ports holds, by Pod uid, the ports it names, read once.
	ports map[string]podPorts
	// serving holds, by node port, the listener and what it serves.
	serving map[int]*wakeListener
	// forwarding holds, by Pod and declared port, the listener in the Pod's
	// network namespace.
	forwarding map[forwardKey]*wakeListener
	conns      sync.WaitGroup
}

type wakeListener struct {
	target wakeTarget
	lis    net.Listener
}

// NewWakeProxy answers a WakeProxy over shim's VMs, listening on host (empty
// for every address of the node), reading each Pod through pods and finding
// a Pod's network namespace under hostRoot, where the host's root file
// system is. It serves a Pod's wake ports when their node ports are all of
// allowed. interval zero is DefaultWakeInterval.
func NewWakeProxy(shim *Shim, pods PodReader, host, hostRoot string, allowed PortRange, interval time.Duration, log *slog.Logger) *WakeProxy {
	if interval == 0 {
		interval = DefaultWakeInterval
	}
	p := &WakeProxy{
		shim: shim, pods: pods, host: host, hostRoot: hostRoot, allowed: allowed, interval: interval, log: log, listenIn: listenInNetNS,
		ports: map[string]podPorts{}, serving: map[int]*wakeListener{}, forwarding: map[forwardKey]*wakeListener{},
	}
	p.dialGuest = func(ctx context.Context, address string) (net.Conn, error) {
		return dialMarked(ctx, log, net.Dialer{}, address)
	}
	return p
}

// dialMarked dials address with the runtime's client mark on the socket, so
// the node's rules admit the connection to the VM ahead of its ingress
// policy (ADR 0200), which admits nothing the node agent's Pods declare. A
// mark that cannot be set, as by a node agent without CAP_NET_ADMIN, refuses
// the connection and is logged as an error through log: unmarked, it would be
// dropped at the VM's tap and look like a guest that does not answer. It
// serves every dial the node agent makes to a VM: a wake port, a port-forward
// and the node API's port proxy.
func dialMarked(ctx context.Context, log *slog.Logger, d net.Dialer, address string) (net.Conn, error) {
	d.Control = func(_, _ string, rc syscall.RawConn) error {
		var markErr error
		if err := rc.Control(func(fd uintptr) {
			markErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_MARK, int(v1alpha2.ClientConnectionMark))
		}); err != nil {
			return err
		}
		if markErr != nil {
			log.Error("mark the connection to the VM: the node agent needs CAP_NET_ADMIN, and the connection is refused", "address", address, "error", markErr)
			return fmt.Errorf("set the client mark: %w", markErr)
		}
		return nil
	}
	return d.DialContext(ctx, "tcp", address)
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
			for key, l := range p.forwarding {
				_ = l.lis.Close()
				delete(p.forwarding, key)
			}
			p.conns.Wait()
			return
		case <-tick.C:
		}
	}
}

// sync listens on the node ports the held Pods name and on their declared
// ports, and closes the rest.
func (p *WakeProxy) sync(ctx context.Context) {
	want := map[int]wakeTarget{}
	named := map[int][]wakeTarget{}
	forward := map[forwardKey]wakeTarget{}
	netns := map[string]string{}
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
		for _, port := range ports.wake {
			named[port.node] = append(named[port.node], wakeTarget{sandbox: sandbox, uid: h.podUID, guest: port.guest})
		}
		if h.netns == "" {
			continue
		}
		netns[h.podUID] = h.netns
		for _, port := range ports.container {
			forward[forwardKey{h.podUID, port}] = wakeTarget{sandbox: sandbox, uid: h.podUID, guest: port}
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
	maps.DeleteFunc(p.ports, func(uid string, _ podPorts) bool { return !uids[uid] })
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
	p.syncForwarded(ctx, forward, netns)
}

// syncForwarded listens on 127.0.0.1 at each port of forward in its Pod's
// network namespace, netns by Pod uid, and closes the rest. The CRI plugin
// serves a Pod's port-forward by dialing localhost at the port in that
// namespace, which the Pod's VM is not in.
func (p *WakeProxy) syncForwarded(ctx context.Context, forward map[forwardKey]wakeTarget, netns map[string]string) {
	for key, l := range p.forwarding {
		if target, ok := forward[key]; !ok || target != l.target {
			_ = l.lis.Close()
			delete(p.forwarding, key)
		}
	}
	for key, target := range forward {
		if _, ok := p.forwarding[key]; ok {
			continue
		}
		path, err := inHostRoot(p.hostRoot, netns[key.uid])
		if err == nil {
			var lis net.Listener
			if lis, err = p.listenIn(path, net.JoinHostPort("127.0.0.1", strconv.Itoa(key.port))); err == nil {
				l := &wakeListener{target: target, lis: lis}
				p.forwarding[key] = l
				go p.accept(ctx, l)
				continue
			}
		}
		p.log.Warn("listen on a declared port in the Pod's network namespace", "namespace", target.sandbox.Namespace, "name", target.sandbox.Name,
			"port", key.port, "netns", netns[key.uid], "error", err)
	}
}

// portsOf answers the ports a Pod's annotation names and the TCP ports its
// containers declare, reading the Pod once per uid.
func (p *WakeProxy) portsOf(ctx context.Context, sandbox nodeapi.Sandbox, uid string) (podPorts, error) {
	if ports, ok := p.ports[uid]; ok {
		return ports, nil
	}
	pod, err := p.pods.Pod(ctx, sandbox.Namespace, sandbox.Name)
	if err != nil {
		return podPorts{}, err
	}
	if pod.UID != uid {
		return podPorts{}, fmt.Errorf("the API server holds Pod %s, not %s", pod.UID, uid)
	}
	var ports podPorts
	if value, ok := pod.Annotations[AnnotationWakePorts]; ok {
		if ports.wake, err = parseWakePorts(value, p.allowed); err != nil {
			return podPorts{}, fmt.Errorf("%s: %w", AnnotationWakePorts, err)
		}
	}
	for _, c := range slices.Concat(pod.Spec.InitContainers, pod.Spec.Containers) {
		for _, port := range c.Ports {
			if port.Protocol == "" || port.Protocol == corev1.ProtocolTCP {
				ports.container = append(ports.container, int(port.ContainerPort))
			}
		}
	}
	slices.Sort(ports.container)
	ports.container = slices.Compact(ports.container)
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
	guest, err := p.dialGuest(wakeCtx, net.JoinHostPort(addr.String(), strconv.Itoa(target.guest)))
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
