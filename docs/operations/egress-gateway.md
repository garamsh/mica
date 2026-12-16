# Secrets through the egress gateway

What a host needs for its Machines to reach their hosts through the egress gateway, how a caller puts a secret and binds it, which clients work with what hostd puts in a Machine, what to do for a client that does not, and how to run the gateway on its own on a PC. Why the gateway behaves as it does is [naru/egress.md](../architecture/naru/egress.md), [ADR 0081](../architecture/adr/0081-a-machines-outbound-requests-go-through-an-egress-gateway-at-its-hosts-machine-gateway-address-which-puts-in-secrets-held-outside-the-machine-for-the-hosts-each-is-allowed-for.md) and [ADR 0104](../architecture/adr/0104-a-secret-reaches-the-egress-gateway-sealed-with-hpke-to-a-cluster-gateway-key-bound-to-every-field-but-its-value-and-only-mvm-egress-opens-it-amending-adr-0081-item-6.md).

Checked by reading garamsh/mvmd at commit 11342c2d6d5e33e6627001ea1cb349ca23b7ac3b with the changes of the pull request for #1026. The fleet scenarios in `tooling/qemu/fleet/egress_test.go` run these steps on Debian 13 package hosts, one on a single host and one under orch, but no run is recorded yet (#945, #1026).

## What the host needs

- **The gateway's package and unit.** `mvm-egress` is installed with `mvm-hostd`, which depends on it ([install.md](./install.md), step 2). `mvm-hostd.service` wants `mvm-egress.service`, so starting hostd starts it, and `systemctl is-active mvm-egress` prints `active`.
- **`--machine-gateway`** in `MVM_HOSTD_ARGS`, set to mvmd's `network.ipv4_gateway` ([install.md](./install.md), step 5). The gateway listens there, on port 3128. Without the flag hostd refuses a Machine's create with 501 and names the flag. `mvmctl setup single-host` sets it from the template ([naru/set-up-a-single-host.md](./naru/set-up-a-single-host.md)).
- **`--management-prefix`** on a host that serves other people's Machines. With it, hostd's table `inet naru` admits a Machine's own address at the gateway's port and drops everything else there, host processes included. Without it, which is single-host mode, the port is open to the host's processes and to the LAN wherever it routes to the gateway's address. The gateway still forwards nothing for them, since no workspace has their source address ([naru/host.md](../architecture/naru/host.md) §The egress gateway).
- **`--forbidden-prefix`** for each prefix of the host's LAN on such a host ([install.md](./install.md) §Keep Machines off the host's LAN). The gateway refuses a name that resolves into one of them, or into a Machine prefix, the management prefix or orch's mesh ([egress.md](../architecture/naru/egress.md) §Destinations).
- **The destinations' CAs in the host's trust store.** The gateway verifies a destination's certificate against the host's trust store before it puts a secret in, and answers 502 when it does not verify. hostd copies the host's roots into each Machine's CA bundle when it creates the Machine. A destination with a private CA needs that CA installed on the host before the Machine is created. On Debian, put it in `/usr/local/share/ca-certificates/<name>.crt` and run `update-ca-certificates`. Then run `systemctl restart mvm-egress`, because Go's `crypto/x509` reads the system roots once per process (`systemRootsPool` in `src/crypto/x509/root.go`, Go 1.27.4).

## The gateway key

A secret reaches the gateway sealed to a gateway key, and only the gateway opens it ([ADR 0104](../architecture/adr/0104-a-secret-reaches-the-egress-gateway-sealed-with-hpke-to-a-cluster-gateway-key-bound-to-every-field-but-its-value-and-only-mvm-egress-opens-it-amending-adr-0081-item-6.md)). Orch and hostd hold the sealed bytes and never the value. A cluster has one key at a time, two during a rotation. A single host is its own cluster.

