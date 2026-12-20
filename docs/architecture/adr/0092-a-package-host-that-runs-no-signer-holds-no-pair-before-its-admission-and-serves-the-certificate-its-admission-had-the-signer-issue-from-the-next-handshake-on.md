# ADR 0092: A package host that runs no signer holds no pair before its admission and serves the certificate its admission had the signer issue from the next handshake on

> Status: retired by PR #1250: the package-host cluster of the signer, orch and mvm-hostd was removed (garamsh/mvmd#1148); it was accepted
> Date: 2026-12-12

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for #977. It settles what [ADR 0091](./0091-a-new-cluster-of-package-hosts-is-bootstrapped-from-one-cluster-file-each-member-runs-the-signer-orch-and-hostd-serving-its-own-signers-pair-and-root-reaches-the-signer-through-its-socket-forwarded-over-ssh.md) left open in its Consequences: the first pair of a host that runs Machines alone, which has no signer of its own to issue it one.

## Context

- **`mvm-hostd` loaded `--cert` and `--key` at start.** Only a host whose own signer issues it a pair (`--signer-pair`, naru ADR 0125) had one with no init, so the fleet tests gave every other host a pair from the harness's test authority (`fleet.hostCA`), which orch's `--host-ca` trusted beside the signer's. No real host has that authority.
- **The admission already issues the host a certificate.** An enrolling host sends a certificate request for its own key; the admission has the signer issue a certificate for it, under the signer's host authority, for server and client use, with the host ID as its name (`IssueHost`). Orch verifies a host's certificate against that authority alone. The host used it only to report to orch and, from its first renewal, to serve (`api.Serving.Replace`, naru ADR 0122).
- **A host with no pair has nothing to serve before its admission, and nothing needs it to.** The host API's clients are operators and orch, and orch reaches a host only after its admission, by the address and name the admission recorded.

## Decision

**A package host that runs no signer starts `mvm-hostd` with `--admitted-pair` and no `--cert` or `--key`: the host API refuses every handshake until the host is admitted, and then serves the certificate the admission had the signer issue for the host's own key, kept in `serving.pem` beside the host's key, and each renewal of it.**

1. **No pair from any authority but the signer's.** With `--admitted-pair`, hostd does not read `--cert` or `--key`; its serving pair is empty (`api.NewPendingServing`) and a handshake fails with `ErrNoPair`. It needs `--orch-url`, which delivers the pair, and is not given with `--signer-pair`, which names another source.
2. **The enrollment delivers the first pair.** When the agent holds a certificate for the host's key, at the admission and at each start after it, and before it reports to orch with it, the agent gives the certificate and the key to the host API's serving pair (`enroll.Config.ServeEnrolled`), which stores them 0600 in one rename. A restart serves the stored pair at once, as it does after a renewal or a rotation (naru ADR 0077); one that is revoked is refused, as any stored pair is.
3. **The clients' authorities are a file the operator puts.** `--client-ca` is `/etc/mvmd/hostd/client-ca.crt`, the orch, operator and host authorities `mvmctl signer ca` prints; hostd takes the signer's host authority for its peers from orch once the revocation key has signed it (naru ADR 0136), as any host does. The revocation list is fetched from orch, which `--revocation-signer-socket` does from a local signer for a member.
4. **The cluster file names such hosts.** `hosts` lists them beside `members` with the same fields; they are checked with the members' names, addresses and prefixes, do not count toward etcd's odd number, and `mvmctl gen cluster-host --unit hostd` renders their flags, enrolling with the first member's orch. They run no signer and no orch, so the other units are refused for them.
5. **The procedure is `docs/operations/new-cluster.md`**, §A host that runs Machines alone.

## Options considered

- **A pair issued offline by root through the signer.** Root would issue each such host a pair by hand and copy it, and renew it by hand every year; the admission issues the same certificate for the host's own key, which never leaves the host, and the signer renews it.
- **A second listener with a bootstrap pair of the host's own, self-signed.** It would serve a pair no client can verify, and the enrollment, which needs the host API for nothing, would not use it.
- **Serve nothing but the enrollment until admitted, with the listener closed.** hostd's other work (the fence renewal, the networks) needs no client before the admission either, and a listener that refuses handshakes is one state fewer than a listener that opens late.
- **Keep the test authority.** It is the divergence the issue closes: the tests proved a path no real host takes.

## Consequences

- A host that runs Machines alone joins an existing cluster with an enrollment key and its pairing code, and no other secret; the fleet tests' hosts do the same, and `fleet.hostCA` is gone.
- The host API of an unadmitted host is unreachable. An operator who needs it reaches the host through its journal for the pairing code and through orch for its admission.
- The pair a host serves is the one it reports with, so a rotation or a renewal replaces both together, as it already does.
- The offline pair of an earlier `gen node` has no counterpart on a package host, so the fleet scenario that registered one by its serial now rotates the admission's pair.

## Signs the decision was wrong

- An operator needs the host API of a host before its admission, such as to read its hardware or its journal, and has no other way.
- The certificate an admission issues gains a name or an address a serving pair needs and the signer cannot give.
- A restart serves a pair its admission since replaced, because the stored pair and the key file drifted apart.
