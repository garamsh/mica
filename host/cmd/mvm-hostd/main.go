// Command mvm-hostd is the host API of a Node (docs/architecture/naru/host.md): it creates, reads and
// destroys microVMs through mvmd's local runtime API, and keeps mvmd's fencing deadline armed. With
// --join it is the installer's enrollment agent instead and serves nothing.
package main

import (
	"context"
	"crypto/ed25519"
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"syscall"
	"time"

	"github.com/garamsh/mvmd/host/internal/api"
	hostegress "github.com/garamsh/mvmd/host/internal/egress"
	"github.com/garamsh/mvmd/host/internal/egresslimit"
	"github.com/garamsh/mvmd/host/internal/enroll"
	"github.com/garamsh/mvmd/host/internal/fence"
	"github.com/garamsh/mvmd/host/internal/hardware"
	"github.com/garamsh/mvmd/host/internal/mvmd"
	"github.com/garamsh/mvmd/host/internal/network"
	"github.com/garamsh/mvmd/lib/hostapi"
	"github.com/garamsh/mvmd/lib/identity"
	"github.com/garamsh/mvmd/lib/metrics"
	"github.com/garamsh/mvmd/lib/wire"
	"github.com/garamsh/sluice/egressapi"
)

// defaultTapPrefix is the name prefix mvmd gives a microVM's tap device, followed by 11 hex digits,
// which the rules keyed on a tap match.
const defaultTapPrefix = "mvmd"

