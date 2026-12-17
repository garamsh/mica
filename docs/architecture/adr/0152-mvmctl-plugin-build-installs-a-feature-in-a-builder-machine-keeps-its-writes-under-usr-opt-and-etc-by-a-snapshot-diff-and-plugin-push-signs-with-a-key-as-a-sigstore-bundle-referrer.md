# ADR 0152: `mvmctl plugin build` installs a Feature in a builder Machine, keeps its writes under /usr, /opt and /etc by a snapshot diff, and `plugin push` signs with a key as a Sigstore bundle referrer

> Status: accepted
> Date: 2026-12-17

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0122](./0122-a-workspace-plugin-is-a-signed-erofs-extension-layer-hot-plugged-as-a-read-only-disk-and-merged-over-usr-opt-and-etc-by-the-guest-agent-chosen-by-an-annotation-on-the-sandbox-amending-adr-0118.md) item 1 fixes a plugin's artifact and media types, and item 5 has `mvmctl plugin build` run a devcontainer Feature's `install.sh` in a builder VM on the base image, keep what it wrote under `/usr`, `/opt` and `/etc` and its `containerEnv`, refuse other writes, entrypoints and lifecycle commands with the paths named, and resolve `dependsOn` and `installsAfter`. garamsh/mvmd#1125 asks for that command, `plugin push` with optional cosign signing, and the format's types in `lib/`, reusing the converter's EROFS. Left open: where the format's types live, how the builder VM is run and the difference taken, what a Feature may write that is neither kept nor refused, where the EROFS is made, and how a signature is stored.

## Decision

1. **The format is `lib/plugin`**, a library module importing nothing of mvmd: the artifact and media types of ADR 0122 item 1, the config blob's Go type and its JSON schema (`config.schema.json`), and the tag a plugin is published under, `<version>-<os ID>-<VERSION_ID>-<architecture>`. The config holds the name and version (the Feature's id and version), the base (os-release `ID` and `VERSION_ID`, the OCI architecture and the base image's digest reference), the environment, the services, what it requires, the Feature it was built from, and every Feature the build installed in order, each with its reference, manifest digest, option values, option schema, `dependsOn` and `installsAfter`.
2. **The builder VM is a Machine of the Machine API.** `mvmctl plugin build` calls it as a caller, with the caller's certificate: it creates a Machine on each base whose egress reaches the internet, copies each Feature in and runs its `install.sh` as root with `devcontainer-features.env` (the options under the specification's variable names and the `containerEnv` of the Features before it) and `_REMOTE_USER` root, reads files in pieces below the API's 16 MiB, and deletes the Machine whatever happens. The base needs GNU find, tar and coreutils. A Feature's own output stays in the Machine; only the end of it is shown when `install.sh` fails.
3. **The difference is two snapshots of the root.** `find / -xdev` lists every entry's type, mode, owner, size, time and link target before the first install and after the last; mvmctl compares them, a directory by its type, mode and owner only. Writes and removals under the scratch trees (`/tmp`, `/var/tmp`, `/run`, `/var/run`, `/var/cache`, `/var/log`, and the package databases `/var/lib/apt`, `/var/lib/dpkg`, `/var/lib/rpm`, `/var/lib/dnf`, `/var/lib/yum`, `/lib/apk/db`) are dropped: a layer merged over a workspace must not replace its package database. A machine's own secrets (`/etc/ssh/ssh_host_*`, `/etc/machine-id`, `/etc/shadow-`, `/etc/gshadow-`) are dropped and named. Writes under `/usr`, `/opt` and `/etc` are kept with the directories above them; any other write, a home's included, and any removal of the base's entries refuse the build, naming at most 40 paths. A Feature that sets `entrypoint`, a lifecycle command, `mounts`, `privileged`, `capAdd`, `securityOpt` or `init` is refused before any Machine is made, since a layer runs nothing and changes no container setting.
4. **The layers are made on the caller's machine with the converter's mkfs.erofs.** The builder's tar of the kept entries is split into the usr layer (`usr/`, `opt/`) and the etc layer (`etc/`), refusing an entry the diff did not keep and a hard link across the two; the etc layer gains `/etc/profile.d/mvmd-plugin-<id>.sh` exporting the merged `containerEnv`, and is left out when it holds nothing. Each tar becomes an EROFS by `mkfs.erofs` with the arguments of the converter's one run (`converter/crates/converter/src/mkfs.rs`) and a filesystem UUID taken from the tar's SHA-256, so the same tar gives the same image. The result is an OCI image layout, one tagged manifest per base.
5. **`plugin push` copies the layout and may sign.** Each tag is copied to the repository with the Docker configuration's credentials. With `--sign-key`, an unencrypted PEM ECDSA P-256 private key as cosign makes, it pushes a Sigstore bundle whose message digest is the manifest's digest, as an OCI 1.1 referrer manifest of the bundle's media type with the plugin as its subject, as cosign v3 stores one; this is what `lib/trust` verifies against a trusted key ([ADR 0149](./0149-a-clusters-trustpolicy-is-one-cluster-scoped-resource-named-default-and-lib-trust-checks-a-sigstore-bundle-or-a-notation-signature-the-caller-fetched-refusing-nothing-unless-a-signature-is-required.md) item 3). A keyless or Notation signature is made with `cosign sign` or `notation sign` after the push.
6. **`dependsOn` is installed, `installsAfter` only orders.** The `dependsOn` closure is fetched by OCI reference and installed before what depends on it, with the options it names; a Feature depended on twice with different options is refused. `installsAfter` orders only Features the closure already holds, compared without tag or digest. Ties go by reference; a cycle is refused. Everything installed lands in the one plugin and is recorded in its config.

## Consequences

- Building needs a Machine API caller and a host with KVM; the unit tests cover the diff, the split, the refusals, the manifest and the signature without one.
- A Feature that installs packages with apt or dnf yields their files but not their database entries, so the workspace's package manager does not know them.
- An official Feature that writes into a home or `/var` outside the scratch trees is refused until the Feature changes.

## Signs the decision was wrong

- Official Features are refused for writes the scratch list should have dropped, often enough that builders ask to widen it.
- Bases without GNU find or tar are common among the bases users want.

## Options considered

- **The upper directory of the builder's overlay as the difference.** Exact and fast, but after the switch root the guest does not see it, and it ties the build to the Guest Agent's layout.
- **The converter microVM for the EROFS.** The same code path as images, but only mvmd's daemon starts it, behind no API a caller reaches; its mkfs.erofs and arguments are what make the image, and they are reused.
- **mkfs.erofs in the builder VM.** The base would need erofs-utils or a copy sent in, and the result would depend on the base's version.
- **Signing by running the cosign CLI.** It adds keyless signing, but one more program to install and pin; `lib/trust`'s format is a Sigstore bundle, built here from its protobuf types (sigstore-go's signer pulls in the deprecated `golang.org/x/crypto/openpgp`, which govulncheck reports), and keyless stays one `cosign sign` away.
