# lib/machineapi

The entry point for anyone who implements or calls naru's Machine API, `machines/v1alpha1`: its request and response types, a Go client, the conformance test, and an in-memory implementation. The module requires no other naru module, so a caller outside this repository requires it alone.

## Where each part is

- **Specification**: `docs/architecture/naru/machines.md` §The API, whose requirements are numbered `[MA-<n>]`, with these types. The package documentation (`doc.go`) states the compatibility rules (naru ADR 0108 item 2, naru ADR 0134).
- **Discovery**: `GET /machines/v1alpha1/info` answers a server's version, spec release and capabilities; `Client.Info` calls it. A caller uses an element a later spec release added only against a server of that release or later.
- **Wire description**: [openapi.yaml](./openapi.yaml) is the OpenAPI 3 description of the API, which a test here compares with these types.
- **Conformance**: [conformance.md](./conformance.md) maps each requirement to the `machineapitest` scenario that checks it, and says what no scenario checks.

## Implement the API

- Run `machineapitest.Run` against your server. It drives the implementation through the client alone; the `Config` it takes is what a scenario needs of the implementation, its hooks (`ExpireLog`, `Symlink`, `Token`, `ForgetOutput`) are how a scenario reaches what the API does not expose, and `Stall` names a command of the guest that runs past its timeout. [conformance.md](./conformance.md) names the scenarios that fail without each field.
- `machineapifake` is the in-memory implementation that passes it, the reference implementation that stands as the second beside orch until v1 (naru ADR 0108 item 2). `machineapifake.Start` serves one over mutual TLS, with registration tokens from `Token` and an `AnonymousClient` to register with.
- `Spec.Check`, `SameSpec`, `Spec.Redact`, `CheckAliasHostname`, `CheckAliasCertificate`, `CheckGatewayHost` and `SecretRequest.Check` are the rules every implementation applies, defined once here.
- A secret takes, from release 6, its `body` and `query` opt-ins (off) and a `provider` (`fixed`, `githubApp` or `oauthRefresh`) with that provider's fields; an OAuth client's secret is held and answered `<set>` as a value is.
- A secret's value goes into no answer, refusal, event or log line (MA-52). The scenarios check the answers; check your own logs after `Run` for `machineapitest.SecretMarker`, which every value the scenarios put begins with.
- The first stable version, v1, needs a second production implementation that passes the conformance test.

## Call the API

- `machineapi.New(base, httpClient)` returns a client; the caller's `http.Client` carries its caller certificate.
- `Register` spends a one-time registration token for the certificate of a key the caller made, through a client that carries no certificate. `Renew` signs a renewal with the caller's current pair in its last 30 days, once per certificate and for a new key (naru ADR 0116).
- A refusal or failure is a `*machineapi.Error` carrying the status, the message and the code.
- The client reads what a later release added as the string or absence the compatibility rules name: an unknown phase is `unknown`, an unknown capability is absent.
- `signedrequest` is the form of the signed request a renewal is, which `lib/identity` re-exports; it uses the standard library alone.

## Who links it

`orch` serves the API (`orch/internal/orchd`, whose test runs `machineapitest.Run`), and a use's provider requires the module as the caller; for garam, that is garam-bot's workspace provider.
