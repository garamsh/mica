package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/garamsh/mica/lib/nodeapi"
)

// AnnotationExposedPorts is the Sandbox annotation that records the guest
// ports the node API passes requests to, as a JSON array of port numbers
// such as [5173,8080] (ADR 0166). The node agent writes it and, after a
// restart or for a Pod made again, reads it back.
const AnnotationExposedPorts = "sandbox.garam.sh/exposed-ports"

// maxPortWrites bounds the attempts at one change of the annotation against
// a Sandbox that changes under each.
const maxPortWrites = 5

// PortOptions is how the node API serves the port calls: Book records the
// exposed ports on each Sandbox, nil refusing every port call as
// ports-unavailable; URLs makes their preview URLs.
type PortOptions struct {
	Book *PortBook
	URLs nodeapi.URLTemplate
}

// errPortsRecord is an annotation that does not hold a list of ports.
var errPortsRecord = errors.New("the exposed ports annotation is not a JSON array of ports")

// PortBook keeps, by Pod uid, the ports each Sandbox exposes and the
// Sandbox's uid, as AnnotationExposedPorts records them: read from the API
// server at a Pod's first port call and written there at each change, so a
// proxied request costs no read. A change is made against the resource
// version read, so it never drops another writer's.
type PortBook struct {
	sandboxes SandboxWriter

	// change serializes the changes, so two on one Sandbox do not race each
	// other's write.
	change sync.Mutex
	mu     sync.Mutex
	known  map[string]exposure
}

// exposure is what a Sandbox's annotation records, and the Sandbox's uid.
type exposure struct {
	sandboxUID string
	ports      []int
}

// NewPortBook answers a PortBook that reads and writes the annotation through
// sandboxes.
func NewPortBook(sandboxes SandboxWriter) *PortBook {
	return &PortBook{sandboxes: sandboxes, known: map[string]exposure{}}
}

// parseExposedPorts reads AnnotationExposedPorts' value, answering its ports
// lowest first, each once.
func parseExposedPorts(value string) ([]int, error) {
	var ports []int
	if err := json.Unmarshal([]byte(value), &ports); err != nil {
		return nil, fmt.Errorf("%w: %v", errPortsRecord, err)
	}
	for _, p := range ports {
		if p < 1 || p > 65535 {
			return nil, fmt.Errorf("%w: %d is not a port", errPortsRecord, p)
		}
	}
	slices.Sort(ports)
	return slices.Compact(ports), nil
}

func exposureOf(obj SandboxObject) (exposure, error) {
	e := exposure{sandboxUID: obj.UID}
	if value, ok := obj.Annotations[AnnotationExposedPorts]; ok {
		ports, err := parseExposedPorts(value)
		if err != nil {
			return exposure{}, err
		}
		e.ports = ports
	}
	return e, nil
}

func (b *PortBook) remember(podUID string, e exposure) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.known) >= maxCheckedPods {
		clear(b.known)
	}
	b.known[podUID] = e
}

// exposed answers what the Sandbox of the Pod of podUID exposes, read from the
// API server once per Pod uid. The read is made as a change is, one at a
// time, so a change made while it runs is not overwritten by what it read
// before.
func (b *PortBook) exposed(ctx context.Context, sandbox nodeapi.Sandbox, podUID string) (exposure, error) {
	if e, ok := b.lookup(podUID); ok {
		return e, nil
	}
	b.change.Lock()
	defer b.change.Unlock()
	if e, ok := b.lookup(podUID); ok {
		return e, nil
	}
	obj, err := b.sandboxes.Sandbox(ctx, sandbox)
	if err != nil {
		return exposure{}, err
	}
	e, err := exposureOf(obj)
	if err != nil {
		return exposure{}, err
	}
	b.remember(podUID, e)
	return e, nil
}

func (b *PortBook) lookup(podUID string) (exposure, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	e, ok := b.known[podUID]
	return e, ok
}

