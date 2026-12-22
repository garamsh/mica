# ADR 0135: init writes the booted image's digest wherever a stored file pins one on a guest file, so an upgrade needs no hand-staged pins

> Status: superseded by [ADR 0144](./0144-naru-is-installed-and-upgraded-as-signed-deb-and-rpm-packages-that-run-its-daemons-as-systemd-units-and-the-guest-kernel-ships-as-a-package-with-its-sources.md)
> Date: 2026-12-06

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for garamsh/naru#504. It amends [ADR 0106](./0106-micads-guest-digests-are-rendered-at-each-write-from-the-booted-images-guest-json-so-an-upgrade-that-changes-the-guest-manifest-needs-no-new-configuration-amending-adrs-0010-and-0059.md) by reference: its consequence that a configuration stored before it needs one regeneration, and its rule that init reads nothing of a file without a template.

## Context

- A configuration stored before ADR 0106 holds micad's file as text, with the digests of the image it was made for. An upgrade across a changed guest manifest rolls it back until the operator stages new digests into it by hand (#504).
- A joined host's stored file is mode `0600`, which the Node API shows redacted, so the operator cannot edit it from what the host shows (ADR 0106, Context).
- A digest pinned on a file the image carries, other than that image's own, can only fail: the file cannot change without the image.

## Decision

1. **A file of `spec.files` without a template that is one JSON value and names a file of the guest manifest is written with the manifest's digest wherever it pins one.** A pin is `sha256` beside `path`, or `<key>_sha256` beside `<key>`, where the value of `path` or `<key>` is a path `guest.json` names. This holds at each write, at boot and in an apply.
2. **Nothing else changes.** The stored configuration is not rewritten. A file whose pins are the manifest's, a file that is not one JSON value and a pin on any other path are written byte for byte. A file written with a replaced digest is re-encoded, with its numbers as they were.
3. **A file that names the guest directory needs the manifest.** Where init cannot read it, the write is refused, as a template's is.

## Rejected alternatives

- **The upgrade rewrites the stored configuration before the reboot.** The old image does the writing and does not know the new bundle's digests without unpacking its initramfs, and a rollback would then boot the old image on the new digests.
- **The new slot rewrites the stored configuration into templates.** It needs a revision no operator made, and the rollback's image may predate templates.
- **Keep the hand step and document it.** It cannot be done on a joined host.

## Consequences

- The first upgrade of a host with literal pins holds, and a rollback boots the old image on its own stored text.
- `GET /v1/config` shows the stored digests, which can differ from the written file's.
- A stored pin on a guest path the new image no longer carries, as after a renamed kernel, is left, and micad refuses it; the trial rolls back.
- Init knows two spellings of a digest pin, and no service.

## Signs the decision was wrong

- An operator means a stale digest on a guest file to refuse a boot.
- A service pins a guest file in another spelling or another format than JSON.
