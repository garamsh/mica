package node

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/netip"
	"slices"
	"strings"

	"github.com/garamsh/sluice/egressapi"

	"github.com/garamsh/mica/lib/workspaceapi"
)

// ConnectionCaller owns the app connections' secrets of the gateway's table, apart from
// RouteCaller's, so no connection's name meets a ModelProvider's.
const ConnectionCaller = "connection"

// withoutBoth are the routes that no connection of connections shares its name with: a name that
// is both has nothing put in.
func withoutBoth(routes []string, connections []workspaceapi.EgressConnection) []string {
	return slices.DeleteFunc(slices.Clone(routes), func(name string) bool {
		return slices.ContainsFunc(connections, func(c workspaceapi.EgressConnection) bool { return c.Name == name })
	})
}

// internalOf are the destinations of listed that hosts names as well, by the same name and port,
// a host without a port standing for 443. No wildcard of hosts stands for a name.
func internalOf(listed, hosts []string) []string {
	var out []string
	for _, l := range listed {
		if slices.ContainsFunc(hosts, func(h string) bool { return withPort(h) == l }) {
			out = append(out, l)
		}
	}
	return out
}

func withPort(host string) string {
	if strings.Contains(host, ":") {
		return host
	}
	return host + ":443"
}

// isAddress reports whether host is an IP address with its port.
func isAddress(host string) bool {
	_, err := netip.ParseAddrPort(host)
	return err == nil
}

// connectionSecret answers c as a secret of the gateway's table, or why the gateway does not take
// it. Its name is made of all it says, so two policies that declare one connection alike share
// the secret and two that declare it with different hosts or paths never do.
func connectionSecret(c workspaceapi.EgressConnection) (egressapi.Secret, error) {
	said, err := json.Marshal(c)
	if err != nil {
		return egressapi.Secret{}, err
	}
	sum := sha256.Sum256(said)
	s := egressapi.Secret{
		SecretRef: egressapi.SecretRef{Caller: ConnectionCaller, Name: "c-" + hex.EncodeToString(sum[:16])},
		Hosts:     slices.Clone(c.Hosts), PathPrefix: c.PathPrefix,
		Provider: egressapi.ProviderBroker, Connection: c.Name,
	}
	if _, err := (egressapi.Table{Secrets: []egressapi.Secret{s}}).Check(); err != nil {
		return egressapi.Secret{}, err
	}
	return s, nil
}

// bindConnections lets w reach the hosts of spec's connections and, where w is a container or has the
// Sandbox and principal the token broker asks for, binds each connection by its placeholder, marking its
// secret in connected. A connection the gateway does not take is left out, and so is one that
// would pass the gateway's bounds on a workspace's hosts or bindings, since a table past them is
// refused whole.
func (e *Egress) bindConnections(w *egressapi.Workspace, spec workspaceapi.EgressPolicySpec, connected map[string]egressapi.Secret) {
	for _, c := range spec.Connections {
		s, err := connectionSecret(c)
		if err != nil {
			e.log.Warn("a connection of an EgressPolicy is refused", "workspace", w.ID, "connection", c.Name, "error", err)
			continue
		}
		hosts := slices.Clone(w.Hosts)
		for _, h := range s.Hosts {
			if !slices.Contains(hosts, h) && (e.addressed || !isAddress(h)) {
				hosts = append(hosts, h)
			}
		}
		if len(hosts) > egressapi.MaxHosts {
			e.log.Warn("a connection's hosts would pass the gateway's bound: the workspace takes none of them", "workspace", w.ID, "connection", c.Name, "max", egressapi.MaxHosts)
			continue
		}
		w.Hosts = hosts
		if !e.addressed && slices.ContainsFunc(s.Hosts, isAddress) {
			e.log.Warn("a connection names an address, which the gateway on this node takes from release "+addressesSince+": it is not bound", "workspace", w.ID, "connection", c.Name)
			continue
		}
		known := w.Container != nil || w.Sandbox != nil && w.Principal != ""
		if slices.Contains(spec.Routes, c.Name) || !known {
			continue
		}
		if len(w.Bindings) >= egressapi.MaxBindings {
			e.log.Warn("a workspace binds as many placeholders as the gateway takes: a connection is not bound", "workspace", w.ID, "connection", c.Name, "max", egressapi.MaxBindings)
			continue
		}
		w.Bindings = append(w.Bindings, egressapi.Binding{Placeholder: workspaceapi.RoutePlaceholder(c.Name), Secret: s.SecretRef})
		connected[s.Name] = s
	}
}
