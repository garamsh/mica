# ADR 0106: An llm secret's key is put in only at the gateway's LLM listener, for a model it allows and within its limits, and the gateway counts each Machine's usage, amending ADR 0104

> Status: accepted
> Date: 2026-12-13

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for #1029. It adds a provider to [ADR 0104](./0104-a-secret-reaches-the-egress-gateway-sealed-with-hpke-to-a-cluster-gateway-key-bound-to-every-field-but-its-value-and-only-mvm-egress-opens-it-amending-adr-0081-item-6.md)'s sealed secrets and joins its item 10, whose body is not edited. The decision is the MVMD Lead's in #1029, from sauce's decision on garamsh/garam#2715. sauce's scope comment on #1029 limits it to API keys: a Claude subscription is logged in to inside the Machine, so its traffic is not intercepted.

## Context

- **What the caller wants.** A bot in a Machine calls its model engine with a token of its Machine, and the gateway host puts the organization's real API key in, with per-Machine usage, limits and allowed models (garamsh/garam#2715).
- **What a fixed secret does already.** mvm-egress opens a sealed value and puts it in place of a placeholder in a request to a host the secret allows, inside TLS it opens with the workspace's CA (ADR 0081 item 7, ADR 0104). It cannot tell one model from another, count tokens or hold a rate, and it puts the key in for any path of the host.
- **The subscription path.** A Machine that logs in to a Claude subscription reaches `api.anthropic.com`, `claude.ai`, `console.anthropic.com` and `platform.claude.com` on port 443. Today, without a secret for those hosts, the gateway carries them as tunnels it reads nothing of (naru/egress.md, "Intercepted destinations").

## Decision

**A secret of the provider `llm` holds a model API's key, sealed as any secret is. The gateway puts the key in only at a second listener of `mvm-egress`, the LLM listener, for a request that carries the binding's placeholder from the binding Machine and names a model the secret allows, within the secret's limits. It counts each Machine's usage from the answers, and never intercepts the model API's host for the secret.**

