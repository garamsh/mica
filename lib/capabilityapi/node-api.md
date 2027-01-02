# Workspace node API v1

The HTTPS API an implementation serves on each node, next to the Kubernetes API, for the Sandboxes that run there. It is enabled by the capability `node-api/v1` ([capabilities.md](capabilities.md#node-api)). [openapi.yaml](openapi.yaml) describes the same calls.

## Contents

- [Reaching it](#reaching-it)
- [Paths](#paths)
- [Authentication](#authentication)
- [Authorization](#authorization)
- [Errors](#errors)
- [Common behaviour](#common-behaviour)
- [Containers](#containers)
- [Calls](#calls)
- [Compatibility](#compatibility)
- [Known implementations](#known-implementations)

## Reaching it

- The caller reads the Sandbox's annotation `sandbox.garam.sh/node-endpoint`, a base URL such as `https://10.0.0.12:7443`, and sends each call to that base plus the path below.
- TLS 1.3 only. The server's certificate comes from a CA the operator runs and names the endpoint's host. The caller verifies it against that CA, which it gets from configuration.
- HTTP/2 and HTTP/1.1 are served. The terminal needs HTTP/2. A WebSocket through the port proxy needs HTTP/1.1.

## Paths

Every call is on one Sandbox, under the workspace prefix:

```
/v1/namespaces/{namespace}/sandboxes/{name}/
```

`{namespace}` is a DNS label and `{name}` a DNS subdomain, as Kubernetes gives them. The node finds the Sandbox's sandbox as the Pod of the same namespace and name.

| Method | Path below the prefix | Call | Action |
|---|---|---|---|
| POST | `wake` | wake | `sandbox.wake` |
| POST | `pause` | pause | `sandbox.pause` |
| POST | `exec[?container=]` | exec | `sandbox.exec` |
| POST | `terminal[?container=]` | terminal (stream) | `sandbox.terminal` |
| GET | `file?path=[&container=]` | file read | `sandbox.file.read` |
| PUT | `file?path=[&owner=][&container=]` | file write | `sandbox.file.write` |
| PATCH | `file?path=[&container=]` | file patch | `sandbox.file.write` |
| DELETE | `file?path=[&container=]` | file remove | `sandbox.file.write` |
| GET | `files?path=[&container=]` | file list | `sandbox.file.read` |
| GET | `files/search?path=&pattern=[&container=]` | file search | `sandbox.file.read` |
| GET | `ports` | port list | `sandbox.port.list` |
| PUT | `ports/{port}` | port expose | `sandbox.port.expose` |
| DELETE | `ports/{port}` | port close | `sandbox.port.close` |
| any | `ports/{port}/proxy/{path...}` | port proxy, HTTP and WebSocket | `sandbox.port.proxy` |
| POST | `prepare` | prepare an image | `sandbox.prepare` |

A method or path not in this table is answered `invalid-request` (400). `container` is described under [Containers](#containers).

## Authentication

- A request carries exactly one credential. Two, or none, is `unauthenticated` (401). No caller is anonymous.
- An implementation MUST accept a projected ServiceAccount token from the cluster's own issuer with the audience **`sandbox-node-api`**, sent as `Authorization: Bearer <token>`. It checks the token locally against the issuer's keys (`iss`, `aud`, `exp`, `nbf`, `iat`, signature by an asymmetric algorithm), refuses one without `iat` or living longer than the operator's maximum (1 hour by default), and maps it as the API server does: the name `system:serviceaccount:<namespace>:<name>` and the ServiceAccount groups.
- A token bound to a key (`cnf.jkt`) is sent as `Authorization: DPoP <token>`, with an RFC 9449 proof in the `DPoP` header.
- An implementation MAY also accept other OIDC issuers and TLS client certificates (an X.509 CA or a SPIFFE trust domain). The operator configures those; a caller does not depend on them.
- A caller sends a bearer token only to an `https` endpoint.
- An implementation provides a ClusterRole named **`sandbox-node-api`**, bound to nobody. It grants every verb and subresource of `sandboxes` in `agents.x-k8s.io` that the [authorization](#authorization) table lists: `wake`, `pause`, `exec`, `terminal`, `files`, `ports` and `proxy`, and `prepare` where the operator turns image preparation on. A caller's operator binds the caller's own ServiceAccount to it, with a RoleBinding in the Sandboxes' namespace or a ClusterRoleBinding. The role does not aggregate into `edit` or `admin`.

## Authorization

Each call is authorized as its one action (table above) on the Sandbox, before the Sandbox is looked up. A stream (exec, terminal, a proxied WebSocket) is authorized once, at its start.

By default the implementation asks the Kubernetes API with a SubjectAccessReview for the caller's name, groups and extra, in the Sandbox's namespace, for a verb on a subresource of `sandboxes` in `agents.x-k8s.io`. No such subresource is served; RBAC matches the names, as it does `pods/exec`. An operator grants node API rights with an ordinary Role.

| Action | Verb | Subresource |
|---|---|---|
| `sandbox.wake` | `create` | `sandboxes/wake` |
| `sandbox.pause` | `create` | `sandboxes/pause` |
| `sandbox.exec` | `create` | `sandboxes/exec` |
| `sandbox.terminal` | `create` | `sandboxes/terminal` |
| `sandbox.file.read` | `get` | `sandboxes/files` |
| `sandbox.file.write` | `update` | `sandboxes/files` |
| `sandbox.port.expose` | `create` | `sandboxes/ports` |
| `sandbox.port.list` | `get` | `sandboxes/ports` |
| `sandbox.port.close` | `delete` | `sandboxes/ports` |
| `sandbox.port.proxy` | `create` | `sandboxes/proxy` |
| `sandbox.prepare` | `create` | `sandboxes/prepare` |

An implementation MAY let the operator use an external decision service instead (for example OpenID AuthZEN), with the action names above; a file action then carries `path`, and a port action `port`, as a property.

When the caller's token carries an `act` claim (RFC 8693 section 4.1), the AuthZEN Access Evaluation request carries `context.actor`, built from the outermost `act` only; a nested `act` is not passed on. It is an AuthZEN entity, `type` is `bot`, `id` is the `sub` of that `act`, and `properties.iss` is its `iss`; `properties` is left out when that `act` carries no `iss`. A token without `act` gives a request without `context.actor`. The request's subject is the same either way.

```json
{"context": {"actor": {"type": "bot", "id": "<act.sub>", "properties": {"iss": "<act.iss>"}}}}
```

Every failure refuses: a decision that cannot be had is `authorization-unavailable` (503). A refusal is `forbidden` (403). A Sandbox the node holds no sandbox for is `sandbox-not-found` (404), told only to a caller allowed the action; one whose sandbox is not running is `sandbox-not-running` (409).

## Errors

Every error is an RFC 9457 problem, `Content-Type: application/problem+json`:

```json
{"type": "tag:sandbox.garam.sh,2026:node-api/sandbox-not-found", "title": "The node runs no VM for this Sandbox", "status": 404, "detail": "...", "instance": "<request id>"}
```

`type` is `tag:sandbox.garam.sh,2026:node-api/<name>`. `type` is `about:blank` for an internal error of the implementation. A caller acts on `type` and `status`; `title` and `detail` are for people, and no `detail` carries a credential. A caller treats an unknown name by its status.

| `<name>` | Status | When |
|---|---|---|
| `unauthenticated` | 401, `WWW-Authenticate` with a `Bearer` and a `DPoP` challenge (each with `error="invalid_token"` when a token was given) | no credential, two, or one that does not verify |
| `forbidden` | 403 | the action is refused |
| `authorization-unavailable` | 503, `Retry-After: 1` | no decision could be had |
| `invalid-request` | 400 | a path, query or body that breaks the call's rules |
| `sandbox-not-found` | 404 | the node runs no sandbox for the Sandbox |
| `container-not-found` | 404 | the `container` query names no regular container or sidecar of the Pod |
| `sandbox-not-running` | 409 | the sandbox is in a state the call does not act on, such as stopped |
| `runtime-unavailable` | 503, `Retry-After: 1` | the node's runtime did not answer |
| `runtime-failed` | 502 | the node's runtime refused or failed the call |
| `file-not-found` | 404 | the guest path names nothing |
| `file-too-large` | 413 | a file write's body is over 1 GiB, or a file patch's over 8 MiB |
| `file-conflict` | 409 | a file patch whose file is at neither digest, or whose patch does not apply or gives another digest |
| `file-not-removable` | 409 | a removal names a directory that is not empty, or the guest cannot remove |
| `file-changed` | 409 | the file changed while it was read; the read may be sent again |
| `secret-reference` | 403 | the Sandbox's Pod refers to a Secret, so no exec, file call or terminal runs in it |
| `pod-policy-unavailable` | 503, `Retry-After: 1` | the Pod could not be read to check it for Secret references |
| `port-not-exposed` | 404 | the proxied port is not exposed |
| `port-unreachable` | 502 | the guest port did not take the request |
| `ports-unavailable` | 503, `Retry-After: 1` | the exposed ports could not be read or written |

## Common behaviour

- `wake`, `exec`, `terminal`, the file calls and the port proxy wake a sleeping sandbox first. `pause` and port list, expose and close do not.
- Every call is a use of the sandbox, so it does not fall asleep for being idle while a call runs.
- `exec`, the file calls and `terminal` are refused with `secret-reference` while the Sandbox's Pod refers to a Secret. `wake` and `pause` run nothing in the guest and are not checked.
- Where the implementation serves computer sessions, `exec` and `terminal` are refused with the computer contract's `halted` (409) while the computer is halted.
- A guest path is the query parameter `path`: absolute, clean (no `.` or `..` component, no doubled or trailing `/`), no NUL byte. A file read, write, patch or remove also refuses `/`.
- Binary data in JSON (`data`, `patch`) is base64.

## Containers

A Sandbox's Pod has one regular container, or several when [`multi-container`](capabilities.md#multi-container) is announced. The calls `exec`, `terminal`, the file calls take an optional query parameter `container`: the name of a regular container or sidecar of the Pod.

- Without it the call acts on the **main container**: the container named by the Pod's annotation `kubectl.kubernetes.io/default-container`, or the Pod's first regular container when it is not set or names no regular container or sidecar of the Pod, as kubectl does.
- A name that is none of the Pod's regular containers or sidecars is `container-not-found` (404). So is the name of an init container that is not a sidecar. It is checked after the action is authorized and the Sandbox is found.
- A container that is not running (not started yet, or ended) is `sandbox-not-running` (409) for `exec`, `terminal` and the file calls.
- `exec`, `terminal` and the file calls run in the named container's root filesystem and with its environment, working directory and user as the defaults. Containers of one sandbox may not share a filesystem; a file written in one is seen in another only where they share a volume.
- The containers of a Pod share one network namespace, so ports, the port proxy and the sockets are per Pod: the port calls and the port proxy take no `container`.
- The Pod's Secret check (`secret-reference`) covers every container of the Pod.
- A Pod with one container has only the main container, so a caller that never sends `container` is unchanged.

## Calls

### wake

`POST wake`. No body. Wakes a sleeping sandbox; a running one is left as it is.
`200` `{"state": "Running"}`.

### pause

`POST pause`. No body. Holds a running sandbox in memory; a paused one is left as it is.
`200` `{"state": "Paused"}`.

### exec

`POST exec`, `Content-Type: application/json`:

```json
{"command": ["ls", "-l"], "env": {"A": "1"}, "workingDir": "/work", "user": "1000:1000", "timeoutSeconds": 60}
```

- `command`: required, the program first.
- `env`: added over the container's environment; a name is not empty and holds no `=`.
- `workingDir`: absolute; empty is the container's.
- `user`: OCI image-config form; empty is the container's.
- `timeoutSeconds`: ends the command with SIGKILL after it; 0 is none; at most 86400.

`200`, `Content-Type: application/x-ndjson`, one JSON object per line:

- output: `{"stream": "stdout" | "stderr", "data": "<base64>"}`
- last line: `{"exit": {"code": 0, "signal": 0, "reason": ""}}`. `code` is the exit code, or 128 plus the signal. `signal` is set when a signal ended it. `reason` is set when the command did not run to its end (it did not start, or the sandbox stopped) or some of its output was lost; lost output is also said in the output, and `code` is then 137.

An error after the stream began ends it without an exit line. A caller that ends the call before the exit line ends the command with SIGKILL. Unknown fields are `invalid-request`.

### terminal

`POST terminal`, HTTP/2 only (HTTP/1.1 is `invalid-request`). Full duplex: the request body and the answer stream at once. `Content-Type: application/x-ndjson` both ways, one JSON object per line, a request line at most 1 MiB.

Request lines:

1. Start: `{"command": [...], "env": {...}, "workingDir": "", "user": "", "size": {"rows": 24, "columns": 80}}`. Fields as exec, unknown ones refused; `size` required, rows and columns 1 to 65535. No `TERM` is set unless `env` gives one.
2. Then any number of: `{"data": "<base64>"}` (input), `{"resize": {"rows": R, "columns": C}}`, `{"close": true}` (ends the input after `data`; the terminal stays open — to send end of file, write the terminal's EOF character).

Answer lines: `{"data": "<base64>"}` (output), and last `{"exit": {...}}` as exec. A caller that ends the call before the exit line ends the command with SIGHUP.

### file read

`GET file?path=<path>`. `200`, `Content-Type: application/octet-stream`, the file whole. No link is followed. A path that names nothing is `file-not-found`; anything but a regular file is `invalid-request`. A whole answer is what the file held at one moment: a file that changed while it was read is `file-changed` (409) while the answer has not begun, and ends the answer short after that. Any other failure after the first bytes ends the answer short.

### file write

`PUT file?path=<path>[&owner=<uid>:<gid>]`, body the whole new content, at most 1 GiB (1073741824 bytes). `204`.

- The file gets the whole new content or keeps the whole old content, never part. A body that breaks off writes nothing.
- Missing parent directories are created.
- `owner` gives the file, and each directory created, that uid and gid. Without it a replaced file keeps its owner and a new one is root's. `4294967295` as uid or gid is refused.
- Over 1 GiB is `file-too-large`.

### file patch

`PATCH file?path=<path>`, `Content-Type: application/json`:

```json
{"baseDigest": "sha256:<64 hex>", "expectedDigest": "sha256:<64 hex>", "patch": "<base64 unified diff>", "owner": {"uid": 1000, "gid": 1000}}
```

The body is at most 8 MiB (8388608 bytes); over it is `file-too-large`.

`204`. The patch applies to the file at `baseDigest` and must leave it at `expectedDigest`. A file already at `expectedDigest` is left as it is and the call succeeds. A file at neither digest, or a patch that does not apply or gives another digest, changes nothing and is `file-conflict` (409). `owner` is optional. Unknown fields are `invalid-request`.

### file remove

`DELETE file?path=<path>`. `204`. Removes the file, link or empty directory there; a link is removed, not followed. A path that names nothing also answers `204`, so a repeat succeeds. A directory that is not empty is `file-not-removable`.

### file list

`GET files?path=<dir>`. `200`:

```json
{"entries": [{"path": "/work/a.txt", "kind": "file", "size": 12}]}
```

The directory's direct entries, sorted by path. `path` is absolute. `kind` is `file`, `directory`, `symlink` or `other`. `size` is in bytes. A path that names nothing is `file-not-found`; one that is not a directory is `invalid-request`.

### file search

`GET files/search?path=<dir>&pattern=<glob>`. `200`:

```json
{"matches": ["src/main.go", "src/util/x.go"]}
```

The paths under the directory that match, relative to it, sorted. The glob is matched against each relative path with `/` as a separator: `*` and `?` do not cross `/`, `**` does, and `{a,b}` and `[ab]` work. A path that names nothing is `file-not-found`; one that is not a directory, an empty `pattern` or an invalid glob is `invalid-request`.

### port list

`GET ports`. `200` `{"ports": [{"port": 5173, "url": "https://..."}]}`, lowest first.

### port expose

`PUT ports/{port}`, no body. `{port}` is 1 to 65535 in decimal, no sign or leading zero. `200` `{"port": 5173, "url": "https://..."}`; the same again for a port already exposed.

`url` is the port's preview URL, made from a template the operator sets; it is absent when none is set. Who serves that URL is outside this spec. Exposed ports are kept in the Sandbox's `sandbox.garam.sh/exposed-ports`.

### port close

`DELETE ports/{port}`. `204`, also for a port not exposed.

### port proxy

`<any method> ports/{port}/proxy/{path...}`. Wakes the sandbox, then passes the request to the exposed guest port as `/{path...}` with the same query, and passes the answer back.

- A port not exposed is `port-not-exposed`. A port nothing answers on is `port-unreachable`.
- The caller's `Authorization`, `DPoP` and `Proxy-Authorization` never reach the guest. `Forwarded` and `X-Forwarded-For`, `-Host`, `-Proto` reach it as the caller sent them.
- **WebSocket.** Over HTTP/1.1, an upgrade request is passed to the guest and, after `101`, bytes are copied both ways until either side ends. HTTP/2 carries no upgrade, so a caller that holds an HTTP/2 connection makes a separate HTTP/1.1 connection for a WebSocket.

### prepare

`POST prepare`, `Content-Type: application/json`: `{"image": "<repository>@<digest>"}`. Pulls the image onto the Sandbox's node and answers `200` `{"image": "<repository>@<digest>", "state": "Preparing"}`, until a later call answers `"Ready"`. A Sandbox prepares one image at a time: a call for another ends the one before. A pull that failed is `runtime-failed`, and a node that can pull none is `runtime-unavailable`.

## Compatibility

Within node API v1 an implementation may add an optional field, a call, a problem name or a query parameter. The `container` parameter and `container-not-found` are such additions. Anything else is a new version at a new path prefix, and a new version of the `node-api` capability.

## Known implementations

MICA's node agent, `mica-node`, serves all of v1 on port 7443 by default. Its default ServiceAccount audience and its chart's ClusterRole are `sandbox-node-api`. Its realm is `mica-node`, which is not part of the contract. It prepares images only where the operator turns that on.
