# ADR 0106: Every package file of a release is signed with the project's OpenPGP key: an rpm signature in each .rpm, a detached .sig beside each Arch package and SHA256SUMS.asc over the rest, amending ADR 0080 items 10 and 11

> Status: accepted
> Date: 2026-12-12

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for #967. The decision to sign the packages with a dedicated key whose fingerprint garam.sh publishes is garamsh/discussions#9 (decision 4); making and keeping the key is the owner's, on the owner's PC (#952).

## Context

- **The release's package files were unsigned.** [ADR 0080](./0080-micad-and-the-host-daemons-ship-as-deb-and-rpm-packages-built-with-nfpm-run-as-systemd-units-in-mica-slice-behind-the-host-check-with-the-supervisors-outside-every-unit.md) items 10 and 11 had SHA256SUMS, its keyless cosign signature and the provenance cover the assets, and signed only the apt and dnf repositories, whose `.rpm` files were the assets with a signature header added. [ADR 0095](./0095-a-release-is-put-in-the-projects-s3-compatible-release-store-and-read-from-dl-garam-sh-with-no-github-releases-or-pages-amending-adr-0080-item-11.md) took the repositories, and with them the only use of `PACKAGES_SIGNING_KEY`, off the release path; the Arch package files ([ADR 0086](./0086-each-package-is-also-built-as-an-arch-package-file-that-a-release-carries-beside-its-deb-and-rpm-with-no-pacman-repository-amending-adr-0080-items-1-9-and-10-and-naru-adr-0143-item-3.md)) never had a signature, so `pacman -U` installed them only where `LocalFileSigLevel` let it.
- **A user checks against a fingerprint, not against GitHub.** The fingerprint is published on garam.sh (#952, garamsh/garam#2486); a release is read from dl.garam.sh, and there are no release notes since ADR 0095.
- **A tag publishes once** (ADR 0095 item 3): a run of a published tag compares its SHA256SUMS with the published one and fails if they differ, so whatever signing changes in the assets must come out the same on a second run.
- **Each format has its own reader of signatures.** rpm and dnf read an OpenPGP signature in the `.rpm`'s signature header; pacman reads a detached binary signature `<file>.sig` beside the package; dpkg and apt check no signature in a `.deb` file, only the repository's `InRelease`.

## Decision

**A `sign` job between the build and the publication signs every package file a release carries, with each format's own tool, and checks every signature with the public key alone before anything is published.**

1. **What is signed, and how.** Each `.rpm` gets a header signature from `rpmsign --addsign` (rpm puts an RSA key's in `RSAHEADER` and an EdDSA or ECDSA key's in `DSAHEADER`; the header it signs records the payload's SHA-256). Each Arch package gets a detached binary signature `<file>.pkg.tar.zst.sig` from `gpg --detach-sign`. The public key is written as `mica.asc`, armored. SHA256SUMS is then written again over every file, the signed `.rpm` files, the `.sig` files and `mica.asc` among them, in the order of the names' bytes, and signed as `SHA256SUMS.asc`, a detached armored signature, which covers the `.deb` files and every other asset. The digest is SHA-512. cosign's keyless signature of SHA256SUMS and the provenance attestation stay as ADR 0095 has them, over the signed files.
2. **The key.** It is the armored OpenPGP secret key in the secret `PACKAGES_SIGNING_KEY`, with its passphrase, if it has one, in `PACKAGES_SIGNING_PASSPHRASE`: secrets of the repository or of the environment `releases`, which the `sign` job deploys to so that only a `v*` tag reaches them. It holds one secret key; the signing key is the newest of it and its subkeys that can sign and is neither expired nor revoked, as gpg chooses. It is imported into a `GNUPGHOME` of its own, removed when the job's tool returns. Nothing in the repository makes, stores or names a key or its fingerprint.
3. **One date for every signature.** Every signature is dated at the time of the tag's commit, or at the signing key's creation if that is later (a signature older than its key is refused by the readers), through gpg's `--faked-system-time`. A signature of RSA or EdDSA, and of ECDSA as gpg makes it (checked with gpg 2.4.4 and libgcrypt 1.10.3, the runner's), depends only on the key, the data and that date, so a second run over the same build signs to the same bytes and the comparison of ADR 0095 item 3 still holds. The tool signs SHA256SUMS twice and fails if the two differ, naming the key.
4. **Checked with the public key alone, three ways, before the publication.** The Go check of `mica-pkgcheck -signed-by mica.asc <dir>` (`tooling/packages/internal/signature`, needing neither gpg, rpm nor pacman): `SHA256SUMS.asc` is a good signature by the key, every file is the one SHA256SUMS lists and every file is listed, each `.rpm` carries at least one header signature, each a good one by the key, and the payload its signed header names, each Arch package has a listed `.sig` that is a good signature by the key, and `mica.asc` is the key. Then rpm's own `rpmkeys --checksig` against an rpm database that imported only `mica.asc`, and `gpgv` against a keyring of only `mica.asc`. Any failure fails the job. The `publish` job checks the published `SHA256SUMS.asc` with the published `mica.asc` after the upload.
5. **Without the secret.** A pre-release (a tag with a `-`) is published unsigned, with a notice in the run; a release that is not a pre-release fails, in the signing tool and again in the `publish` job, which refuses its unsigned files.
6. **One tool behind one name.** `mica-pkgsign` (`tooling/packages/cmd/mica-pkgsign`, `internal/sign`) does the signing and the checks, run by `make sign-release VERSION=<tag>` over `build/release`, which the `sign` job calls on the assets the `build` job made; its output is the artifact the `publish` and `index` jobs read. Its tests sign stand-in packages built by `packaging/build.sh` with a throwaway key made in a temporary `GNUPGHOME`. The key's fingerprint is printed in the job's log and its run summary; what a user trusts is the fingerprint garam.sh shows, against which `docs/operations/install.md` has them compare `mica.asc` before they check any signature.

## Options considered

- **An in-file signature for the `.deb` (`dpkg-sig`, `debsigs`).** `dpkg-sig` is no longer packaged by Debian or Ubuntu; `debsig-verify` checks a `debsigs` signature only on a host that installed a policy file and keyring for the key, which no package manager does by itself, and apt checks the repository and not the file. SHA256SUMS.asc gives a `.deb` the same check a user runs by hand, and the signed apt repository returns under `apt/` (#989).
- **nfpm's own signing at build time.** nfpm signs `.rpm` and `.deb` with its own OpenPGP library from a key file, but the key would have to reach the `build` job, which runs the tree's tests and the guest kernel's build, and the signature would be one rpm did not make. rpmsign's is what rpm and dnf check.
- **Signing in the `build` job or in `make release`.** One job fewer, but the key would sit beside `make ci` and every build step. A job of its own runs only the signing tool with the key.
- **Signatures dated when they are made, with a comparison that skips them.** A second run would differ in every signature, so the comparison with a published release would have to read each `.rpm` without its signature header and drop the `.sig` files: an rpm-aware comparison for the published SHA256SUMS, which can no longer be compared as a file. One date per release keeps the comparison a `diff`.
- **A clearsigned SHA256SUMS.** One file instead of two, but `sha256sum --check` then reads the armour too; the detached `SHA256SUMS.asc` leaves SHA256SUMS as `make release` writes it.
- **Only gpg and rpm to check.** They are what a host runs and stay in the job, but a check that needs neither lets `mica-pkgcheck` verify a release anywhere Go runs, and is a second implementation that agrees with them.

## Consequences

- The owner adds `PACKAGES_SIGNING_KEY` and `PACKAGES_SIGNING_PASSPHRASE` (#952) before the first release that is not a pre-release; until then a pre-release's files are unsigned and say so.
- A signed release is 37 assets, the 10 `.sig` files and `mica.asc`, all listed in SHA256SUMS, with `SHA256SUMS.asc` and the cosign bundle beside it; `index.json` lists the `.sig` files and `mica.asc` as files of the release.
- A signature's date is its commit's, not the moment of signing; a key that expires before a later run of the tag fails that run, naming the key.
- ADR 0080 item 11's last sentence no longer holds: the release's `.rpm` assets carry a signature header, and the repositories of #989 start from them.
- `make ci` runs the signing tests, so the runner that runs it has gpg, gpgv, rpmsign and rpmkeys (`.github/actions/check-host`).

## Signs the decision was wrong

- A run of a published tag whose build is reproducible fails at the comparison: a signature changed between runs, so the date or the algorithm is not what item 3 assumes.
- dnf, rpm or pacman on a supported distribution refuses a signature this job made and its three checks accepted.
- Users ask for a `.deb` they can check without SHA256SUMS, or #989's repository needs the `.rpm` files unsigned.
- A release goes out without signatures although the key was set: the job read the secret from a place item 2 does not name.