1. **The secret.** `provider: llm` with `llm: {provider, allowedModels, limits: {requestsPerMinute, tokensPerDay}}`. `llm.provider` is the model API, `anthropic` or `openai`, which names the header the key goes in: `x-api-key`, or `Authorization` as a bearer token. `allowedModels` holds 1 to 64 names of 1 to 128 visible ASCII characters with no quote or backslash, each named once. A limit absent or 0 is none. The secret names exactly one host, with no `*.`, and neither `body` nor `query`, since the key goes in a header and to that host alone. `llm` is refused with another provider, and is bound into the seal with the rest of the fields (ADR 0104 item 5), the models sorted. The Machine API adds it in spec release 9.
2. **Where.** Inside `mvm-egress`, which already opens the sealed values and holds them in memory alone, at the Machine's gateway address on port 8090 (`lib/wire.LLMPort`), over plain HTTP. It is opened and moved with the proxy's listener. hostd's input chain admits a Machine of the host to that port as it admits it to the proxy's, and drops anything else sent to either.
3. **The request.** A Machine sends `/llm/<secret>/<path>`, where `<secret>` is the name of its caller's llm secret it binds. The gateway sends `<path>`, with the query, to the secret's host over TLS that verifies the host with the host's trust store, at an address the address check admits (ADR 0081 item 4). The host must also be on the Machine's `gatewayHosts`, as a fixed secret's host must be to be put in. The gateway removes the request's `x-api-key` and `Authorization`, puts the key in, and asks for an uncompressed answer so that it can read the usage. The answer comes back as it is, a stream as it streams.
4. **The token.** The token is the binding's placeholder: the caller sets it, at random for each Machine, as it sets any placeholder (ADR 0081 item 6). The Machine sends it in place of the key, in `x-api-key` or as a bearer token. The gateway takes a request only when its source address is the Machine's, which hostd's forward chain makes unforgeable, and its token is that Machine's binding's, compared in constant time. A wrong or absent token is 401, a source that is no Machine's is 403, and a secret the Machine does not bind is 404. A table that no longer holds the Machine's binding, because the Machine stopped or dropped it, drops the token and the opened key with the rules it replaces (ADR 0104 item 8), and a replaced sealed value takes effect at the next table (ADR 0104 item 9).
5. **Models and limits.** A request whose JSON body names no model the secret allows is refused 403 and reaches no host. A request past a limit is refused 429 with `Retry-After`. `requestsPerMinute` counts the Machine's requests through the secret in each UTC minute. `tokensPerDay` counts the input and output tokens of the answers in each UTC day, and a request is taken while the day's count is below the limit, so the request that crosses the limit is carried and the next is refused. The counts are in memory, per Machine and secret, and a restart of `mvm-egress` starts them again. A body above 32 MiB is refused 413.
6. **Usage.** The gateway reads `usage` from each answer, streamed or not: an Anthropic-shaped answer's `input_tokens` with its cache's, and `output_tokens`, and an OpenAI-shaped one's `prompt_tokens` and `completion_tokens`. In a stream it reads each `data:` line and keeps the largest count each gives, since a stream's later events count the output so far. It counts each Machine's carried requests, input and output tokens, and refused requests (model or limit), per secret, model and minute. A refusal for the token or the source is not counted, since it names no binding.
7. **How the counts join ADR 0104 item 10.** The counts of a minute are an `egressapi.LLMUsage` and a limit hit an `egressapi.LLMLimit`. Each names the workspace, which is the Machine's id, the secret and the model, and never a prompt, an answer, the key, the token or the path. Until #1031 builds item 10's path, the gateway logs each minute's counts once the minute ends (`egress llm usage`) and each limit hit (`egress llm limit`). #1031's host records take these two kinds beside the secret use counts, with no change to them. The Machine events `machine.llm-usage` and `machine.llm-limit` are added with that path, in the pull request that builds it.
8. **Not intercepted.** An llm secret's host is not among the destinations the workspace's CA is made for (ADR 0081 item 13). A `CONNECT` to it, from a Machine that binds the secret or not, is a tunnel the gateway reads nothing of, as it was before. A subscription login therefore reaches its hosts as it does today, when they are on the Machine's list.
9. **Nothing of the request is recorded.** The gateway's line for each request holds the Machine's address and id, the secret's name, the model, the status and the token counts, and no path, query, header value, prompt or answer (ADR 0081 item 8).

## Options considered

- **A separate daemon for the LLM gateway.** It would need the opened keys from `mvm-egress` over IPC, which widens where a key is held in plaintext (the Lead's decision on #1029).
- **Put the key in on the intercepted proxy path, as a fixed secret.** That path cannot refuse a model or count tokens without parsing every request to the host. It would also intercept the subscription's traffic to `api.anthropic.com` for a Machine that binds an API key.
- **A token hostd draws at random and puts in the Machine.** It would need a way into the Machine other than the binding's placeholder, which the caller already gives the Machine, and the Lead's decision names the placeholder of #1026.
- **Event types now, with a path of this pull request's own.** It would build a second path from `mvm-egress` to orch beside #1031's, which item 10 decides is one.

## Consequences

- A Machine's model calls go to its gateway address, `http://<gateway>:8090/llm/<secret>/`, and not to the model API's host. A client is set up by its base URL and the placeholder as its key.
- A change of an llm secret's models or limits needs a new seal, as a change of any other field does (ADR 0104 item 5).
- Limits hold per host's gateway: a Machine moved to another host starts its minute and day again there, and so does every Machine of a host whose `mvm-egress` restarts.
- A model API whose answer names its usage in another shape counts no tokens, so its `tokensPerDay` never refuses.
- Until #1031's path is built, a caller reads no usage, and only the gateway host's journal holds it.

## Signs the decision was wrong

- Callers need limits that hold across hosts, or across a gateway restart, as bots move between hosts.
- A model API the callers use streams its usage in a shape the gateway does not read, so its tokens go uncounted.
- Machines need to reach a model API through the gateway with more than one key at once, or with a model the caller does not know beforehand.
- The subscription's login hosts are reached through the LLM listener rather than tunnelled.