// set exposes port on the Sandbox, or closes it when open is false, and
// answers what the Sandbox exposes then. A port already as asked writes
// nothing; the annotation is taken off once no port is left.
func (b *PortBook) set(ctx context.Context, sandbox nodeapi.Sandbox, podUID string, port int, open bool) (exposure, error) {
	b.change.Lock()
	defer b.change.Unlock()
	for range maxPortWrites {
		obj, err := b.sandboxes.Sandbox(ctx, sandbox)
		if err != nil {
			return exposure{}, err
		}
		e, err := exposureOf(obj)
		if err != nil {
			return exposure{}, err
		}
		i, has := slices.BinarySearch(e.ports, port)
		if has == open {
			b.remember(podUID, e)
			return e, nil
		}
		if open {
			e.ports = slices.Insert(e.ports, i, port)
		} else {
			e.ports = slices.Delete(e.ports, i, i+1)
		}
		var value *string
		if len(e.ports) > 0 {
			v, _ := json.Marshal(e.ports)
			s := string(v)
			value = &s
		}
		_, err = b.sandboxes.SetAnnotation(ctx, sandbox, obj.ResourceVersion, AnnotationExposedPorts, value)
		if errors.Is(err, ErrSandboxConflict) {
			continue
		}
		if err != nil {
			return exposure{}, err
		}
		b.remember(podUID, e)
		return e, nil
	}
	return exposure{}, fmt.Errorf("the Sandbox changed under each of %d writes", maxPortWrites)
}

// exposedPort answers port as the node API states it, with its URL.
func (a *NodeAPI) exposedPort(e exposure, port int) nodeapi.ExposedPort {
	return nodeapi.ExposedPort{Port: port, URL: a.ports.URLs.URL(port, e.sandboxUID)}
}

// writePortsProblem writes the problem a failed read or write of the exposed
// ports answers. The API server's error is logged, not answered.
func (a *NodeAPI) writePortsProblem(w http.ResponseWriter, t *callTarget, err error) {
	name, detail := nodeapi.ProblemPortsUnavailable, "the Sandbox could not be read or written at the API server"
	switch {
	case errors.Is(err, ErrSandboxNotFound):
		name, detail = nodeapi.ProblemSandboxNotFound, fmt.Sprintf("the API server holds no Sandbox %s/%s", t.sandbox.Namespace, t.sandbox.Name)
	case errors.Is(err, errPortsRecord):
		detail = fmt.Sprintf("%s on the Sandbox: %v", AnnotationExposedPorts, err)
	default:
		a.log.Warn("node API exposed ports", "request_id", t.id, "namespace", t.sandbox.Namespace, "name", t.sandbox.Name, "error", err)
	}
	nodeapi.WriteProblem(w, nodeapi.NewProblem(name, detail, t.id), false)
}

// book answers the PortBook, or writes ports-unavailable when the node API
// has none.
func (a *NodeAPI) book(w http.ResponseWriter, t *callTarget) *PortBook {
	if a.ports.Book == nil {
		nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemPortsUnavailable, "the node agent reaches no API server to record exposed ports on", t.id), false)
	}
	return a.ports.Book
}

// exposePort records the port as exposed on the Sandbox and answers it with
// its URL; a port exposed already is answered the same.
func (a *NodeAPI) exposePort(w http.ResponseWriter, r *http.Request, t *callTarget) {
	book := a.book(w, t)
	if book == nil {
		return
	}
	e, err := book.set(r.Context(), t.sandbox, t.podUID, t.port, true)
	if err != nil {
		a.writePortsProblem(w, t, err)
		return
	}
	writeJSON(w, a.exposedPort(e, t.port))
}

// listPorts answers the Sandbox's exposed ports, lowest first.
func (a *NodeAPI) listPorts(w http.ResponseWriter, r *http.Request, t *callTarget) {
	book := a.book(w, t)
	if book == nil {
		return
	}
	e, err := book.exposed(r.Context(), t.sandbox, t.podUID)
	if err != nil {
		a.writePortsProblem(w, t, err)
		return
	}
	list := nodeapi.PortList{Ports: make([]nodeapi.ExposedPort, 0, len(e.ports))}
	for _, p := range e.ports {
		list.Ports = append(list.Ports, a.exposedPort(e, p))
	}
	writeJSON(w, list)
}