func main() {
	var (
		listen   = flag.String("listen", "0.0.0.0:7443", "address of the host API")
		cert     = flag.String("cert", "/run/mvm-hostd/tls.crt", "serving certificate")
		key      = flag.String("key", "/run/mvm-hostd/tls.key", "serving key")
		clients  = flag.String("client-ca", "/run/mvm-hostd/client-ca.crt", "CA of the clients' certificates")
		ownPair  = flag.Bool("signer-pair", false, "--cert and --key are the pair the Node's signer issued it and renews (naru ADR 0125): hostd serves them over a stored serving.pem, reads them again when the signer renews them (ADR 0091), and an enrollment's renewal does not replace them")
		admitted = flag.Bool("admitted-pair", false, "the host runs no signer and holds no pair before its admission (ADR 0092): --cert and --key are not read, the host API refuses every handshake until the enrollment with --orch-url delivers the certificate the admission had the signer issue for the host's key, and it then serves that, and each renewal of it; needs --orch-url and not --signer-pair")
		trusted  = flag.String("client-ca-store", "/var/lib/mvm-hostd/client-ca.pem", "where the re-signings of --client-ca's authorities that orch offers are kept, which the host trusts beside --client-ca (naru ADR 0122)")
		hostFile = flag.String("host-file", "/run/mvm-hostd/host.json", "region and labels, written by init from spec.host")
		initFile = flag.String("init-file", "/run/mvm-hostd/init.json", "the version, slot and last upgrade of the naru the host runs, written by init")
		socket   = flag.String("mvmd-socket", "/run/mvmd.sock", "mvmd's runtime API socket")
		gateway  = flag.String("machine-gateway", "", "gateway of the microVMs' network, mvmd's network.ipv4_gateway: written into the seed of an OS-form microVM, admitted at each service's port of a Machine in single-host mode, and the address the host's egress gateway, sluice, listens on, which every image-form microVM on no network leaves through (naru ADR 0081); without it such a create or resume is refused")
		length   = flag.Duration("fence-length", 10*time.Minute, "how long each renewal arms mvmd's fencing deadline")
		interval = flag.Duration("fence-interval", time.Minute, "how often the deadline is renewed")

		orchURL   = flag.String("orch-url", "", "https URL of mvm-orchd; empty turns enrollment off")
		orchCA    = flag.String("orch-ca-sha256", "", "hex SHA-256 of the public key of the authority orch's certificate chains to")
		enrollKey = flag.String("enroll-key-file", "", "file holding the enrollment key")
		joinKey   = flag.String("enroll-key", "", "file holding the enrollment key, for --join (the install seed's)")
		join      = flag.Bool("join", false, "enroll from the install seed, receive the configuration orch built, write it to --join-config and exit; serves no API")
		joinConf  = flag.String("join-config", "/var/lib/mvm-hostd/join/config.yaml", "where --join writes the configuration orch answered with, mode 0600")
		hostKey   = flag.String("host-key", "/var/lib/mvm-hostd/host.key", "the host's own key, generated 0600 on first start; its certificate is written beside it")
		hostID    = flag.String("host-id", "", "the name this host enrolls under (default: the hostname)")
		advertise = flag.String("advertise", "", "address orch lists for this host (default: --listen)")

		revKey      = flag.String("revocation-public-key", "", "PEM public key that verifies the signer's revocation list; empty checks no revocation")
		revMaxAge   = flag.Duration("revocation-max-age", identity.DefaultMaxAge, "how long a revocation list that cannot be refreshed is used before every client is refused")
		revSocket   = flag.String("revocation-signer-socket", "", "the local signer's socket to read the list from; empty fetches it from --orch-url")
		tokenFile   = flag.String("leader-token-file", "/var/lib/mvm-hostd/leader-token", "where the highest leader token orch has sent is kept, so a restart does not forget it")
		revFile     = flag.String("revocation-file", "/var/lib/mvm-hostd/crl.json", "where the last verified list is kept, so a restart within the max age needs no fetch first")
		revSeed     = flag.String("revocation-seed", "", "a signed list delivered with the host's configuration, taken when it is newer than the kept one")
		maintenance = flag.Bool("maintenance", false, "serve only the maintenance report and the reset, for a host whose boot init refused (naru ADR 0082); needs --orch-url, --orch-ca-sha256 and --revocation-public-key")
		maintReason = flag.String("maintenance-reason", "", "why the boot was refused, as init says it, reported by GET /v1/maintenance")
		resetMarker = flag.String("reset-marker", wire.ResetMarker, "the file a reset leaves for init, which carries it out at the next boot")
		signerName  = flag.String("signer-node", "", "the metadata.name of the Node when it runs the signer (spec.signer), whose authorities are on the data disk: a reset of scope all is refused, and of scope data unless --signer-restore holds a restore the signer would take (naru ADR 0129); empty when it runs none")
		signerAuthz = flag.String("signer-restore", "", "the file of spec.signer.restore's authorisation, which init writes; empty when the configuration holds none")
		signerBndl  = flag.String("signer-restore-bundle", "", "the file of spec.signer.restore's bundle, whose SHA-256 the authorisation must name; given with --signer-restore")
		signerUnk   = flag.String("signer-unknown", "", "in maintenance mode, why init cannot tell whether the host runs the signer: a reset of scope data or all is refused (naru ADR 0129)")
		metricsAddr = flag.String("metrics-addr", "", "address that serves /metrics over plain HTTP; empty serves none")

		management = flag.String("management-prefix", "", "prefix of the management plane; set, it turns the virtual networks on")
		tapPrefix  = flag.String("tap-prefix", defaultTapPrefix, "name prefix of the microVMs' tap devices, which mvmd names mvmd and 11 hex digits, for the rules keyed on a tap")
		egress     = flag.String("egress-interface", "", "interface the networks' egress leaves by; empty gives them none")
		tunnel     = flag.String("tunnel", "wg-naru", "name of the WireGuard interface, which hostd creates; empty turns the tunnel off")
		tunnelKey  = flag.String("tunnel-key", "/var/lib/mvm-hostd/wg.key", "the tunnel's private key, generated 0600 on first start")
		netState   = flag.String("networks-state", "/var/lib/mvm-hostd/networks.json", "file the networks, members and peers are kept in across restarts, mode 0600")
		egressFile = flag.String("egress-state", "/var/lib/mvm-hostd/egress.json", "file the egress gateway's workspaces and the hosts of the secrets they bind are kept in across restarts, mode 0600; it holds no secret's value")
		lan        = flag.String("lan-interface", "", "interface the host announces exposed LAN addresses on (naru ADR 0085); empty exposes none; needs --management-prefix")
		tunnelPort = flag.Int("tunnel-port", 51820, "UDP port the tunnel listens on")

		bandwidth      = flag.Uint("machine-bandwidth", defaultBandwidthMbps, "Mbit/s a Machine's packets leave the host at, at most, when its create asks for no rate (ADR 0105); held by the table inet naru, so only with --management-prefix")
		bandwidthMax   = flag.Uint("machine-bandwidth-max", defaultBandwidthMbps, "the most Mbit/s a Machine's create may ask for; a higher one is held to it")
		connections    = flag.Uint("machine-connections", defaultConnections, "connections a Machine holds open at once, at most, through the egress gateway or not, when its create asks for no number (ADR 0105)")
		connectionsMax = flag.Uint("machine-connections-max", defaultConnections, "the most connections a Machine's create may ask for; a higher number is held to it")

		egressWindow    = flag.Duration("egress-window", defaultEgressWindow, "how far back a Machine's dropped tries count toward its stop (ADR 0107); 1m to 24h; only with --management-prefix")
		egressMail      = flag.Uint64("egress-stop-mail-tries", defaultEgressMailTries, "a Machine that sends more packets to a mail port than this in --egress-window is stopped, with the reason egress-limit")
		egressConns     = flag.Uint64("egress-stop-connection-tries", defaultEgressConnectionTries, "a Machine that tries more new connections past its --machine-connections than this in --egress-window is stopped, with the reason egress-limit")
		egressStopsFile = flag.String("egress-stops-state", "/var/lib/mvm-hostd/egress-stops.json", "file the host's stops of Machines for their egress tries are kept in until the microVM is started, made again or deleted, mode 0600")

		proxyHealth = flag.String("proxy-health-addr", "", "the health endpoint of the host's mvm-proxy, which makes the host a candidate for a proxy exposure (naru ADR 0112); empty means the host runs none")
		proxyAge    = flag.Duration("proxy-route-max-age", wire.ProxyRouteMaxAge, "the proxy's --route-max-age, which GET /v1/host reports so orch waits it out before it reuses an address a table named")
		proxyTLS    = flag.Int("proxy-tls-port", 0, "the port of the proxy's TLS listener, which a proxy exposure's 443 is redirected to; needs --proxy-health-addr")

		machineZone    = flag.String("machine-zone", "", "the zone of the Machines' stable names; set, hostd serves the Machine API itself in single-host mode, with no orch (naru ADR 0146)")
		machineAddr    = flag.String("machine-api-addr", "0.0.0.0:"+wire.MachineAPIPort, "address of the Machine API in single-host mode")
		machineRecords = flag.String("machine-records", "/var/lib/mvm-hostd/machines.json", "the file the Machines, snapshots, aliases and event logs are kept in, mode 0600, in single-host mode")
		machineSigner  = flag.String("machine-signer-socket", "/run/mvm-signer/signer.sock", "the host's signer, which registers and renews the callers in single-host mode")
		machineCaller  = flag.Bool("machine-caller-only", false, "in single-host mode, have the proxy forward every service only for its Machine's caller, as if each were callerOnly (ADR 0108)")
	)
	machineAliases := aliasDomains{}
	flag.Var(machineAliases, "machine-alias-domain", "caller=domain: a domain outside the zone the caller may publish aliases in, in single-host mode; repeated")
	var forbidden wire.ForbiddenPrefixes
	flag.Var(&forbidden, "forbidden-prefix", "a prefix no Machine of the host reaches, directly or through the egress gateway, such as the host's LAN, IPv4 or IPv6, masked (ADR 0088); repeated; needs --management-prefix")
	flag.Parse()
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	signer := signerFlags{node: *signerName, restore: *signerAuthz, bundle: *signerBndl, unknown: *signerUnk}
	flag.Visit(func(f *flag.Flag) { signer.nodeSet = signer.nodeSet || f.Name == "signer-node" })

	if *join {
		os.Exit(runJoin(log, joinOptions{orchURL: *orchURL, orchCA: *orchCA, enrollKey: *joinKey, hostKey: *hostKey, config: *joinConf}))
	}

	if *maintenance {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer stop()
		err := runMaintenance(ctx, maintenanceOptions{
			listen: *listen, orchURL: *orchURL, orchCA: *orchCA, hostKey: *hostKey, hostID: *hostID, reason: *maintReason, resetMarker: *resetMarker, reboot: rebootInit,
			revocation: revocationConfig{keyFile: *revKey, maxAge: *revMaxAge, orchURL: *orchURL, orchCA: *orchCA, file: *revFile},
			clientCA:   *clients, clientCAStore: *trusted, signer: signerNode(signer),
		}, log)
		if err != nil && ctx.Err() == nil {
			log.Error("maintenance mode stopped", "err", err.Error())
			os.Exit(1)
		}
		return
	}

	proxyPorts, err := proxyFlags(*proxyHealth, *proxyTLS, *proxyAge)
	if err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
	var proxyState *proxyCheck
	var proxyHealthy func(context.Context) bool
	var routes *api.Routes
	if proxyPorts.Runs() {
		proxyState = &proxyCheck{}
		proxyHealthy = proxyState.Healthy
		routes = &api.Routes{File: wire.ProxyRoutesFile, GID: int(wire.ProxyUID), RevisionFile: wire.ProxyRevisionFile, MaxAge: *proxyAge}
	}
	if err := checkForbidden(forbidden, *management); err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
	limitsDefault, limitsMax, err := machineLimits{*bandwidth, *bandwidthMax, *connections, *connectionsMax}.check()
	if err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
	egressStop := egressStopFlags{window: *egressWindow, mailTries: *egressMail, connectionTries: *egressConns}
	if err := egressStop.check(); err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
	if *lan != "" && *management == "" {
		log.Error("--lan-interface needs --management-prefix: the exposed addresses are forwarded to a network's members")
		os.Exit(1)
	}
	var gw netip.Addr
	if *gateway != "" {
		var err error
		if gw, err = netip.ParseAddr(*gateway); err != nil || !gw.Is4() {
			log.Error("--machine-gateway is not an IPv4 address", "value", *gateway)
			os.Exit(1)
		}
	}
	var gwUID uint32
	if gw.IsValid() && *management != "" {
		var err error
		if gwUID, err = gatewayUID(user.Lookup); err != nil {
			log.Error("cannot hold the egress gateway to no mail port", "err", err.Error())
			os.Exit(1)
		}
	}
	var nets api.Networks
	var netMgr *network.Manager
	var hostLimits *hostapi.MachineLimits
	var egressStops *egresslimit.Stops
	if *management != "" {
		m, err := networkManager(context.Background(), networkConfig{
			management: *management, tapPrefix: *tapPrefix, egress: *egress,
			tunnel: *tunnel, tunnelKey: *tunnelKey, tunnelPort: *tunnelPort, state: *netState, lan: *lan, proxy: proxyPorts, forbidden: forbidden, gateway: gw, gatewayUID: gwUID,
			limits: limitsDefault, maxLimits: limitsMax,
		})
		if err != nil {
			log.Error("cannot set up the virtual networks", "err", err.Error())
			os.Exit(1)
		}
		nets, netMgr = m, m
		hostLimits = report(limitsDefault, limitsMax)
		if egressStops, err = egresslimit.OpenStops(*egressStopsFile); err != nil {
			log.Error("cannot read the host's stops of Machines", "err", err.Error())
			os.Exit(1)
		}
	}

	revocations, err := newRevocations(revocationConfig{
		keyFile: *revKey, maxAge: *revMaxAge, signerSocket: *revSocket, orchURL: *orchURL, orchCA: *orchCA, file: *revFile, seedFile: *revSeed,
	}, log)
	if err != nil {
		log.Error("cannot set up the revocation list", "err", err.Error())
		os.Exit(1)
	}
	if err := checkCallerOnly(*machineZone, *machineCaller); err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
	if *machineZone != "" {
		if err := checkSingleHost(*orchURL, revocations, routes != nil, gw); err != nil {
			log.Error(err.Error())
			os.Exit(1)
		}
	}
	if *admitted && (*ownPair || *orchURL == "") {
		log.Error("--admitted-pair needs --orch-url, which delivers the host's pair, and is not given with --signer-pair, which names another")
		os.Exit(1)
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Error("cannot listen", "addr", *listen, "err", err.Error())
		os.Exit(1)
	}
	rt := mvmd.New(*socket)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	go prefetch(ctx, revocations, log)
	var serving *api.Serving
	if *admitted {
		serving, err = startAdmittedServing(ctx, revocations, *hostKey)
	} else {
		serving, err = startServing(ctx, revocations, log, *cert, *key, *hostKey, *ownPair)
	}
	if errors.Is(err, identity.ErrRevoked) {
		log.Error("refusing to serve with a revoked key", "err", err.Error())
		os.Exit(1)
	}
	if err != nil {
		log.Error("cannot serve the host's pair", "err", err.Error())
		os.Exit(1)
	}
	// The signer's host authority, which the host takes for its peers alone (naru ADR 0136).
	peers := filepath.Join(filepath.Dir(*trusted), "peer-ca.pem")
	pool, err := api.NewClientPool(*clients, *trusted, peers)
	if err != nil {
		log.Error("cannot load the client CA", "err", err.Error())
		os.Exit(1)
	}
	conf := api.TLSConfig(serving, pool, revocations)
	ownFiles := func() []string { return []string{serving.File(), enroll.CertPathFor(*hostKey)} }
	if err := checkOwnCertificates(ctx, revocations, ownFiles()...); errors.Is(err, identity.ErrRevoked) {
		log.Error("refusing to serve with a revoked key", "err", err.Error())
		os.Exit(1)
	}
	go refuseRevokedKey(ctx, revocations, ownCertificateInterval, log, func(err error) {
		log.Error("refusing to serve with a revoked key", "err", err.Error())
		os.Exit(1)
	}, ownFiles)

	r := &fence.Renewer{Runtime: rt, Length: *length, Interval: *interval, Retry: 5 * time.Second, Log: log}
	go r.Run(ctx)
	if proxyState != nil {
		go proxyState.run(ctx, probeProxy(*proxyHealth), proxyProbeInterval)
	}
	if netMgr != nil {
		startReconciler(ctx, netMgr, rt, log)
		if err := startEgressLimits(ctx, egressLimitStart{nets: netMgr, rt: rt, gw: gw, stops: egressStops, flags: egressStop, log: log}); err != nil {
			log.Error("cannot record the Machines' connections", "err", err.Error())
			os.Exit(1)
		}
	}
	var egressGateway *hostegress.Gateway
	if gw.IsValid() {
		if egressGateway, err = startEgress(ctx, egressStart{
			control: egressapi.NewClient(wire.EgressControlSocket), gw: gw, forbidden: forbidden, management: *management,
			mesh: hostMesh(netMgr), file: *egressFile, rt: rt, log: log,
		}); err != nil {
			log.Error("cannot set up the egress gateway", "err", err.Error())
			os.Exit(1)
		}
	}
	var exposures api.Exposures
	if *lan != "" {
		x, err := startExposer(ctx, netMgr, *lan, log)
		if err != nil {
			log.Error("cannot set up the exposures", "err", err.Error())
			os.Exit(1)
		}
		exposures = x
	}

	var hostPair api.Identity
	if *orchURL != "" {
		id := *hostID
		if id == "" {
			if id, err = os.Hostname(); err != nil {
				log.Error("cannot read the hostname; pass --host-id", "err", err.Error())
				os.Exit(1)
			}
		}
		addr := *advertise
		if addr == "" {
			addr = *listen
		}
		serve := serving.Replace
		if *ownPair {
			serve = func([]byte, []byte) error {
				log.Info("the host's renewed certificate is not served: the Node's signer issues the pair hostd serves")
				return nil
			}
		}
		var revocationKey ed25519.PublicKey
		if revocations != nil {
			revocationKey = revocations.Key
		}
		agent := enroll.New(enroll.Config{OrchURL: *orchURL, CASHA256: *orchCA, EnrollKeyFile: *enrollKey, KeyFile: *hostKey, HostID: id, Address: addr, Out: os.Stdout, Log: log,
			Serve: serve, ClientCAFile: *clients, TrustFile: *trusted,
			PeerFile: peers, RevocationKey: revocationKey, ServeEnrolled: *admitted})
		hostPair = agent
		go func() {
			if err := agent.Run(ctx); err != nil && ctx.Err() == nil {
				log.Error("enrollment with orch ended", "err", err.Error())
			}
		}()
	}

	reg := metrics.New()
	resetID, err := hostIdentity(*hostID, *hostKey)
	if err != nil {
		log.Warn("cannot tell the host's ID; the reset call is off", "err", err.Error())
	}
	virt, err := hardware.Live().Virtualization()
	if err != nil {
		log.Error("cannot tell whether the host runs nested; it reports no virtualization label", "err", err.Error())
	}
	var importer *api.Importer
	if hostPair != nil && netMgr != nil {
		if importer, err = newImporter(*hostKey, pool, *listen, netMgr.Peers); err != nil {
			log.Error("cannot set up the import of disks", "err", err.Error())
			os.Exit(1)
		}
	}
	// A reset of scope all blanks serving.pem with the disk, so the pair that serves after it is the configuration's.
	pairFile := *cert
	if *admitted {
		pairFile = ""
	}
	srv := api.New(api.Deps{Runtime: rt, ClientCAFile: *clients, RefreshedCAFile: *trusted, HostFile: *hostFile, InitFile: *initFile, MachineGateway: gw, Networks: nets, Exposures: exposures, LANInterface: *lan, ProxyHealthy: proxyHealthy, Routes: routes, Virtualization: virt, Log: log, Metrics: reg, Revocations: revocations, LeaderTokenFile: *tokenFile, Identity: hostPair, Serving: serving, ForbiddenPrefixes: forbidden, MachineLimits: hostLimits, EgressStops: egressStops,
		Egress: egressGateway, HostRoots: hostRoots(),
		HostID: resetID, ResetMarker: *resetMarker, Reboot: rebootInit, CheckPair: pairAfterReset(revocations, pairFile), Signer: signerNode(signer), Importer: importer,
		SingleHost: *machineZone != ""})
	if *machineZone != "" {
		single := singleHostConfig{zone: *machineZone, addr: *machineAddr, records: *machineRecords, signerSocket: *machineSigner, aliasDomains: machineAliases, routes: routes != nil, callerOnly: *machineCaller, gateway: gw, forbidden: forbidden}
		if egressGateway != nil {
			single.egress = egressGateway
		}
		go func() {
			if err := serveMachineAPI(ctx, single, srv, conf, revocations, log); err != nil {
				log.Error("the Machine API stopped", "err", err.Error())
				os.Exit(1)
			}
		}()
	}
	if *metricsAddr != "" {
		go func() {
			if err := metrics.Serve(ctx, *metricsAddr, reg); err != nil {
				log.Error("the metrics listener stopped", "addr", *metricsAddr, "err", err.Error())
			}
		}()
	}

	log.Info("mvm-hostd serving", "addr", *listen)
	if err := srv.Serve(ctx, ln, conf); err != nil {
		log.Error("the host API stopped", "err", err.Error())
		os.Exit(1)
	}
}