A host set up by `mvmctl setup single-host` needs none of the steps below: setup makes its key, `/etc/mvmd/egress-keys/single-host.pem`, in a directory of root's that mvm-egress reads by `--keys`, and gives the caller its public half as `gateway-key.pem` ([set-up-a-single-host.md](./naru/set-up-a-single-host.md), [ADR 0113](../architecture/adr/0113-mvmctl-setup-single-host-makes-the-hosts-gateway-key-in-a-directory-of-roots-that-mvm-egress-reads-and-gives-the-caller-its-public-half-amending-adr-0089-and-adr-0104-item-2.md)). An operator's own key on such a host goes in `/etc/mvmd/egress-keys`, and a rotation there is setup's: rename `single-host.pem` to another name in the directory, run setup again, have the caller seal again, then remove the old file.

1. **Make the key pair** on a machine the operator trusts with it. OpenSSL 4.1.1 writes both halves in the forms mvm-egress and orch read:

   ```
   openssl genpkey -algorithm X25519 -out gateway.pem
   openssl pkey -in gateway.pem -pubout -out gateway.pub.pem
   ```

2. **Place the private half on every gateway host**, in mvm-egress's key directory, one file per key, mode 0600 and owned by `mvm-egress`:

   ```
   install -d -m 0700 -o mvm-egress -g mvm-egress /var/lib/mvm-egress/keys
   install -m 0600 -o mvm-egress -g mvm-egress gateway.pem /var/lib/mvm-egress/keys/gateway.pem
   ```

   mvm-egress reads the directory at its start and again at each table hostd gives it, so it needs no restart. It skips a file whose name starts with a dot, and refuses, by name in its journal (`egress refused a key`), a file another user may read or that is not an X25519 private key in PKCS #8 PEM. The `-keys` flag in `MVM_EGRESS_ARGS` of `/etc/mvmd/mvm-egress.env` names another directory. The private half goes nowhere else: not to orch, hostd or the signer.
3. **Under orch, give orch the public half:** `mvmctl gateway-key add gateway.pub.pem`, as an operator. mvmctl refuses a file that is not an X25519 public key before it sends anything, so a private key given by mistake does not leave the machine. `mvmctl gateway-key list` prints each key's ID, the SHA-256 of the public key in hexadecimal. On a single host there is no such step: the Machine API publishes the keys of the private halves the host's mvm-egress holds.

**Rotate** by adding the new key on the hosts and in orch, having each caller seal its secrets again to the new ID, then `mvmctl gateway-key remove <old id>`, and last removing the old file from the hosts. Orch refuses the remove with 409 `gateway-key-in-use` while a secret is sealed to the key. A host that loses the file of a key a secret is still sealed to lacks that secret: the gateway refuses the requests that need it with 503 and names the secret. On a single host, removing the file is the whole removal, and nothing refuses it: seal every secret again before you remove the file.

## Put a secret and bind it

A caller does this through the Machine API, as the caller its certificate names. Orch's API and a single host's API at `https://127.0.0.1:7600` take the same calls ([naru/machines.md](../architecture/naru/machines.md), MA-51 to MA-53). The examples use the caller's files that `mvmctl setup single-host` writes. A Go caller uses `lib/machineapi` (`PutSecret`, `CreateMachine`).

