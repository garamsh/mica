package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strings"

	"github.com/garamsh/mvmd/host/internal/api"
	"github.com/garamsh/mvmd/host/internal/machines"
	"github.com/garamsh/mvmd/lib/identity"
)

// singleHostConfig is single-host mode's (naru ADR 0146): hostd serves the Machine API for the
// Machines of its own host, with no orch.
type singleHostConfig struct {
	zone, addr, records, signerSocket string
	aliasDomains                      aliasDomains
	routes                            bool
	// callerOnly is --machine-caller-only, which makes every service's routes its caller's alone.
	callerOnly bool
	// gateway is --machine-gateway, which each Machine admits at its services' ports.
	gateway netip.Addr
	// forbidden is --forbidden-prefix, which a create's egress rule may not overlap (ADR 0088).
	forbidden []netip.Prefix
	// egress is hostd's egress component, nil without --machine-gateway.
	egress machines.Egress
}

// aliasDomains are the repeated --machine-alias-domain caller=domain, by caller.
type aliasDomains map[string][]string

func (a aliasDomains) String() string { return fmt.Sprint(map[string][]string(a)) }

func (a aliasDomains) Set(v string) error {
	caller, domain, ok := strings.Cut(v, "=")
	if !ok || caller == "" || domain == "" {
		return fmt.Errorf("%q is not caller=domain", v)
	}
	a[caller] = append(a[caller], domain)
	return nil
}

// checkSingleHost refuses single-host mode where it cannot run: beside an orch, which a single host
// has none of, without a revocation list to check its callers against, and beside a proxy with no
// gateway, the one source a Machine admits at its services' ports (ADR 0082).
func checkSingleHost(orchURL string, revocations *identity.RevocationList, proxy bool, gateway netip.Addr) error {
	switch {
	case orchURL != "":
		return errors.New("--machine-zone serves the Machine API on a single host, which has no orch: drop --orch-url")
	case revocations == nil:
		return errors.New("--machine-zone checks its callers against the signer's revocation list: give --revocation-public-key and --revocation-signer-socket")
	case proxy && !gateway.IsValid():
		return errors.New("--machine-zone admits the host's proxy to the Machines' services by the gateway of their network: give --machine-gateway")
	}
	return nil
}

// checkCallerOnly refuses --machine-caller-only outside single-host mode, where orch decides each
// route and the flag would change nothing.
func checkCallerOnly(zone string, callerOnly bool) error {
	if callerOnly && zone == "" {
		return errors.New("--machine-caller-only is single-host mode's: give --machine-zone")
	}
	return nil
}

// serveMachineAPI serves the Machine API over the host's own code and runs its reconciler, until
// ctx ends.
func serveMachineAPI(ctx context.Context, c singleHostConfig, host *api.Server, conf *tls.Config, revocations *identity.RevocationList, log *slog.Logger) error {
	m, err := machines.New(machines.Options{
		Zone: c.zone, File: c.records, Host: host.Local(), Signer: machines.NewSignerSocket(c.signerSocket), Revocations: revocations,
		AliasDomains: c.aliasDomains, Routes: c.routes, CallerOnly: c.callerOnly, Gateway: c.gateway, Forbidden: c.forbidden, Egress: c.egress, Log: log.With("component", "machines"),
	})
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", c.addr)
	if err != nil {
		return err
	}
	go m.Run(ctx)
	log.Info("serving the Machine API in single-host mode", "addr", c.addr, "zone", c.zone)
	return m.Serve(ctx, ln, machines.TLSConfig(conf))
}
