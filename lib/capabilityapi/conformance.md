# Conformance

Statements an implementation must pass for each capability it announces. Each one can be checked on a running cluster. IDs are stable: a statement that changes meaning gets a new ID, and a removed ID is not reused.

An implementation conforms to spec version X when it passes every statement for the basic functions and for each capability it announces.

## Contents

- [Announcement](#announcement-ann)
- [Basic functions](#basic-functions-base)
- [node-api](#node-api-napi)
- [node-wake](#node-wake-wake)
- [suspend-memory](#suspend-memory-susp)
- [snapshot](#snapshot-snap)
- [template-restore](#template-restore-tmpl)
- [plugins](#plugins-plug)
- [display](#display-disp)
- [grow-disk](#grow-disk-grow)
- [egress](#egress-egr)
- [internet-egress](#internet-egress-inet)
- [trust-policy](#trust-policy-trust)
- [multi-container](#multi-container-multi)
- [claim-volume](#claim-volume-clm)

## Announcement (ANN)

- **ANN-1.** Every capability in the RuntimeClass's `sandbox.garam.sh/capabilities` is one this spec defines, in the form `<name>/v<N>`.
- **ANN-2.** Every statement below for each announced capability passes on every node that runs the class.
- **ANN-3.** A capability the implementation does not serve is not announced (in particular `grow-disk` while the root disk cannot grow).
- **ANN-4.** Where the list names several versions of one capability, the implementation serves each of them.

## Basic functions (BASE)

- **BASE-1.** A Sandbox with the class in `podTemplate.spec.runtimeClassName` reaches a running Pod.
- **BASE-2.** Deleting the Sandbox ends its Pod; a new Sandbox of the same name starts with a fresh disk.
- **BASE-3.** `operatingMode: Suspended` ends the Pod; `Running` brings a running Pod back.
- **BASE-4.** `pods/exec` runs a command in the sandbox and returns its output and exit code.
- **BASE-5.** Removed before release: egress control is only in `egress`.
- **BASE-6.** With `resources.limits.ephemeral-storage: 10Gi` on the container, the root filesystem the workload sees is 10 GiB (within filesystem overhead).
- **BASE-7.** Retired in 1.0.0-rc.11. BASE-9 took its place.
- **BASE-8.** Without `multi-container/v1` announced, a Pod with two regular containers, or with an init container, is refused at admission.
- **BASE-9.** A Pod with a volume the implementation documents as refused is refused, at admission or when its sandbox is created; one documented as ignored starts, without that mount.

## node-api (NAPI)

- **NAPI-1.** Once the Pod runs, the Sandbox carries `sandbox.garam.sh/node-endpoint`, an `https` URL with no path.
- **NAPI-2.** The endpoint serves TLS 1.3 and refuses TLS 1.2.
- **NAPI-3.** A projected ServiceAccount token with audience `sandbox-node-api`, whose ServiceAccount is granted `create` on `sandboxes/wake`, gets `200` `{"state":"Running"}` from `POST wake`.
- **NAPI-4.** The same call with no credential is `401` with `WWW-Authenticate: Bearer` and type `tag:sandbox.garam.sh,2026:node-api/unauthenticated`; with a token whose audience the implementation does not accept it is also `401`.
- **NAPI-5.** A ServiceAccount not granted the subresource gets `403` `forbidden`.
- **NAPI-6.** Every error answer is `application/problem+json` with `type`, `title` and `status`, and `status` equals the HTTP status.
- **NAPI-7.** `PUT file` then `GET file` on the same path returns the same bytes; `owner=1000:1000` leaves the file owned by 1000:1000.
- **NAPI-8.** `GET file` on a path that names nothing is `404` `file-not-found`; a relative or unclean `path` is `400` `invalid-request`.
- **NAPI-9.** A `PATCH file` from the file's digest to the expected digest gives `204` and the expected content; the same call again gives `204` and no change; a wrong `baseDigest` gives `409` `file-conflict` and no change.
- **NAPI-10.** `DELETE file` gives `204`, and again `204`; on a directory that is not empty it gives `409` `file-not-removable`.
- **NAPI-11.** `GET files` lists the direct entries sorted by path with absolute paths; `GET files/search` with `**/*.go` returns matching relative paths, sorted.
- **NAPI-12.** `POST exec` streams NDJSON output lines and ends with one `exit` line carrying the exit code.
- **NAPI-13.** `POST terminal` over HTTP/2 echoes typed input, applies a resize, and ends with an `exit` line; over HTTP/1.1 it is `400`.
- **NAPI-14.** `PUT ports/8080` answers `{"port":8080,...}`, `GET ports` lists it, the Sandbox's `sandbox.garam.sh/exposed-ports` holds `[8080]`, and `DELETE ports/8080` gives `204` twice.
- **NAPI-15.** A request through `ports/8080/proxy/x?y=1` reaches the guest server as `/x?y=1` without the caller's `Authorization` header; on a port not exposed it is `404` `port-not-exposed`.
- **NAPI-16.** A WebSocket upgrade over HTTP/1.1 through the port proxy is answered `101` and carries frames both ways.
- **NAPI-17.** While the Pod refers to a Secret, `exec`, file calls and `terminal` are `403` `secret-reference`, and `wake` is not refused for it.
- **NAPI-18.** With a probe in `sandbox.garam.sh/probes` that passes, `sandbox.garam.sh/GuestReady` becomes `True`; when it fails, `False` with reason `ProbeFailing`.
- **NAPI-19.** The ClusterRole `sandbox-node-api` exists. A ServiceAccount bound to it by a RoleBinding in the Sandbox's namespace succeeds at `wake`, `pause`, `exec`, `terminal`, the file calls, the port calls and the port proxy on that namespace's Sandboxes, and gets `403` `forbidden` in another namespace.

## node-wake (WAKE)

- **WAKE-1.** After `POST pause`, the Sandbox has `sandbox.garam.sh/Sleep` `True`, the Pod stays running and bound, and its UID does not change.
- **WAKE-2.** A node API call on a sleeping sandbox wakes it; memory state written before the pause (a running process, a file in tmpfs) is still there.
- **WAKE-3.** A connection to a node port named in `sandbox.garam.sh/wake-ports` wakes the sandbox and reaches the guest port.
- **WAKE-4.** Once awake, the `Sleep` condition is gone.

## suspend-memory (SUSP)

- **SUSP-1.** A process started before `Suspended` is still running after `Running`, with its memory, and files written before are there.
- **SUSP-2.** While suspended, the Sandbox carries `sandbox.garam.sh/suspend-snapshot`; after the restore it does not.
- **SUSP-3.** The next Pod runs on the same node as the suspended one.
- **SUSP-4.** Retired in 1.0.0-rc.11. SUSP-5 took its place.
- **SUSP-5.** A suspend that fails leaves the Pod running while it is retried; one the implementation gives up is reported by a Warning event.

## snapshot (SNAP)

- **SNAP-1.** A `SandboxSnapshot` of a running Sandbox reaches `Ready` `True` (`Taken`) and carries the finalizer `sandbox.garam.sh/snapshot`.
- **SNAP-2.** A new Sandbox with `sandbox.garam.sh/from-snapshot: <name>` starts with the snapshot's memory and files.
- **SNAP-3.** `from-snapshot` naming no ready snapshot, or changed after create, is refused at admission.
- **SNAP-4.** Changing a `SandboxSnapshot`'s spec is refused; deleting it removes it once the stored snapshot is gone.
- **SNAP-5.** A Sandbox create or update giving `sandbox.garam.sh/engine-inside` a value other than `"true"` is refused at admission.
- **SNAP-6.** Once a Sandbox has `sandbox.garam.sh/engine-inside: "true"`, given at create or by a later update, an update that removes it or changes it is refused, and an update of something else that keeps it is accepted.
- **SNAP-7.** A `SandboxSnapshot` of a running Sandbox that has the mark and no other reason to fail reaches `Ready` `False` with `EngineInside`.
- **SNAP-8.** A `SandboxSnapshot` that was `Ready` `True` before its Sandbox got the mark stays so, and a new Sandbox can be made from it.
- **SNAP-9.** With `plugins` also announced, and a plugin the implementation documents as an engine: once it is `Applied`, the Sandbox has the mark, and keeps it after the entry is set to `enabled: false`.

## template-restore (TMPL)

- **TMPL-1.** With `sandbox.garam.sh/template-snapshot: "true"`, a later Sandbox of the template starts from the template's snapshot (it does not boot), with its own hostname.
- **TMPL-2.** Two Sandboxes restored from the same template have different hostnames and machine IDs.
- **TMPL-3.** Without the annotation every Sandbox boots.
- **TMPL-4.** Retired in 1.0.0-rc.9. TMPL-5 took its place.
- **TMPL-5.** Retired in 1.0.0-rc.11. TMPL-6 took its place.
- **TMPL-6.** With `plugins` also announced, a plugin set listed in `sandbox.garam.sh/prebake` is snapshotted with those of its plugins applied that the implementation can snapshot, no [engine](annotations.md#sandboxgaramshengine-inside-snapshot) among them, and a Sandbox of that set starts from it with them already `Applied`. An engine of the set reaches `Applied` after the restore, on a Sandbox that has the mark.

## plugins (PLUG)

- **PLUG-1.** A pinned plugin in `sandbox.garam.sh/plugins` reaches state `Applied` in `sandbox.garam.sh/plugins-status`, and its files are visible in the guest without a restart, unless it reports `RestartRequired`.
- **PLUG-2.** An unpinned `ref` is `Failed` with reason `NotPinned`.
- **PLUG-3.** An invalid list sets `sandbox.garam.sh/Plugins` `False` with `PluginsInvalid`.
- **PLUG-4.** A new `restart-requested` value restarts the sandbox, keeps its root disk, and is then copied into `restart-observed`.
- **PLUG-5.** `enabled: false` gives state `Disabled` and removes the plugin from the guest.

## display (DISP)

- **DISP-1.** With the display plugin applied and port 6080 exposed, a WebSocket VNC client through the port proxy completes the RFB handshake and receives a framebuffer.
- **DISP-2.** A program started with the guest's environment opens on `DISPLAY=:1`.

## grow-disk (GROW)

- **GROW-1.** A Sandbox resumed with a larger `ephemeral-storage` limit sees a larger root filesystem, with its files kept.
- **GROW-2.** A smaller limit than the kept disk is refused, and the disk is unchanged.

## egress (EGR)

- **EGR-1.** A Pod whose `sandbox.garam.sh/egress-policy` names a policy with `hosts: [example.org]` and no `internet` reaches `https://example.org` and fails to reach any other host.
- **EGR-2.** A Pod with no policy reaches no host through the gateway.
- **EGR-3.** Retired in 1.0.0-rc.7, with `EgressRoute`. EGR-6 and EGR-8 took its place.
- **EGR-4.** Retired in 1.0.0-rc.7, with `EgressRoute`. EGR-10 took its place.
- **EGR-5.** A change to the Sandbox's `sandbox.garam.sh/principal` reaches the gateway, and so the token broker's requests, within 30 seconds.
- **EGR-6.** A request at the LLM listener under a `Ready` `ModelProvider` the policy names, carrying `{sandbox-route:<name>}` and a model of `allowedModels`, reaches the provider's host with the key put in; the guest never sees the key.
- **EGR-7.** The same request is refused, and the provider sees nothing, where the policy does not name the provider, or the model is not one it allows. A request the guest sends to the provider's host itself, not to the LLM listener, never carries the key, with or without `internet`.
- **EGR-8.** A request carrying `{sandbox-route:<name>}` of one of the policy's `connections`, to a host that both the connection and the token broker's answer name, below the connection's `pathPrefix`, reaches the host with the token put in; the guest never sees the token.
- **EGR-9.** The same placeholder, sent to a host only one of the two names, or to a path outside `pathPrefix`, is not replaced, and no token reaches that host, with `internet: true` as without it.
- **EGR-10.** A caller with only `get`, `list`, `watch` on `modelproviders` can read them and cannot read their Secrets.
- **EGR-11.** A name that is in both `routes` and `connections` of one policy has nothing put in.
- **EGR-12.** A `ModelProvider` whose Secret or key is missing is `Ready` `False` with `KeyMissing`, one the implementation cannot use is `Rejected`, and neither condition holds a value or a part of one.
- **EGR-13.** A Pod whose policy names a `ModelProvider` in `routes`, and neither its host in `hosts` nor `internet`, does not reach that host itself, and its request at the LLM listener is answered.
- **EGR-14.** A Pod whose policy's `hosts` names an IPv4 address and port reaches that address on that port, and that entry opens no other port of the address. Where the address is of the table of [`internet-egress`](capabilities.md#internet-egress), INET-6 holds for it.

## internet-egress (INET)

Each statement that a destination is not reached is checked against a listener that answers at that destination, and the check first shows the listener reached with the implementation's rule off, so a destination that was never there does not pass for a refused one.

- **INET-1.** A Pod whose policy sets `internet: true` and names no host reaches a public host by name on TCP 443 and 80, and on another port unless the implementation's documentation says it opens those two alone.
- **INET-2.** The same Pod does not reach an address of each row of the table in [capabilities.md](capabilities.md#internet-egress), by a name that resolves to it and by the literal address, on 80, 443 and another port.
- **INET-3.** A name that answers a public address first and a refused one next reaches the public address or nothing. The refused one sees no connection.
- **INET-4.** A refused IPv4 address carried in each IPv6 form of the table is not reached, and no address of `64:ff9b:1::/48` is, a public IPv4 address carried in it included.
- **INET-5.** A redirect from a public host to a name or an address of the table is not followed to it: the guest's next request is refused.
- **INET-6.** A destination the installation lists as internal is reached by a Pod whose policy's `hosts` names it, and is not reached by one whose policy has `internet: true` or a wildcard above it alone.
- **INET-7.** A host the policy's `hosts` names and the installation does not list is not reached where it resolves to an address of the table.
- **INET-8.** A `ModelProvider` whose host resolves to an address of the table answers at the LLM listener, and the guest does not reach that host itself.
- **INET-9.** TCP port 25 of a public address is not reached.
- **INET-10.** With `internet` taken off the policy, a new connection to a host the policy does not name is refused within 30 seconds.
- **INET-11.** A destination the installation lists as internal and the policy names, and a `ModelProvider`'s host, are not reached where they resolve to loopback, link-local, an unspecified or multicast address, the node the gateway runs on, or another Sandbox. The node API of that node, named by its address and port, is the one exception an implementation may make ([`internet-egress`](capabilities.md#internet-egress)); another port of that node is still not reached.

## trust-policy (TRUST)

- **TRUST-1.** With `requireSignature: true`, a Pod whose image no trusted signer signed is refused at admission.
- **TRUST-2.** With `requireSignature: true`, an unsigned plugin is `Failed` with `Untrusted`.
- **TRUST-3.** A `TrustPolicy` not named `default` is refused.

## multi-container (MULTI)

- **MULTI-1.** A Pod with two regular containers is admitted and runs as one sandbox; node API calls without `container` act on the first one.
- **MULTI-2.** `POST exec` with `container=<second>` runs in the second container (the second container's image files are seen); a name the Pod does not hold is `404` `container-not-found`, also for the file calls and `terminal`.
- **MULTI-3.** Init containers run in order, each to success, and no regular container starts before the last one has ended; a failing init container keeps the regular containers from starting.
- **MULTI-4.** A sidecar (an init container with `restartPolicy: Always`) is running when the regular containers start, and keeps running beside them.
- **MULTI-5.** `PUT file` then `GET file` with `container=<second>` returns the same bytes, and the same path without `container` is the main container's file, not the second's.
- **MULTI-6.** With `suspend-memory` also announced, a process in each container is still running after `Suspended` then `Running`. With `snapshot`, a Sandbox from a snapshot has a process of each container running.
- **MULTI-7.** With `template-restore` also announced, a Sandbox whose template Pod's images differ in any one container from the template's snapshot boots instead of restoring.
- **MULTI-8.** Retired in 1.0.0-rc.11. MULTI-12 took its place.
- **MULTI-9.** A `container` that names an init container that is not a sidecar is `404` `container-not-found`.
- **MULTI-10.** With the Pod annotation `kubectl.kubernetes.io/default-container` naming the second container, calls without `container` act on the second container; without the annotation, on the first regular container.
- **MULTI-11.** With `kubectl.kubernetes.io/default-container` naming a container the Pod does not hold, calls without `container` act on the first regular container, not `404`.
- **MULTI-12.** With `plugins` also announced, an entry with `container: <second>` applies in the second container and not in the main one; an entry naming a container the Pod does not hold is `Failed` with `ApplyFailed`.

## claim-volume (CLM)

- **CLM-1.** A file written to a claim's mount in a Sandbox is there in the next Pod of the same claim.
- **CLM-2.** A Pod with `persistentVolumeClaim.readOnly`, `volumeDevices`, or a claim of another volume mode or access mode does not run.
- **CLM-3.** With `snapshot` also announced, a `SandboxSnapshot` of a running Sandbox that mounts a claim and has no other reason to fail is `Ready` `False` with `ClaimMounted`.