1. **Seal the value and put the secret:** read the keys at `GET /machines/v1alpha1/gateway-keys`, seal the value to the key whose ID the caller was configured with (on a single host set up by setup, the key in the caller's `gateway-key.pem`, where the list holds its ID with the same public key), and `PUT /machines/v1alpha1/secrets/<name>` with the sealed value, its key ID and the hosts it may be put in for. A Go caller seals with `lib/machineapi` (`GatewayKeys`, `SealSecret`, then `PutSecret`); another seals with an HPKE implementation as ADR 0104 items 4 and 5 have it. The seal binds the caller, the name and every field of the secret but its value, so changing the hosts, `body`, `query` or provider needs a new seal. The body is:

   ```
   {"sealed":"<base64 of the seal>","keyId":"<the key's ID>","hosts":["api.github.com"]}
   ```

   A host is a DNS name, optionally with a port, 443 when absent, and a leading `*.` matches one or more labels. The answer is 201 the first time and 200 after that, and holds the key ID but neither the value nor the sealed bytes. A body with a plaintext `value` or `oauthRefresh.clientSecret` is refused with 422, and so is a `keyId` that names no key the server holds. Putting the secret again with a new seal replaces the value, and the Machines that bind it get the new one without being created again. A value that does not open on a host, such as one sealed with other fields, is refused there: the gateway answers the requests that need it with 503, names the secret, and logs `egress lacks a secret's value` with the reason.
2. **Bind it in the Machine's spec.** `gatewayHosts` lists every host the Machine may reach through the gateway, with or without a secret. `secretBindings` pairs each placeholder the Machine sends with a secret's name:

   ```
   "gatewayHosts": ["api.github.com", "github.com", "proxy.golang.org"],
   "secretBindings": [{"placeholder": "GITHUB_TOKEN_PLACEHOLDER", "secret": "token"}]
   ```

   The Machine holds only the placeholder: put it where the client sends the token, such as an `Authorization` header or git's `http.extraHeader`. The gateway puts the value in place of the placeholder only in a request's header values, only to a host on both lists, and only over TLS it verified. A request it reads that carries the placeholder to a host the secret is not allowed for is refused with 403 and not forwarded. Inside a tunnel it reads nothing, so there the placeholder goes as sent and the value never does. A secret's `body` or `query` turns those on for a host that does not echo what it is sent ([naru/egress.md](../architecture/naru/egress.md) §Where a secret is put in).
3. **Under orch**, the Machine stays `pending` until its host has taken the secrets it binds. Its reason names the host. A host with no gateway never takes them ([naru/machines.md](../architecture/naru/machines.md) §The gateway's secrets).

A host of `gatewayHosts` that no bound secret goes to is a tunnel: the gateway checks the destination, records the connection and reads nothing in it.

## What hostd puts in the Machine

Each is set unless the spec sets it ([naru/host.md](../architecture/naru/host.md) §The egress gateway):

| Variable | Value |
|---|---|
| `HTTP_PROXY`, `HTTPS_PROXY`, `http_proxy`, `https_proxy` | `http://<machine gateway>:3128` |
| `NO_PROXY`, `no_proxy` | `<machine gateway>`, so that a request to the LLM listener goes there directly |
| `SSL_CERT_FILE`, `REQUESTS_CA_BUNDLE`, `CURL_CA_BUNDLE`, `GIT_SSL_CAINFO` | `/etc/mvm-egress/ca-bundle.pem`: the Machine's CA and the host's roots |
| `NODE_EXTRA_CA_CERTS` | `/etc/mvm-egress/ca.pem`: the Machine's CA alone |

The guest needs no resolver for these hosts, since the gateway resolves the names.

## Clients

- **curl and git** need no configuration beyond those variables: curl 8.14.1 and git 2.47.3, as Debian 13 ships them (`tooling/debian/fetch.sh`, `DEBIAN_CLIENT_DEBS`), with `https://` URLs. The fleet scenarios run them unmodified. git sends the placeholder with `git -c http.extraHeader="Authorization: Bearer <placeholder>"`.
- **Another client** works without configuration when it reads `HTTPS_PROXY` (or `https_proxy`) and takes its trust roots from one of the files above through the variable it reads. The rest, check in the client's own documentation for the version in the image.
- **A client that reads neither variable** gets the same two settings in its own configuration: the proxy `http://<machine gateway>:3128` and the CA file `/etc/mvm-egress/ca-bundle.pem`.
- **A client that can send `http://` URLs** may send plain HTTP to the gateway in place of `https://`. The gateway opens verified TLS upstream for a host a bound secret goes to, so the client needs no CA ([naru/egress.md](../architecture/naru/egress.md) §`http://` in absolute form).
- **What the gateway cannot carry** gets a direct exception. That covers a connection that is not HTTP and cannot use an HTTP proxy, as many database drivers cannot, and a client that speaks only HTTP/2 to a host a bound secret goes to, since the gateway offers only HTTP/1.1 there. A direct exception is an egress rule of the spec's `networkPolicy`, with the prefix, protocol and ports, which the Machine reaches directly, past the gateway ([ADR 0081](../architecture/adr/0081-a-machines-outbound-requests-go-through-an-egress-gateway-at-its-hosts-machine-gateway-address-which-puts-in-secrets-held-outside-the-machine-for-the-hosts-each-is-allowed-for.md) items 2 and 14). Its credential then goes in the spec's `env` or `files`, and the gateway puts no secret in. A rule that overlaps a forbidden prefix is refused `egress-forbidden`. ssh reaches a host of the list through the gateway as a tunnel, with a `ProxyCommand` that sends a `CONNECT`.

## Call a model API with an API key

An `llm` secret holds a model API's key, which the gateway puts in at its LLM listener, port 8090 of the Machine's gateway address, for the models the secret allows and within its limits ([ADR 0111](../architecture/adr/0111-an-llm-secrets-key-is-put-in-only-at-the-gateways-llm-listener-for-a-model-it-allows-within-its-limits-and-the-gateway-counts-each-machines-usage-amending-adr-0104.md)). It covers API keys only. A Claude subscription is logged in to inside the Machine, and its hosts, when they are on the Machine's `gatewayHosts`, are tunnels the gateway reads nothing of.

1. **Put the secret.** Seal the key as any value, with `provider` `llm`, one host and the `llm` fields, which the seal binds too:

   ```
   {"sealed":"...","keyId":"...","hosts":["api.anthropic.com"],"provider":"llm",
    "llm":{"provider":"anthropic","allowedModels":["claude-sonnet-4-5"],"limits":{"requestsPerMinute":60,"tokensPerDay":2000000}}}
   ```

   `llm.provider` is `anthropic`, whose key goes in `x-api-key`, or `openai`, whose key goes in `Authorization: Bearer`. A limit absent or 0 is none.
2. **Bind it,** with a placeholder drawn at random for the Machine, and list the secret's host in `gatewayHosts`.
3. **Point the client at the gateway.** Its base URL is `http://<machine gateway>:8090/llm/<secret>/`, and its API key is the placeholder. hostd sets `NO_PROXY` and `no_proxy` to the gateway's address, so a client that reads the proxy variables reaches the listener directly.

The listener answers 401 for another token, 404 for a secret the Machine does not bind, 400 for a body that holds a top-level key twice or `model` in another case, 403 for a model the secret does not allow or a request with no model (such as `GET /v1/models`, so models cannot be listed through the listener), 429 with `Retry-After` past a limit, and 503 when the gateway cannot open the key. The limits are counted per Machine and per host's gateway, in memory: a restart of `mvm-egress` starts them again.


## Run the gateway on its own

On a PC there is no hostd: garam starts `mvm-egress` as the user's process and sets its table itself, each desktop bot known by its own two Unix sockets instead of a source address ([naru/egress.md](../architecture/naru/egress.md) §The gateway run on its own, [ADR 0124](../architecture/adr/0124-the-first-version-of-mvmd-is-for-clusters-a-desktop-bot-runs-in-garams-os-sandbox-and-takes-only-the-egress-gateway-from-mvmd-run-on-its-own-with-a-unix-socket-per-workspace.md) items 4 to 6). Checked by the tests of `lib/egressapi` and `egress/` and the macOS cross-builds of `mvm-egress` at the pull request for #1142, and the steps below by reading that code; no PC or Mac has run them yet.

1. **Take the binary** from the release, `mvm-egress-<version>-<os>-<arch>.tar.gz` for `linux` or `darwin` on `amd64` or `arm64`. It holds `mvm-egress`, its `NOTICE` and Go's licence, `LICENSE-go`. Take `lib/egressapi` from the same release: the control API is internal to one release.
2. **Make its directories,** each the user's and mode 0700, since a socket's mode alone does not keep another of the user's processes out of it: one for the control socket and the bots' sockets, one for state (the workspaces' CAs) and one for keys. Keep each path short: a socket path is at most 103 bytes.

   ```
   install -d -m 0700 ~/.local/state/egress ~/.local/state/egress/keys ~/.local/state/egress/sock
   ```

3. **Start it:**

   ```
   mvm-egress --control ~/.local/state/egress/sock/control \
     --state ~/.local/state/egress --keys ~/.local/state/egress/keys --create-key
   ```

   `--create-key` makes `gateway.pem` in the key directory, an X25519 key in PKCS #8 PEM, mode 0600, when the directory holds no key the gateway takes, and logs `made a key` with its ID; it refuses to start when a `gateway.pem` it does not take is already there. The process listens on the control socket alone until a table gives it sockets, and no TCP address at all while every workspace has sockets.
4. **Seal secrets to its key.** `GET /v1/keys` answers the public halves the gateway holds, with their IDs; seal each value to one with `lib/sealed`, as [The gateway key](#the-gateway-key) describes for a host.

   ```
   curl --unix-socket ~/.local/state/egress/sock/control http://egress/v1/keys
   ```

5. **Set the table,** whole, each time a bot is added or removed. A workspace names `socket` and `llmSocket`, absolute and different from every other socket's and from the control socket; it names no `source`, and the table no `listen`:

   ```
   curl --unix-socket ~/.local/state/egress/sock/control -X PUT http://egress/v1/table --data-binary @- <<'EOF'
   {"forbidden":["192.168.0.0/16"],
    "workspaces":[
     {"id":"bot-a","socket":"/home/u/.local/state/egress/sock/a.proxy","llmSocket":"/home/u/.local/state/egress/sock/a.llm",
      "hosts":["api.github.com"],"bindings":[{"placeholder":"GH_TOKEN_a81f","secret":{"caller":"u","name":"github"}}]},
     {"id":"bot-b","socket":"/home/u/.local/state/egress/sock/b.proxy","llmSocket":"/home/u/.local/state/egress/sock/b.llm",
      "hosts":["github.com"]}],
    "secrets":[{"caller":"u","name":"github","sealed":"...","keyId":"...","hosts":["api.github.com"]}]}
   EOF
   ```

   It answers 204 once it has made each new socket, mode 0600, and closed the sockets of bots the table no longer holds; 400 for a table that does not check, such as a workspace with both a source and a socket or one socket alone, or a socket path the table before gave another bot; and 503 when a socket cannot be made, keeping the table it had. `forbidden` lists the prefixes no destination may resolve into, such as the PC's LAN; loopback and the PC's own addresses are refused anyway.
6. **Give each bot its CA and its sockets.** `GET /v1/workspaces/{id}/ca` answers, in PEM, the CA of a bot that binds a secret, which the bot trusts for the hosts the gateway opens TLS for:

   ```
   curl --unix-socket ~/.local/state/egress/sock/control http://egress/v1/workspaces/bot-a/ca
   ```

   The bot's proxy is its `socket`, and its model API's base URL `http://egress/llm/<secret>/` over its `llmSocket` ([Call a model API with an API key](#call-a-model-api-with-an-api-key)). The sandbox around the bot lets it reach its own two sockets and nothing else of these directories, which is garam's to do (ADR 0124 item 6).

The gateway logs to its standard error, one line per tunnel, request and refusal as [below](#read-what-the-gateway-did), with `socket=<path>` in place of the source address.

## Read what the gateway did

`journalctl -u mvm-egress` on the Machine's host holds one line for each tunnel (`egress tunnel`), each request it forwarded (`egress request`) and each refusal (`egress refused`). Each line has the source address, `workspace=<the Machine's id>`, the method, the host and port, and the outcome. A forwarded request also names the secrets put in, as `secrets=[<caller>/<name>]`, and a refusal its status and reason. No line holds a value, a sealed value, a header value, a path or a query. The LLM listener adds a line for each request (`egress llm`, with the secret, the model, the status and the tokens), each limit hit (`egress llm limit`), and, once each minute ends, the minute's counts of each Machine, secret and model (`egress llm usage`: `requests`, `inputTokens`, `outputTokens` and `refused`). No line holds a prompt, an answer or the key.

With the gateway stopped, a Machine reaches nothing but its direct exceptions. Once the gateway runs again, hostd gives it its table within 5 seconds ([naru/egress.md](../architecture/naru/egress.md) §Fail closed).
