# Conformance

Statements an implementation must pass for each capability it announces. Each one can be checked on a running cluster. IDs are stable: a statement that changes meaning gets a new ID, and a removed ID is not reused.

An implementation conforms to spec version X when it passes every statement for the basic functions and for each capability it announces.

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
- **BASE-7.** A Pod with a volume the implementation documents as refused is refused at admission; one documented as ignored starts, without that mount.
- **BASE-8.** Without `multi-container/v1` announced, a Pod with two regular containers, or with an init container, is refused at admission.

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
- **SUSP-4.** A suspend that fails leaves the Pod running.

## snapshot (SNAP)

- **SNAP-1.** A `SandboxSnapshot` of a running Sandbox reaches `Ready` `True` (`Taken`) and carries the finalizer `sandbox.garam.sh/snapshot`.
- **SNAP-2.** A new Sandbox with `sandbox.garam.sh/from-snapshot: <name>` starts with the snapshot's memory and files.
- **SNAP-3.** `from-snapshot` naming no ready snapshot, or changed after create, is refused at admission.
- **SNAP-4.** Changing a `SandboxSnapshot`'s spec is refused; deleting it removes it once the stored snapshot is gone.

## template-restore (TMPL)

- **TMPL-1.** With `sandbox.garam.sh/template-snapshot: "true"`, a later Sandbox of the template starts from the template's snapshot (it does not boot), with its own hostname.
- **TMPL-2.** Two Sandboxes restored from the same template have different hostnames and machine IDs.
- **TMPL-3.** Without the annotation every Sandbox boots.
- **TMPL-4.** With `plugins` also announced, a plugin set listed in `sandbox.garam.sh/prebake` is snapshotted with those plugins applied, and a Sandbox of that set starts from it with the plugins already `Applied`.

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

- **EGR-1.** A Pod whose `sandbox.garam.sh/egress-policy` names a policy with `hosts: [example.org]` reaches `https://example.org` and fails to reach any other host.
- **EGR-2.** A Pod with no policy reaches no host through the gateway.
- **EGR-3.** A request carrying `{sandbox-route:<name>}` to a host of a `Ready` route named by the policy reaches the host with the credential put in; the guest never sees the credential.
- **EGR-4.** A caller with only `get`, `list`, `watch` on `egressroutes` can read routes and cannot read their Secrets.
- **EGR-5.** A change to the Sandbox's `sandbox.garam.sh/principal` reaches the gateway, and so the token broker's requests, within 30 seconds.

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
- **MULTI-8.** With `plugins` also announced, an entry with `container: <second>` applies in the second container and not in the main one; an entry naming a container the Pod does not hold sets `sandbox.garam.sh/Plugins` `False` with `PluginsInvalid`.
- **MULTI-9.** A `container` that names an init container that is not a sidecar is `404` `container-not-found`.
- **MULTI-10.** With the Pod annotation `kubectl.kubernetes.io/default-container` naming the second container, calls without `container` act on the second container; without the annotation, on the first regular container.
- **MULTI-11.** With `kubectl.kubernetes.io/default-container` naming a container the Pod does not hold, calls without `container` act on the first regular container, not `404`.
