# ADR 0124: a person renews its certificate for a new key in its last 90 days, the renewal revokes the old one, a person is revoked by name, and a person's authority files trust the authority by its key, superseding ADR 0121 in part

> Status: retired by PR #1250: mica-signer was removed with the old cluster (garamsh/mica#1148); it was accepted
> Date: 2026-11-28

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for garamsh/naru#412, as part (d) of the six pull requests in the PM's decision 2 that [ADR 0121](./0121-the-signer-makes-and-holds-its-authorities-signs-each-again-under-its-key-two-years-before-it-ends-and-an-enrollment-key-enrolls-one-host-within-a-day-superseding-adr-0040-in-part.md)'s context records. It builds ADR 0121 item 7's "Root and each operator renew theirs from their own device", for every person role, and item 4's refresh of the people's files. It supersedes in part ADR 0121 item 4, "A holder of a pool takes the authorities' certificates from `GET /v1/ca` and adds them to its pool", for the people's files: a person's file is not added to, and it trusts the authority by its subject and key (item 6).

It extends [ADR 0116](./0116-a-caller-registers-once-with-a-one-time-token-root-asks-the-signer-for-and-a-key-it-makes-where-it-runs-and-renews-its-own-certificate-superseding-adr-0108-item-4s-issuance.md)'s renewal for a new key and its revocation by name to people, in an entry of the list of their own. ADR 0116's `callers` entry is not changed, and the rest of ADR 0121 stands. Neither body is edited.

## Context

- **A person is root, an operator, a reader or an automation** (`identity.IsPersonRole`). The signer issues each a certificate under the operator authority for a year, and the person keeps it with its key in an encrypted person file. Until this record, only root renewed one, by issuing a new one (`naructl operator add`), and root's own was renewed only by the recovery key.
- **A person's key lives on the person's device.** Nothing is derived from it and nothing else holds it, so a renewal can be for a new key, which a stolen copy of the old file does not have.
- **A person reaches orch, the signer, or both.** Most operators reach only orch's API. One on the control host reaches the signer's socket, or the signer through a Node's API.
- **A person's authority files are PEM certificates of an authority:** `--orch-ca` for orch, and `--host-ca` for a host. After the signer signs the authority again under its key (ADR 0121 item 3), the file's certificate still verifies until it ends, and then every command that uses it fails. Orch presents its leaf and its authority's latest certificate (ADR 0123 item 3); a host presented its leaf alone.
- **A serial revocation reaches only certificates some signer recorded.** A renewal is recorded where it was issued. Root revoked by serial at reissue-root only the root serials of the signer that took the request.
- **The PM's decisions on the design (2026-11-28).** The design was approved with these answers:
  - (i) the renewal revokes the old certificate, in the same signing of the list as the renewal's nonce, so a stolen old file does not keep working for up to 90 days after the holder renewed. The nonce names the new key's thumbprint, so a lost answer is recovered by asking again for the same key; another key is refused. Both cases are tested;
  - (ii) an explicit renew, and a warning from every command that opens a person file in its window;
  - (iii) the window is 90 days;
  - (iv) people are revoked by name through an entry of the list, not a per-signer registry, and a verifier older than this release, which ignores the entry, is named in the release notes.
- **The PM's decisions on the review of garamsh/naru#459 (2026-11-28).** The review found that the design as first built let a renewal outlive a revocation, and the PM decided:
  - F1: a renewal is answered again for its key for 24 hours at most, not until the old certificate ends, so a revocation of the renewal by serial holds once that window has passed;
  - F2: a revocation by name follows a certificate's lineage, not its NotBefore, so a renewal another signer issued after the revocation, within the sync interval, is revoked too. The lineage is a URI SAN, not a private extension: an extension needs an OID, naru holds no Private Enterprise Number, and a UUID arc under `2.25` is too large for Go's parser, which refuses the whole certificate;
  - F3: a retry is decided by an exact lookup of its own nonce, and two renewals of one certificate for two keys are logged and raised as an event;
  - F4: hostd's maintenance listener presents its authority's latest certificate as the host API does;
  - F6: a reissue of root that the list would revoke at once is refused.

## Decision

1. **A person renews its certificate for a new key.**
   - The person makes a new key on its device and signs `renew-person` (`identity.ActionRenewPerson`) with its current key and certificate. The body (`identity.PersonRenewal`) is a certificate request for the new key.
   - The signer's `POST /v1/person-renew` verifies the request against the operator authority and requires a person role. A request for the current certificate's key is 400.
   - The new certificate has the current one's CN and role, client authentication only, and lives a year. Its serial is recorded with the role in `issued.json`.