// closePort takes the port off the Sandbox's exposed ports; a port not
// exposed is answered the same, with no content.
func (a *NodeAPI) closePort(w http.ResponseWriter, r *http.Request, t *callTarget) {
	book := a.book(w, t)
	if book == nil {
		return
	}
	if _, err := book.set(r.Context(), t.sandbox, t.podUID, t.port, false); err != nil {
		a.writePortsProblem(w, t, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// forwardedHeaders are the caller's headers about the request it passes on,
// such as the preview host, which reach the guest as the caller sent them.
var forwardedHeaders = []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"}

// newGuestTransport answers the transport proxied requests go to guest ports
// on: no proxy from the environment, a dial that carries the client mark
// (ADR 0200) and is bounded as a wake-port connection's, and no time limit
// on an answer, which a long poll or a stream may take. A dial that cannot
// be marked is refused and logged through log.
func newGuestTransport(log *slog.Logger) *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			return dialMarked(ctx, log, net.Dialer{Timeout: wakeTimeout}, address)
		},
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     90 * time.Second,
	}
}

// proxyPort passes the request to the exposed guest port, waking the VM
// first, as the path after "proxy" with the request's query. The caller's
// Authorization and Proxy-Authorization headers, which carry its node API
// credential, never reach the guest; a WebSocket's upgrade is passed on and
// the connection copied both ways until it ends.
func (a *NodeAPI) proxyPort(w http.ResponseWriter, r *http.Request, t *callTarget) {
	book := a.book(w, t)
	if book == nil {
		return
	}
	e, err := book.exposed(r.Context(), t.sandbox, t.podUID)
	if err != nil {
		a.writePortsProblem(w, t, err)
		return
	}
	if _, ok := slices.BinarySearch(e.ports, t.port); !ok {
		nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemPortNotExposed, fmt.Sprintf("port %d of %s/%s is not exposed", t.port, t.sandbox.Namespace, t.sandbox.Name), t.id), false)
		return
	}
	rawPath, path, err := guestRequestPath(r, t)
	if err != nil {
		nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemInvalidRequest, err.Error(), t.id), false)
		return
	}
	wakeCtx, cancel := context.WithTimeout(r.Context(), wakeTimeout)
	m, err := wakeVM(wakeCtx, t.vm)
	cancel()
	if err != nil {
		writeSleepProblem(w, t.id, err)
		return
	}
	addr, err := guestAddress(m.GetAddresses())
	if err != nil {
		nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemPortUnreachable, err.Error(), t.id), false)
		return
	}
	host := net.JoinHostPort(addr.String(), strconv.Itoa(t.port))
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host = "http", host
			pr.Out.URL.Path, pr.Out.URL.RawPath = path, rawPath
			pr.Out.URL.RawQuery = pr.In.URL.RawQuery
			pr.Out.Host = ""
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("DPoP")
			pr.Out.Header.Del("Proxy-Authorization")
			for _, h := range forwardedHeaders {
				if v, ok := pr.In.Header[h]; ok {
					pr.Out.Header[h] = v
				}
			}
		},
		Transport: a.guest,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			a.log.Info("node API proxy to a guest port", "request_id", t.id, "port", t.port, "error", err)
			nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemPortUnreachable, fmt.Sprintf("port %d of %s/%s did not take the request", t.port, t.sandbox.Namespace, t.sandbox.Name), t.id), false)
		},
	}
	proxy.ServeHTTP(w, r)
}

// guestRequestPath answers the path a proxied request has in the guest, as
// sent and decoded: what follows ".../ports/<port>/proxy" in the request's
// path, which starts with "/".
func guestRequestPath(r *http.Request, t *callTarget) (string, string, error) {
	prefix := "/v1/namespaces/" + t.sandbox.Namespace + "/sandboxes/" + t.sandbox.Name + "/ports/" + strconv.Itoa(t.port) + "/proxy"
	rest, ok := strings.CutPrefix(r.URL.EscapedPath(), prefix)
	if !ok || !strings.HasPrefix(rest, "/") {
		return "", "", fmt.Errorf("the path %q does not follow %s/", r.URL.EscapedPath(), prefix)
	}
	path, err := url.PathUnescape(rest)
	if err != nil {
		return "", "", fmt.Errorf("the guest path %q is not escaped well: %w", rest, err)
	}
	return rest, path, nil
}
