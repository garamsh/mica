# Proxy hosts and LAN addresses on package hosts

The operator's steps on a cluster of package hosts to give every host a LAN interface, to make chosen hosts proxy hosts that run `mvm-proxy`, and to give the names a way in from the LAN through proxy exposures.

It starts from the cluster of [new-cluster.md](./new-cluster.md), whose "Check the cluster" answers. A package host has no init and no `spec.proxy` or `spec.host.network` to patch, so the flags that init derives from them ([naru/config.md](../architecture/naru/config.md) §`proxy`) go in the host's `/etc/mvmd/<unit>.env` ([install.md](./install.md) step 5). The steps for an image host are [naru/run-machines-across-hosts.md](./naru/run-machines-across-hosts.md) §2 and §3, whose orch steps (the grant, the pools and the exposures) are the same here. Issuing the zone's wildcard certificate and the zone's DNS records are the site's.

Checked as [README.md](./README.md) states, against commit e954bfbfdcc40e2138400d173b5de13779b334c1 of garamsh/mvmd: the flags are read from `host/cmd/mvm-hostd/main.go`, `proxy/cmd/mvm-proxy/main.go` and `lib/init/config/daemons.go`, and the proxy host's setup from `startProxy` in `tooling/qemu/fleet/fleet_test.go`, which runs it on VMs with KVM. §Renewing the zone's pair is read from `proxy/internal/proxy/zone.go` as pull request #1054 adds it, and was run only in that package's tests. The steps below were run in this order on aurora, three package hosts on `0.1.0~dev.7`, on 2026-12-12: two proxy exposures were announced, one on each proxy host, port 80 answered a 308 redirect and TLS on 443 verified.

Values in angle brackets are yours. Every `mvmctl` command that talks to orch takes `--orch-url`, `--orch-ca`, `--identity` and `--passphrase-file`, as in new-cluster.md step 14; none of the commands below takes `--socket`, which is the signer's. A command of the signer, such as `mvmctl caller token`, reaches it on a package host through `--socket <dir>/signer.sock`, the first member's signer socket forwarded over SSH as new-cluster.md step 6 says, with `--admin <dir>/root.person --passphrase-file <pass>`.

## The flags

On every host, in `MVM_HOSTD_ARGS`:

| Flag | Value | Why |
|---|---|---|
| `--lan-interface` | the interface the host's LAN address is on | The host announces exposed LAN addresses on it. Without it, `mvm-hostd` answers orch's lease listing with 501, and orch logs `host skipped: no leases` at each pass (`orch/internal/exposures/lease.go`). It needs `--management-prefix`, which `gen cluster-host` writes already; `mvm-hostd` refuses to start without it. |

On a proxy host, also in `MVM_HOSTD_ARGS`:

| Flag | Value | Why |
|---|---|---|
| `--proxy-health-addr` | `127.0.0.1:7480` | Where hostd asks the proxy's health; it makes the host a candidate for a proxy exposure. It is the proxy's `--health-addr`. |
| `--proxy-tls-port` | `443` | The port a proxy exposure's 443 is redirected to: the port of the proxy's `--listen` address on `0.0.0.0`. It goes with `--proxy-health-addr`. |
| `--proxy-route-max-age` | only if the proxy's `--route-max-age` is not 1h | hostd reports it so orch waits it out before it reuses an address. |

In `MVM_PROXY_ARGS`, for `mvm-proxy`:

| Flag | Value | Why |
|---|---|---|
| `--listen` | `0.0.0.0:443` | Where TLS is terminated; at least one address must be on `0.0.0.0`. |
| `--cert`, `--key` | the zone's certificate with its chain, and its key | PEM files that the user `mvm-proxy` reads, again every `--reload-interval` (1 s), so a renewed pair needs no restart (§Renewing the zone's pair). |
| `--routes-file` | `/var/lib/naru/proxy-routes/routes.json` | The table hostd writes. hostd has no flag for it, so the proxy's must be this. |
| `--revision-file` | `/run/mvm-proxy/revision` | Where the proxy writes the revision it loaded, for hostd. The unit's `RuntimeDirectory` makes `/run/mvm-proxy`. |
| `--health-addr` | `127.0.0.1:7480` | The same as hostd's `--proxy-health-addr`. |
| `--redirect-listen` | `0.0.0.0:80` | Answers plain HTTP with a redirect to https, which a proxy exposure's port 80 reaches. Without it the proxy answers none. |

The proxy takes no orch address and no authority: it trusts nothing over the network. Orch pushes the routing table to its host's `mvm-hostd` (`PUT /v1/routes`), which writes the routes file; the proxy reads that file once a second. A host's proxy takes the table only once the host holds the proxy role (step 4).

## On each proxy host

1. **The zone's pair** in `/etc/mvmd/proxy/`: the directory mode 0750 and owned by `root:mvm-proxy`, `zone.crt` (the certificate, then its intermediates) mode 0644, `zone.key` mode 0640 and owned by `root:mvm-proxy`. Where the files are other than these, change the flags to them.
2. **The routes directory**, which no package creates, in the proxy's group:

   ```
   install -d -o root -g mvm-proxy -m 0750 /var/lib/naru/proxy-routes
   ```

3. **hostd's flags.** Add to the end of `MVM_HOSTD_ARGS` in `/etc/mvmd/mvm-hostd.env`, and restart hostd:

   ```
   --lan-interface=<interface> --proxy-health-addr=127.0.0.1:7480 --proxy-tls-port=443
   ```

   ```
   systemctl restart mvm-hostd
   ```

   `mvmctl gen cluster-host --unit hostd` writes the file again from the cluster file, which holds no LAN interface and no proxy: run again, it drops these flags. The same holds for a host that is no proxy host, which adds `--lan-interface=<interface>` alone.