2. **The window is the last 90 days.** `identity.PersonRenewWindow` is 90 days. A renewal earlier than that is 409 (`identity.ErrPersonNotDue`). A certificate that has ended renews nothing: root issues the person a new one, and the recovery key reissues root.
3. **The renewal revokes the certificate it renewed, and a lost answer is asked for again.**
   - In one signing of the list the signer takes the nonce `renew-person:<serial>:<thumbprint>` (`identity.PersonRenewalNonce`) for 24 hours, or until the old certificate would have ended if that is sooner, and puts the old serial on the list. The thumbprint is the unpadded base64url SHA-256 of the new key's SubjectPublicKeyInfo (`identity.KeyThumbprint`).
   - Within those 24 hours a request signed by the certificate, for the key its own nonce names, is answered again with a further certificate for that key, though the certificate that signed it is revoked. The signer looks that nonce up exactly. A request for another key is 403, because the renewal revoked the serial that signs it, as is one from a certificate revoked otherwise, and after the 24 hours the old serial's revocation refuses every request.
   - **A person's certificate is revoked by name, not by serial.** Within the 24 hours, revoking a renewal by serial is undone by the next retry, which issues another serial. `--serial` on a renewed certificate holds only once that window has passed.
   - The list is checked under the lock every revocation and renewal takes, so a revocation that lands between the verification and the issue ends the renewal.
   - Orch's sync carries the nonce and the serial to every signer, so a copy of the old file renews nothing anywhere the list reaches.
4. **Root or an operator revokes a person by name.**
   - `POST /v1/revoke-person` (root or an operator; body the name) sets the list's `people` entry for the name to the NotBefore a certificate issued then has, which the signer backdates a minute.
   - **The entry revokes a lineage.** Every person certificate carries one URI SAN, `urn:naru:person-since:<RFC 3339, UTC>` (`identity.PersonSincePrefix`): root's issue, and reissue-root, set it to the certificate's NotBefore, and a renewal copies it exactly from the certificate it renews. `identity.Authenticate` refuses a person certificate of the name whose lineage began at or before the entry, at the signer, orch's API, hostd and the Node API, so a renewal is revoked with every certificate it descends from, whichever signer issued it and whenever. A certificate root issues after the entry begins a lineage of its own and is valid.
   - A person certificate with two such SANs, or one that does not parse, is refused (`identity.ErrFormat`). One issued before this record carries none, and its lineage is its NotBefore.
   - **The clocks of two signers bound it.** The entry and the lineage are times two signers' clocks stamped. A signer whose clock is ahead by *s* issues, in the *s* before a revocation elsewhere, lineages that begin after it; one whose clock is behind by *s* revokes, in the *s* after, the lineages it begins, root's replacement for the person among them. That is the bound ADR 0116's callers have.
   - Only root revokes root by name, as only root revokes a root serial.
   - Orch's sync carries the entry, and of two times for one name the later stands.
   - `naructl operator revoke --name` sends it.
5. **Reissuing root revokes root by name.** This extends [ADR 0051](./0051-the-recovery-key-signs-a-once-only-request-for-a-new-root-certificate-and-the-signer-revokes-every-root-serial-it-recorded.md). `POST /v1/reissue-root` also sets `people["root"]` to a second before the NotBefore of the root it issues, so a root renewal another signer issued, which this signer holds no serial of, is refused too. A later entry already there stands, and while it would revoke the root about to be issued, the reissue is 409 and names the entry's time, so the holder of the recovery key asks again after it.
6. **A person's authority files trust the authority by its subject and key.**
   - A connection's roots are the file's certificates and every certificate the server presents that re-signs one of them under its own key, by the rule hostd and orch already share (`identity.Resigns`). The chain is verified with the leaf naming the server (`identity.KeyPinnedTLS`). A certificate of the authority's name under another key, or of its key signed by another, is never a root.
   - naructl uses it for `--orch-ca`, the console among the commands, and for every host or Node API client file, a person file's `--host-ca` among them.
   - The host API, and hostd's maintenance listener, present the leaf followed by the certificate of `--client-ca` and its store that signed the leaf and ends last.
   - So a person's files outlive a re-signing with no edit. Nothing is added to them.
