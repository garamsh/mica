# Upgrade a host

Move a running host or Node to the next release in place with the release's upgrade bundle, read whether it was kept, and what a refused upgrade leaves. It does not recreate a Node from a new boot disk, which a release's notes require when its kernel does not fit the trial slot of the installed image. The designs are [naru ADR 0025](../../architecture/naru/adr/0025-an-upgrade-is-a-bundle-posted-to-v1-upgrade-which-init-writes-to-the-trial-slot-and-the-trial-boot-promotes-when-healthy-and-rolls-back-when-not.md) and [init.md](../../architecture/naru/init.md).

`<caller>` is `--identity <person file> --passphrase-file <passphrase file> --host-ca <host authority file> --endpoint <address>`, a person file of a certificate the signer issued and the host authority it logged, from a cluster set up before the signer was removed (garamsh/mvmd#1148). Its certificate must be `root` or `operator` to send a bundle, `reader` or `automation` to read the status ([naru ADR 0100](../../architecture/naru/adr/0100-a-nodes-api-takes-a-signer-issued-certificates-role-from-its-unit-through-the-table-the-host-api-reads-and-a-joined-hosts-client-ca-holds-orchs-callers-authorities-beside-the-profiles-amending-adr-0080.md)). A host that joined from an install seed also takes `--server-name <host ID>`, since its certificate names its ID alone. A Node whose Node API serves a pair of another authority, which a `mvmctl` before `gen api-ca` was removed wrote, takes `--config <client file>` in place of `<caller>`, an admin's client file of that authority. `<release dir>` holds the assets `gh release download <tag>` writes. `TestRelease_AHostInstalledFromOneReleaseUpgradesInPlaceToTheNextAndKeepsItsData` (`tooling/qemu/tests/release_upgrade_test.go`, run by `make test-release-upgrade FROM=<dir> TO=<dir>`) runs steps 2 to 4, and the `TestNode_Upgrade…` tests of `tooling/qemu/tests/upgrade_test.go` run step 5.

## 1. Check the release and the Node

- Verify the release first ([verify-a-release.md](./verify-a-release.md)).
- Read the release's notes for the paragraph that tells Nodes of an earlier image to be recreated. When it is there, the bundle's kernel does not fit the Node's trial slot: recreate the Node from `naru-host-<tag>.qcow2` and stop here.
- Read the Node's slot and last upgrade:

```
mvmctl upgrade --status <caller>
```

It prints the `version`, the boot ID, the `slot` (`trial` from a trial boot until it is promoted, otherwise `default`) and an `upgrade` line with how the last upgrade ended, and a `reason` line when it did not end in a promotion.


## A host installed before naru ADR 0114

A seed written before [naru ADR 0114](../../architecture/naru/adr/0114-naru-runs-no-kubernetes-or-gaon-and-their-layouts-programs-images-tests-and-documents-are-removed.md) may carry `spec.controlPlane: true` or other retired fields, which a later release refuses, so the trial boot rolls back. Before sending the bundle, remove the seed drive, delete those fields from it, or regenerate it. A refused seed's boot log names the fields to delete.

- Remove it only when `mvmctl get config <caller>` shows a revision of 1 or more whose configuration has no `controlPlane: true`: with no seed the host boots its stored configuration, and a host with no apply has none.
- Otherwise delete the fields (`spec.controlPlane`, a service's `controlPlane` and `keptPair`, `spec.node`, `spec.network.bridgeNetfilter`; `controlPlane: false` may stay) or regenerate it with `mvmctl gen node`. A changed seed discards the stored configuration, so carry what was applied into the new one.

## 2. Send the bundle

```
mvmctl upgrade --bundle <release dir>/naru-host-upgrade-<tag>.tar --sums <release dir>/SHA256SUMS <caller>
```

`mvmctl` checks the bundle against `SHA256SUMS` before it dials the Node, and sends nothing when they differ. The Node writes the kernel to the trial slot, answers `the Node accepted the upgrade:` with the actions it took, and reboots.

## 3. Wait for the trial boot

The Node boots the trial slot once. It promotes the slot when every service it started has run 30 s without a restart, and rolls back when that has not happened 180 s after init started or when the boot sequence refuses.

## 4. Read the result

```
mvmctl upgrade --status <caller>
```

- Kept: the `version` is the release's, the `slot` is `default`, and the `upgrade` line reads `<old> -> <new>, promoted`. The data disk and the stored configuration are as they were.
- Rolled back: the `version` is the old one and the `upgrade` line says `rolled back`, with the `reason`; for a refused boot the reason is also in `TRIAL.WHY` beside the trial slot on the ESP until the default boot removes it ([naru ADR 0091](../../architecture/naru/adr/0091-a-trial-boot-that-gives-up-leaves-its-reason-in-a-file-beside-the-trial-slot-on-the-esp.md)). Read the service logs with `mvmctl logs <service> <caller>`, fix the cause, and send the bundle again.

## 5. What a refusal looks like

- A bundle whose digest, manifest or kernel size is wrong is refused with 400 and one over 4 GiB with 413; neither touches the boot slot in use.
- A Node whose configuration lists a system extension with no stored image built for the bundle's version is refused with 422; an entry without a digest is resolved to the image the bundle carries ([naru ADR 0084](../../architecture/naru/adr/0084-an-upgrade-bundle-carries-the-extensions-the-hosts-configuration-names-and-an-entry-without-a-digest-is-resolved-by-init-to-the-image-built-for-its-version.md)), and a refused upgrade that carried an extension removes the new one and keeps the old.
- An upgrade that cannot start now is refused with 409: read `mvmctl upgrade --status <caller>` and try again once the Node is settled.