4. **The proxy's flags and start.** Write `/etc/mvmd/mvm-proxy.env` with one line, then enable the unit:

   ```
   MVM_PROXY_ARGS=--listen=0.0.0.0:443 --cert=/etc/mvmd/proxy/zone.crt --key=/etc/mvmd/proxy/zone.key --routes-file=/var/lib/naru/proxy-routes/routes.json --revision-file=/run/mvm-proxy/revision --health-addr=127.0.0.1:7480 --redirect-listen=0.0.0.0:80
   ```

   ```
   systemctl enable --now mvm-proxy
   ```

   `systemctl is-active mvm-proxy` prints `active`, and `curl -s http://127.0.0.1:7480/healthz` answers JSON whose `revision` is 0 until the host holds the role and orch has pushed a table.

## On the workstation

5. **The proxy role**, for each proxy host: `mvmctl host grant-proxy <host ID>` prints `mvmctl: host <host ID> holds the proxy role`. The grant gives the host every alias's private key, so give it only to hosts you trust with them. `mvmctl host revoke-proxy <host ID>` takes it back.
6. **The mesh pool**, which orch gives each host its mesh address from, apart from every Machine prefix, network and address pool. It is a field of the host profile, which `mvmctl host profile set` stores, and `mvmctl host profile get` answers 404 until one is stored.

   `gen host-profile` requires fields an image host reads and a package host does not:
   - `--machine-pool`: a prefix that holds the members' Machine prefixes and does not overlap the mesh pool.
   - `--firecracker-sha256`: the digest `/usr/lib/mvmd/vmm/firecracker/vmm.json` holds; only 64 lowercase hex digits are checked.
   - `--orch-url` and `--orch-ca-sha256`: orch's URL and authority digest.

   On aurora, `mvmctl host list` showed `-` under `MACHINE PREFIX` for every package host, with the profile stored. That column is filled only for a host that joined from the install seed (`orch/internal/inventory/enroll.go`); a package host chooses its Machine prefix in mvmd's template and orch records what it reports (`orch/internal/inventory/record.go`).

   ```
   mvmctl gen host-profile --firecracker-sha256 <sha256> --machine-pool <cidr> --mesh-pool <cidr> --host-management-prefix <cidr> --host-egress-interface <interface> --orch-url https://<address>:7500 --orch-ca-sha256 <orch-ca-sha256> --out profile.yaml
   mvmctl host profile set -f profile.yaml
   ```

   `--host-management-prefix` and `--host-egress-interface` have orch check the mesh pool against the management prefix. It prints `mvmctl: orch keeps the host profile; hosts admitted from now on are built from it`. Hosts already admitted get a mesh address on orch's next pass; `mvmctl host get <host ID>` shows it as `meshAddress`.
7. **A network and an address pool**, then **a proxy exposure for each proxy host**, as [naru/run-machines-across-hosts.md](./naru/run-machines-across-hosts.md) §3 steps 1 to 3 say: `mvmctl network apply -f network.yaml`, `mvmctl address-pool apply -f pool.yaml` with the LAN addresses nothing else uses, and `mvmctl proxy-exposure apply -f exposure.yaml` with `ports: [443, 80]` and a `requestedAddress` for each. The host announces an address with a gratuitous ARP on its LAN interface, so each address lies inside a prefix of that interface (`host/internal/network/exposure.go`, `ErrOutsideLAN`).

## Renewing the zone's pair

The proxy reads `zone.crt` and `zone.key` every second and serves a pair that changed to the handshakes after it. Connections already open keep the certificate their handshake took, and nothing restarts.

1. **Write the renewed pair** over the two files, with the same owners and modes as step 1 of §On each proxy host, the certificate and then the key, each written to a new file in `/etc/mvmd/proxy/` and renamed over the old. A renewal tool that writes the files in place is read the same way.
2. **Check it loaded.** Within a second `journalctl -u mvm-proxy` logs `loaded the zone's certificate` with the new `serial` and `not_after`, and `openssl s_client -connect 127.0.0.1:443 -servername m-<id>.<zone> </dev/null 2>/dev/null | openssl x509 -noout -serial -enddate` prints them.
   - Between the two renames the proxy may see the new certificate with the old key: it logs `kept the zone's certificate it had` with `private key does not match public key` (`private key type does not match public key type` where the key's type changed), keeps serving the old pair, and loads the new one once the key is written.
   - A pair that does not parse, or whose key is not the certificate's, logs `kept the zone's certificate it had` once and leaves the old pair in service until a pair that loads is written.

## Check

- Orch no longer logs `host skipped: no leases` for a host: `journalctl -u mvm-orchd | grep 'no leases'` shows no line newer than the restart of that host's hostd.
- `mvmctl host list` and `mvmctl host get <host ID>` show `"proxy": true` on each proxy host (the `proxy` field, `lib/orchapi/orchapi.go`) and a `meshAddress` for every host.
- `mvmctl proxy-exposure list` shows each exposure with its address and holding host, in the phase `announced`; with one exposure for each proxy host, each holds one, and the host left takes both when one stops ([naru ADR 0117](../architecture/naru/adr/0117-proxy-exposures-are-spread-over-the-proxy-hosts-one-address-to-a-host-while-there-are-hosts-enough-superseding-adr-0112-item-8s-several-addresses-in-part.md)).
- `curl -s http://127.0.0.1:7480/healthz` on each proxy host shows a `revision` above 0 once the role is granted, and `curl -sI http://<exposure address>/` from the LAN answers a redirect to https.
- In your DNS, point `*.<zone>` at the exposures' addresses; `https://m-<id>.<zone>/` then reaches a Machine ([naru/run-machines-across-hosts.md](./naru/run-machines-across-hosts.md) §5).