7. **naructl renews a person file and warns of one due.**
   - `naructl operator renew --identity <file> --passphrase-file <file>` goes through orch (`--orch-url` with `--orch-ca`) or to the signer (`--socket`, or `--config` with `--endpoint`).
   - Before it asks, it keeps the new key, with the certificate it renews, encrypted under the same passphrase in `<file>.renewing`. A run that finds one for the file's certificate asks for that key again, so a run whose answer was lost asks for the same key.
   - It checks the answer is for the new key under the person's name, replaces the file whole by a rename, mode 0600, under the same passphrase, and then removes `<file>.renewing`. Until the rename the old file stands.
   - Every command that opens a person file in its last 90 days warns that it is due and names `operator renew`, and one whose certificate has ended says root issues a new one.
8. **Orch passes on a person's renewal.** Orch's `POST /v1/people/renew` takes a renewal a person signed with the certificate it connects with, byte for byte, as `POST /v1/hosts/renew` takes a host's (ADR 0122), and passes it to its signer. Orch reads nothing else of it; the signer verifies it.

## Options considered

- **The old certificate stays valid beside the new until it ends,** as a caller's does (ADR 0116). Rejected by the PM: a stolen old file would keep working for up to 90 days after the holder renewed.
- **Revoke the old certificate at renewal with a plain once-nonce.** Rejected: a person whose answer was lost would hold only a revoked file and need root. The thumbprint in the nonce lets the same request be answered again, and only for the key it named.
- **Renew under the same key,** as a host and an orch member do. Rejected: nothing is derived from a person's key, the key never leaves the device, and a stolen old file could then renew as often as the holder.
- **Renew silently inside other commands.** Rejected: a person file can sit on read-only or removable media, and a secret file should not be rewritten as a side effect.
- **A per-signer registry of people's serials,** as `orchs.json` is for orch members. Rejected: a renewal at another signer would be missed, which is what ADR 0123 item 5 has to work around. The list's entry reaches every signer and verifier.
- **Store re-signings beside a person's file,** as hostd and orch keep a store. Rejected: a person's files are copied between devices and held read-only, and a store would be one more file per device to keep. The server presents the re-signing in every handshake.
- **A retry answered until the old certificate ends.** Rejected in the review (F1): anyone holding the old file and the new key could mint a further serial at will for up to 90 days, past a revocation of the renewal by serial.
- **A by-name revocation that compares NotBefore.** Rejected in the review (F2): a renewal another signer issued in the sync interval after the revocation has a later NotBefore, and stood for a year.
- **A private extension for the lineage.** Rejected: it needs an OID, naru holds no Private Enterprise Number, and Go's parser refuses a certificate with a `2.25` UUID arc. A URI SAN needs nothing registered, Go parses it, and only naru reads it.
- **Orch takes a revoked serial for the renewal route,** so a lost answer is asked for again through orch after orch's list has the revocation. Rejected: orch's authentication would then have a route a revoked certificate reaches.

## Consequences

- Root, operators, readers and automations renew their own certificates in the last 90 days, from their own devices, and the old certificate stops working when the renewal lands.
- **A lost answer through orch is asked for again only until orch's list has the revocation.** Orch refuses the revoked certificate on its own API from then on. The person then asks the signer, which a person who reaches only orch cannot, and root issues a new certificate instead.
- **Two signers can renew one certificate for two keys** within the sync interval, each before the other's list reaches it. Both renewals stand, each holder's retry is answered for its own key, and a third key is refused. The merged list then holds two live renewal nonces for one serial, which a copy of the file in another hand explains: the signer logs an error, and orch's sync logs it and appends `person.renewed-twice` with the serial and the two thumbprints. The operator revokes the person by name.
- **A verifier older than this release ignores the `people` entry,** and the lineage SAN. A person revoked by name stays valid there until it is upgraded. The release notes say so.
- **A person revoked by name and issued again keeps the entry.** The name's new certificates are valid, because they are issued after it.
- The signer gains `POST /v1/person-renew` and `POST /v1/revoke-person`, orch `POST /v1/people/renew`, and naructl `operator renew` and `operator revoke --name`. `lib/identity`'s list gains `people`, and the package gains `KeyThumbprint`, `KeyPinnedTLS`, `PersonSince`, `PersonRenewalNonce`, `CRL.LiveNonce` and `CRL.PersonRenewalConflicts`. Orch gains the event `person.renewed-twice`.

## Signs the decision was wrong

- People lose renewal answers through orch often enough that root's re-issue is routine: orch should pass a retry on.
- Persons ignore the warning until their certificates end: the renewal should be automatic where the file is writable.
- A person revoked by name keeps working at a verifier older than this release, and the operator did not know: the release note is not enough.
