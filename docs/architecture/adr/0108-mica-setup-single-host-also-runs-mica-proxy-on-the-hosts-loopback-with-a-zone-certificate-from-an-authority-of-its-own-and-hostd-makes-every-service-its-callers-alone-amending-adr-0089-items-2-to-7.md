# ADR 0108: mica setup single-host also runs mica-proxy on the host's loopback, with a zone certificate from an authority of its own, and hostd makes every service its caller's alone, amending ADR 0089 items 2 to 7

> Status: retired by PR #1250: single-host mode was removed with mica-hostd (garamsh/mica#1148); it was accepted
> Date: 2026-12-13

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for garamsh/mica#1040. It adds to items 2 to 7 of [ADR 0089](./0089-mica-setup-single-host-sets-a-host-up-as-a-single-host-in-one-run-that-is-safe-to-repeat-keeps-roots-person-file-on-the-host-and-tells-no-kvm-and-another-unmet-condition-apart.md) and replaces its Consequence that setup installs and starts no `mica-proxy`; the rest of that ADR stands.

## Context

- **garam's daemon dials a Machine's port.** garam-bot's interface 3 has the daemon dial the agent's port in a bot's Machine (DIAL-1): the route reaches the Machine's caller alone, or the listener behind the port authenticates each connection (garamsh/garam#2813). On a cluster the daemon dials through `mica-proxy`. A host set up by ADR 0089 runs none, and a Machine's stable name `m-<id>.garam.run` has no route on the host, so garam cannot run a bot's workspace on a PC's micad at all.
- **hostd's single-host mode already writes the proxy's routes.** With `--proxy-health-addr`, hostd in single-host mode puts the routing table of its records to its own host API, which writes the routes file `mica-proxy` reads, and fills the caller trust of a caller-only route from the signer on the host ([naru ADR 0146](../naru/adr/0146-naru-hostd-serves-the-machine-api-itself-in-single-host-mode-with-its-records-in-a-file-and-its-callers-certificates-from-the-hosts-signer.md) item 7, [ADR 0082](./0082-in-single-host-mode-a-machine-admits-the-hosts-machine-gateway-at-its-services-ports-and-the-hosts-caller-trust-is-the-signers-amending-naru-adr-0146-item-7.md)). The proxy then dials a Machine from the host's machine gateway, which each Machine admits at its services' ports. What a single host lacks is the proxy's unit, its flags, the zone's certificate and the directories.
- **A caller-only route admits one caller's certificate.** The proxy forwards a route that names a caller only for a client that presents that caller's current certificate, checked in the handshake and again for each request and each table ([naru ADR 0138](../naru/adr/0138-a-service-can-be-caller-only-and-naru-proxy-then-forwards-it-only-for-the-machines-callers-certificate-adding-to-adr-0112.md), [ADR 0094](./0094-each-table-the-proxy-loads-re-checks-every-caller-only-connection-under-way-and-ends-only-those-it-no-longer-admits-amending-naru-adr-0138-item-2.md)). A route is caller-only only where the Machine's spec marks the service `callerOnly`.
- **A desktop's loopback is every local user's.** Any process of any user on the host reaches `127.0.0.1`, so a route open to any client is open to each of them, and a Machine's service holds a bot's workspace.
- **No public certificate names a loopback service.** `garam.run`'s wildcard certificate is a cluster's, issued by the site; a desktop has none, and the stable names do not resolve to the host. The signer issues host certificates for its node ID, and no authority of its names the zone.

## Decision

**Setup runs `mica-proxy` on `127.0.0.1:7643` alone, serving a certificate for `*.garam.run` from a zone authority setup makes and keeps beside root's person file, and has hostd write every route as its Machine's caller's alone; the caller dials that address with its Machine API certificate and trusts that authority.**

1. **The packages** (adds to item 2). Setup also needs `/usr/bin/mica-proxy`, and names the `mica-proxy` package where it is missing.
2. **The proxy's files** (adds to item 3). `/etc/mica/mica-proxy.env` opens with ADR 0089's line and is replaced and refused as the other units' files are. It gives `--listen=127.0.0.1:7643`, the zone's pair, the routes file hostd writes (`/var/lib/naru/proxy-routes/routes.json`), the revision file in the unit's runtime directory and the health endpoint `127.0.0.1:7480`, and no `--redirect-listen`. Setup makes `/etc/mica/proxy` and `/var/lib/naru/proxy-routes` root's, in `mica-proxy`'s group, mode 0750.
3. **The zone authority and the zone's certificate** (adds to item 4). `/var/lib/mica/single-host/zone-ca.key` (0600) and `zone-ca.crt` are an ECDSA P-256 authority valid ten years, with a critical name constraint to `garam.run`, so it vouches for no name outside the zone. It is made where there is none whose key matches, or where it ends within 30 days. `/etc/mica/proxy/zone.crt` (0644) and `zone.key` (0640, `root:mica-proxy`) are a certificate for `*.garam.run` alone, from that authority, valid as long as it; it is issued again, for a new key, where it is not the authority's, not for its key, or ends within 30 days. A `zone.crt` the authority did not sign, or a `zone.key` without a `zone.crt`, is not setup's: setup ends with an error that names it before it makes anything.
4. **hostd and the units** (adds to item 5). hostd also runs with `--proxy-health-addr=127.0.0.1:7480 --proxy-tls-port=7643 --machine-caller-only`. `--machine-caller-only`, single-host mode's alone, has hostd write every service's stable names and aliases as caller-only, naming the Machine's caller, as if each service were `callerOnly`, so the table carries the signer's caller trust and the proxy forwards a Machine's services only for its caller's certificate; a pass that cannot read the trust leaves those routes out, as for any caller-only route. Setup enables and starts `mica-proxy.service` with micad, the egress gateway and hostd, and restarts it where it wrote its flags or the zone's pair. Once the Machine API answers the caller, setup waits until the proxy's health reports a table that has not expired, which hostd writes on its first pass.
5. **The caller** (adds to item 6). `/var/lib/mica/callers/<caller>/proxy-ca.crt` is the zone authority, given to `<login>` with the rest.
6. **What garam reads** (adds to item 7). The `ready` line also carries `"proxy":"127.0.0.1:7643"` and `"proxyCa"`, the path of `proxy-ca.crt`. The caller dials `proxy` over TLS with the server name the Machine's stable name for the service, `m-<id>.garam.run` or `m-<service>--<id>.garam.run`, presents `certificate` and `key`, and verifies the proxy's certificate against `proxyCa` alone; an `http` service takes the same name as each request's Host.

## Options considered

- **The proxy on `0.0.0.0:443`, as a proxy host runs it.** It would put a desktop's Machines' services on its network, which ADR 0089 keeps the Machine API off, and a caller on the same host needs none of it.
- **Port 443 on the loopback.** The names resolve nowhere on a desktop, so the caller dials an address either way and a standard port buys nothing; a web server of the desktop's own on 443, on any address, would stop the proxy from binding.
- **A forwarded port per Machine on the loopback, by hostd.** It carries no server name, so the listener knows no Machine's caller to check, and every local user reaches it; checking each connection would be a second proxy beside the one the cluster already uses.
- **Leave caller-only to the spec.** garam would have to mark every service it dials, and a service it did not mark would be open to every local user of the desktop. The host knows its proxy is reached only by its own users, so it is the host's to close it.
- **Make every route caller-only in the proxy.** The proxy reads a route's Machine, not its caller, so it could only drop the open routes; and the caller trust reaches it only with a route that names a caller.
- **Have the signer issue the zone's certificate.** The signer's host authority is what the Machine API's certificate chains to; letting it name `garam.run` would widen what that authority vouches for, on clusters too, for a need only a single host has.
- **A self-signed certificate for the zone, with no authority.** A caller would trust the leaf itself, which some TLS stacks refuse as a trust anchor, and a new key would mean a new anchor.

## Consequences

- A Machine's services on a single host are reached from the host alone, by their Machine's caller alone; a service the spec leaves open is caller-only there all the same, which garam's adapter token sits behind as well (DIAL-1).
- A host set up before this ADR needs the `mica-proxy` package before setup runs again; setup names it.
- The zone's certificate lives as long as its authority, ten years, so a caller that renews its Machine API certificate over the API and never runs setup again keeps dialing; the zone's key is readable by root and `mica-proxy` alone, on a proxy that only the host's own users reach.
- garam reads `proxy` and `proxyCa` from the JSON line and keeps them with the Machine API's files.
- Clusters are untouched: `--machine-caller-only` is off by default and refused without `--machine-zone`, and the proxy's code does not change.

## Signs the decision was wrong

- Something on desktops holds `127.0.0.1:7643`, and setup ends with the proxy never answering.
- garam needs a Machine's service from another host, such as a phone on the same network, and the loopback address is in the way.
- A caller needs a service of its Machine open to other local programs, and the host's caller-only rule is in the way.
- A TLS stack garam uses refuses the zone authority's name constraint.
