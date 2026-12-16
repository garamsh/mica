# Machine API Conformance

Which `machineapitest` scenario checks each numbered requirement of `machines/v1alpha1`, spec release 13, and what no scenario checks. The requirements are `docs/architecture/naru/machines.md` §The API; a number here is its `[MA-<n>]` tag there.

A scenario is the exported function of that name in `lib/machineapi/machineapitest`, which `Run` runs. The "Not checked" column was read from the scenarios' assertions; an implementation answers for it by its own tests.

| ID | Requirement | Scenario | Not checked |
| --- | --- | --- | --- |
| MA-1 | `info` answers the version, the spec release and every capability | `Info` | `gpu` and `resize` values beyond those the one created Machine reports |
| MA-2 | A deprecated element works as before while the version is served | none | All of it; no release so far deprecates anything |
| MA-3 | HTTPS with mutual TLS 1.3 under `/machines/v1alpha1/` | `Info` and every other, by the path only | The TLS version, the port and every member serving |
| MA-4 | One machine zone for the cluster | `Create` (a Machine's name is in `Config.Zone`) | A member started with another zone or none |
| MA-5 | A caller certificate: OrganizationalUnit `caller`, CommonName a DNS label | `Credentials` | A CommonName that is not a DNS label |
| MA-6 | Registration with a one-time token | `Credentials` | The token's lifetime, a token spent by a failed registration |
| MA-7 | Renewal, once per certificate, for a new key | `Credentials` | The 90-day life, a revoked or expired certificate |
| MA-8 | A caller reaches only its own Machines, snapshots, aliases and secrets | `Isolation`, `GatewaySecrets` (secrets) | Revocation by name |
| MA-9 | Any other role is 403 | `OtherRole` (list, read, events, snapshots, secrets, create), `Info`, `Credentials` (renew) | Start, stop, delete, exec, files, aliases, snapshot writes |
| MA-10 | What a Machine, a snapshot and an alias are named by and hold | `Create`, `Snapshots`, `Restore`, `Aliases` | A snapshot's consistency, the host it stays on |
| MA-11 | What survives a restore is on a volume | `Restore` (a volume's file survives) | The root disk being made again, a move |
| MA-12 | Create is idempotent by name and restores from a snapshot | `Create`, `Restore` | None found |
| MA-13 | Reads answer spec and status | `Create`, `Secrets` (one Machine) | The list's order |
| MA-14 | Start and stop set the desired state, grace at most 240 | `StartStop` | That the guest is given the grace |
| MA-15 | Delete is 202, the name held, snapshots stay | `Delete` | The status 202 |
| MA-16 | Snapshots are idempotent by name | `Snapshots` | The list's order |
| MA-17 | Exec | `RunningOnly` (exit 0, stdout, the timeout's bound), `ExecTimeout` (a command past its timeout is 200 with `timedOut`, `signal` 9, exit 137 and the stdout it wrote until then; one that ends within it is not marked) | `signal` of a command another signal ended, the stderr a timed-out command wrote, exit 127, output above 16 MiB, `env`, `user`, `workingDir`, that the answer comes within a minute of the timeout |
| MA-18 | One guest file, whole, at most 16 MiB, running only; a read and a write follow no link, a write creates missing directories | `RunningOnly`, `Secrets`, `FileWrites`, `FileReads` | A path under `/proc`, `/sys`, `/dev` or `/run/mvmd`, a path not absolute, a FIFO, socket or device, the made directories' mode and owner, that they stay after a failed write |
| MA-19 | Events after a cursor | `Events`, `CursorExpired` | The 20000-event and 7-day bounds |
| MA-20 | Aliases, as naru ADR 0112 | `Aliases`, `Isolation` | The status 204 of a delete, routing |
| MA-21 | `register` and its rate limit | `Credentials` | 429 `rate-limited` |
| MA-22 | `renew` and its refusals | `Credentials` | A revoked or expired certificate, a revoked caller |
| MA-23 | Exec and files on a Machine that does not run, or a host that does not answer | `RunningOnly` | A Machine that stops during the call, 503 `unavailable` |
| MA-24 | Errors are `{"error", "code"}` | Every scenario that refuses, by the code | None found |
| MA-25 | The codes and their statuses; a client keeps an unknown one | The scenarios that refuse | 429 `rate-limited`, 500 `internal`, 501 `unimplemented`, 503 `unavailable`; a client's unknown code |
| MA-26 | The library's rules apply in every implementation | `Create`, `Aliases`, `GatewaySecrets` (gateway hosts, secrets and their opt-ins and providers, bindings) | Most of the spec's checks, the GPU Machine's |
| MA-27 | Secrets are never read back | `Secrets`, `Aliases` | A snapshot's spec |
| MA-28 | An unknown request field is 400 `invalid` | `UnknownField` (a create, in the spec and in a volume) | The other requests |
| MA-29 | Event types; a cursor the log never gave is 400 | `Events` | None found |
| MA-30 | A snapshot's phases; a client reads an unknown one as `unknown` | `Snapshots` (`ready`) | `failed`, the client's rule |
| MA-31 | A create's phase is `pending` | `Create`, `Events` | None found |
| MA-32 | The Machine's phases | `StartStop`, `Delete`, `Events` | `moving`, `failed`, `lost`, `unknown`, the client's rule |
| MA-33 | `reason` names no figure of capacity | none | All of it: a reason is free text and the API answers no figure of the fleet's capacity to compare it with |
| MA-34 | `address` is the stable name, never the private address | `Create` | That a move keeps it |
| MA-35 | `generation` and `observedGeneration` | `Create`, `StartStop` (`generation`) | `observedGeneration` |
| MA-36 | No host field; a silent host shows `unknown` | `NoHost` (no field of a running Machine, its status or its address is named for a host) | A silent host: `Config` has no hook that stops a server's host answering, and the API has no operation that does |
| MA-37 | A `lost` Machine | none | All of it: a Machine is `lost` only after an operator abandons its host, which the API has no operation and `Config` no hook for |
| MA-38 | The capabilities a Machine reports | `Create`, `Info` (`volumes`; `cold` where `info` offers it) | `gpu`; `resize`, which orch does not report: not built |
| MA-39 | A call the capabilities exclude is 409 | none | All of it: no release so far has an operation a capability excludes |
| MA-40 | The form of a renewal's `signed` | `Credentials` (the client's signing renews) | An Ed25519 key, the exact bytes signed beyond what the client sends; `lib/machineapi/signedrequest` tests an envelope built by hand |
| MA-41 | Open enums: a client takes a value it does not know; a server refuses one in a request | `UnknownEnum` (the server's refusal of a `state`, a service `protocol` and `proxyProtocol`, and an egress `protocol`) | The client's taking of an unknown value in an answer: a server of this release sends none, and `Config` has no hook that makes one send it |
| MA-42 | At most 64 aliases a Machine | `Aliases` | None found |
| MA-43 | No client certificate is 403; an unknown path is 404 | `UnknownPath`, `Credentials` | An unknown path with no client certificate |
| MA-44 | 503 without a usable revocation list or with a full database | none | All of it: `Config` has no hook that takes the list away or fills the database |
| MA-45 | The 204 answers; a deleted snapshot's name is free | `Snapshots` (the name taken again), `Aliases`, `FileWrites` (that they succeed) | The status 204 and the empty body |
| MA-46 | `machine-not-found` for a snapshot or an alias of no Machine | `Aliases`, `Snapshots` | An alias of a Machine being deleted |
| MA-47 | Calls on a Machine being deleted | `Delete` (a create) | Start, stop, a snapshot, a second delete, exec and files: a deletion can end before the call arrives |
| MA-48 | Events with no `since` | `Events` | That it is not 410 after the log has dropped events |
| MA-49 | The release is the answering member's | none | All of it: it needs members of two releases |
| MA-50 | A service's `callerOnly` is kept and read back; a proxy forwards it only for the Machine's caller | `CallerOnly` (kept and read back) | What a proxy forwards: the suite reaches no proxy |
| MA-51 | The secret calls: create, replace, read and list without the value, delete; a secret's opt-ins and provider are kept and read back, a PUT replacing them | `GatewaySecrets` | None found |
| MA-52 | No answer, refusal, event or log line holds a secret's value, a GitHub App's key or an OAuth client's secret, nor their sealed bytes; a read answers the sealed client secret `<set>` | `GatewaySecrets` (every answer and refusal of the secret calls, the Machine reads, the list, the events and the gateway keys, for values marked with `SecretMarker` and for every sealed value the scenario put) | The logs: the suite reads none, so an implementation checks its own for `SecretMarker`, as `orch/internal/orchd` and `host/internal/api` do; what the gateway receives |
| MA-53 | `gatewayHosts` and `secretBindings` are kept; a binding of a secret the caller has not is 422 `secret-not-found`; a bound secret's delete is 204 and leaves the binding | `GatewaySecrets` | That the gateway refuses a request needing a deleted secret: the suite reaches no gateway |
| MA-54 | A create whose egress rule overlaps a prefix the server forbids is 422 `egress-forbidden` naming the rule and the prefix, and makes nothing | `ForbiddenEgress` | A create with `fromSnapshot`; that the hosts drop a Machine's packets to the prefix: the suite reaches no host |
| MA-55 | `gateway-keys` answers each gateway key with its ID, the SHA-256 of its public key, and its algorithm, ordered by ID; a secret's value and client secret are sealed to one of them; a plaintext `value` or `oauthRefresh.clientSecret`, a `sealed` that is not the base64 of a seal of 1 to 8192 bytes, a `keyId` the server holds no key of, and a `PUT` that keeps the sealed bytes the secret holds while it changes a field they are sealed with are 422 `invalid` | `GatewaySecrets` | That the gateway opens a value only for the caller, the secret and the fields it was sealed with: the suite reaches no gateway, so sluice's `sealed` and gateway tests and the fleet test check it; a removal of a key a secret is sealed to: the Machine API has no call that removes a key |
| MA-56 | A spec's `egressLimits` is kept and read back as asked, compared by create, and a field above 1000000 is 422 `invalid` naming it | `EgressLimits` (create, read, a repeat with the same and with other limits, each field above the bound) | That the server holds the Machine to them, a field absent taking its default and one above its most held to it |
| MA-57 | An exec session's start is idempotent by id, answers `running`, and another command under the id is 409 `conflict`; another caller's start, read, input and signal on the Machine are 404 `not-found` | `ExecSessionStream` | None found |
| MA-58 | A session's command past its `timeoutSeconds` is ended with SIGKILL and is `exited` with `signal` 9, exit 137 and `timedOut`; a limit above 3600 is 422 `invalid` | `ExecSessionEnd` | That the limit's default is 600 |
| MA-59 | A session's output is read while the command runs, and ends with a status line whose `endOffset` is the output's length; a reader that opens it again from an offset reads what follows | `ExecSessionStream` | The heartbeat, and a stream a hop cut |
| MA-60 | An output read below what the guest holds is 410 `output-gone` with `earliest` | `ExecSessionGone` (a read from 0 after `ForgetOutput` dropped what was written, and one from `earliest`) | That a real guest drops output at its 16 MiB retention: `ForgetOutput` stands for it, and the guest agent's and the daemon's tests hold the retention |
| MA-61 | Input is written by offset and a repeat takes nothing twice; an offset past what was taken is 422, a write above 256 KiB is 413, input to an ended command is 409 `exec-ended`; a signal ends the command with 128 plus its number, and one to an ended command is 409 `exec-ended`; a session that was not started is 404 | `ExecSessionStream`, `ExecSessionEnd` | The 1 MiB total, and the bound of the signal's number |
| MA-62 | A start while 16 commands run is 429 `exec-limit`, with `stdin` or without, and a command that ended frees a place | `ExecSessionLimit` | None found |
| MA-63 | A spec's `hostDirectory` is checked by the library's rules (an absolute clean `path` other than `/`, a clean absolute `mountPath` that is no volume's), and a server that allows none refuses it, 422 `invalid` naming `spec.hostDirectory`, and makes nothing | `HostDirectory` (each bad form, and a well-formed one, which the two implementations here refuse since neither is set to allow one) | A server set to allow a directory: the suite has no `Config` field for it, so what it keeps, the root, symlinks, one Machine for a directory and the guest's uid are the implementation's to test (`daemon/internal/hostdir`, `daemon/internal/machine`) and need a real host to verify |
| MA-64 | A Machine its host stopped for its egress has phase `stopped`, `stopReason` `egress-limit` and desired state `stopped`, and a start clears `stopReason` | none: a caller cannot make a host stop a Machine | All of it; orch's `orchtest` and single-host mode's tests check it |
| MA-65 | An `llm` secret is taken with its `llm` and read back as it was put; a second `PUT` of it is 200; an `llm` absent, given with another provider, with other than one host or a `*.` host, with `body`, with another model API, with no model, a model twice or one with a space, or a negative limit is 422 `invalid` naming the field, and changes nothing | `LLMSecrets` | What the gateway does with it: the suite reaches no gateway |
| MA-66 | From release 13 `GET .../events` carries use events (`machine.secret-use`, `machine.seal-failure`, `machine.llm-usage`, `machine.llm-limit`) beside the status events, each naming its Machine, with no value, sealed value, path or query; they have a bound of their own that drops no status event; a use event is appended once | none: a caller cannot make a gateway put a secret in | All of it; orch's `machines` and `etcd` tests and single-host mode's `machines` tests check it; the client's reading of the types is `lib/machineapi`'s catalogue and OpenAPI tests |

The client's own rules (an unknown phase, capability, field or code) are tested in `lib/machineapi`, not by a scenario, since a scenario drives a server.

## What an implementation supplies

`Config` in `lib/machineapi/machineapitest` is what the scenarios need beside the API, and its fields' comments say what each is. A field is required by the scenarios this table names for it: such a scenario fails when the field is not set, and none is skipped, since a skipped scenario still lets `go test` pass and an implementation would then pass with its requirement unchecked. A requirement no `Config` field can reach is reported in the table above, under "Not checked".

| Field | Scenarios that fail without it |
| --- | --- |
| `Caller` | Every scenario |
| `Other` | Every scenario |
| `OtherRole` | `OtherRole`; `Info` and `Credentials` leave out their check of another role without it |
| `Zone` | Every scenario |
| `AliasDomain` | `Aliases` |
| `SharedAliasDomain` | `Aliases`, `Isolation` |
| `Spec` | Every scenario |
| `ExpireLog` | `CursorExpired` |
| `Timeout` | None; zero is 2 minutes |
| `Anonymous` | `Credentials` |
| `Token` | `Credentials` |
| `CallerKey` | `Credentials` |
| `CallerCert` | `Credentials`, `GatewaySecrets` (the caller a value is sealed for is its common name) |
| `Symlink` | `FileWrites`, `FileReads` |
| `Stall` | `ExecTimeout` |
| `Echo` | `ExecSessionStream`, `ExecSessionEnd`, `ExecSessionLimit`, `ExecSessionGone` |
| `ForgetOutput` | `ExecSessionGone` |
| `HTTP` | `UnknownField`, `NoHost`, `UnknownPath`, `GatewaySecrets` |
| `URL` | `UnknownField`, `NoHost`, `UnknownPath`, `GatewaySecrets` |
| `Forbidden` | `ForbiddenEgress` |

`ExpireLog`, `Token`, `Symlink` and `ForgetOutput` reach what the API has no operation for, `Stall` and `Echo` name a command the guest runs, and `HTTP` and `URL` send what the Go client cannot. An implementation outside this repository supplies them from its own side of the API, as the tests that run `Run` here do (`lib/machineapi/machineapifake/fake_test.go`, `orch/internal/orchd/machineapi_test.go`, `host/internal/api/singlehost_test.go`):

- `ExpireLog`: drop the events of `Caller`'s log, as the log's age would.
- `Token`: ask the signer, or whatever issues registration tokens, for a token for the name.
- `Symlink`: plant the link in the guest, through the implementation's own reach into it; where the guest of `Spec` has `ln`, an exec of `ln -sfn <target> <path>` through `Caller` does it.
- `Stall`: a command of the guest of `Spec` that writes its argument on stdout and then runs until it is ended; where the guest has `sh` and `sleep`, `sh -c 'printf %s "$1"; exec sleep 3600' sh <output>` is one.
- `Echo`: a command of the guest of `Spec` that writes what it reads on its stdin to its stdout as it reads it and ends with exit code 0 when its stdin is closed; `cat` is one, in a guest that has it.
- `ForgetOutput`: make the implementation hold the output of the caller's session from the end of what it has written, as a guest's retention would drop the oldest bytes, and return that offset.
- `HTTP` and `URL`: an HTTP client that presents `Caller`'s certificate, and the base URL of the server it reaches.
- `Forbidden`: a prefix the server under test was started with as forbidden to every Machine.

Beside `Config`, `GatewaySecrets` needs the server to hold at least one gateway key, as an operator gives orch one with `mvmctl gateway-key add` and as single-host mode reads the keys of its host's egress gateway, sluice. It seals to the first key `gateway-keys` answers, and opens nothing, so the private key stays with whatever gateway the implementation has, or with none.
