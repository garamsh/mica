# lib/sealed

Seals a secret's value to an egress gateway key, and opens it (ADR 0104): HPKE in base mode (RFC 9180) with DHKEM(X25519, HKDF-SHA256), HKDF-SHA256 and ChaCha20-Poly1305, from Go's `crypto/hpke`.

- `Seal(pub, info, plaintext)` and `Open(priv, info, sealed)`: a sealed value is the encapsulated key followed by the ciphertext, in standard base64. A value that does not open is `ErrNotOpened`, whatever was wrong.
- `Fields.Info(label)`: the HPKE info binding every field of a secret but its value, its label, a zero byte and the RFC 8785 encoding of those fields. `ValueLabel` is for a value and `ClientSecretLabel` for an OAuth client secret.
- `KeyID(pub)`: a key's ID, the SHA-256 of its 32 bytes in lowercase hexadecimal.
- `ParsePublicKey` and `ParsePrivateKey` read the PEM files openssl writes.
- `CheckForm(sealed, max)`: what can be checked of a sealed value without the private key.

Linked by `lib/machineapi`, `orch/`, `host/` and `egress/` (`docs/architecture/naru/structure.md`). It imports only the standard library.
