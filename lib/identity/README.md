# lib/identity

What naru's authorities and their callers agree on, in pure Go with the standard library's crypto (plus scrypt from `golang.org/x/crypto`).

- Roles `root`, `operator`, `reader`, `automation`, `host`, and `orch`, carried in a certificate's one OrganizationalUnit: `RoleOf`, and `Authenticate`, which turns verified chains and a revocation list into an `Identity`.
- The revocation list, signed JSON from the Ed25519 revocation key: `SignCRL`, `VerifyCRL`, `CRL.CheckSeq`, `CRL.CheckChain`, the callers and the people it revokes by name (`CRL.CheckCaller`, `CRL.CheckPerson`), and the key's PEM: `ParseRevocationPublic`, `EncodeRevocationPublic`.
- `RevocationList`, the list a process checks certificates against: fetched from a `CRLSource` (`SocketSource` for a local socket), refreshed after a TTL, kept on disk for a restart within `MaxAge` (`DefaultMaxAge`, 10 minutes), never replaced by a lower seq, and failing closed with `ErrNoRevocationList` or `ErrStaleRevocationList`. `Check` and `VerifyConnection` are what a server's `tls.Config` calls for its clients.
- `PeerCheck`, the one verification a naru TLS client makes of a server: the chain, the name rule of naru ADR 0061 and, when it has a `RevocationList`, the revocation check (naru ADR 0062). `KeyPinnedTLS` is the client a person's authority file makes: it trusts the file's authorities and every re-signing of one under its key the server presents (`Resigns`, naru ADR 0124).
- The person file, encrypted by a passphrase (scrypt N=2^15, r=8, p=1; AES-256-GCM): `DecryptPerson`.
- The signed request a caller sends the Node API: `SignRequest`, `VerifyRequest` (the action, an expiry and a body, signed with the caller's key and certificate).

Linked by `lib/init`, `lib/layout`, `mvmctl` and `tooling/qemu`. The signer, orch and the Machine API that issued and took the rest were removed in garamsh/mvmd#1148; what is left goes with the host OS in garamsh/mvmd#867.
