# ADR 0102: The internal names of naru are renamed to MICA before the first release: the configuration apiVersion, the disk-stream media type, the packaged guest kernel and the build and test variables

> Status: accepted
> Date: 2026-12-12

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for #993. sauce instructed on 2026-12-12 that names left over from merging naru into this repository are cleaned up before the first release. The visible names (metrics, host labels, the caller token prefix) were renamed by #994. The paths are a separate change (ADR 0101).

## Context

- **No release exists.** No operator holds a configuration, a stream or a package of the old names, so none owes compatibility to them.
- **Writers and readers of the configuration live in several places.** `lib/layout`, `mica seed` and the QEMU harness write a `NodeConfig`; init reads it and accepts one `apiVersion` only.

## Decision

1. **The configuration's `apiVersion` is `mica.garam.sh/v1alpha1`.** Every writer (`lib/layout`, `mica/internal/seed`, `tooling/qemu/internal/node`) and init's reader (`lib/init/config.APIVersion`) use it. Nothing reads the old value: a `NodeConfig` of `naru.garam.sh/v1alpha1` is refused with init's existing error, which names the accepted value.
2. **The disk stream's media type is `application/vnd.mica.disk-stream`.** The host serving it and the host fetching it share one constant.
3. **The guest kernel in the micad package's `guest.json` is named `default`.** `default_kernel` is `default`. The file's path under `kernels/` is the image's and is not renamed here.
4. **The build and test variables outside `image/` and `lib/init` take the prefix `MICA_`:** `MICA_ROOT`, `MICA_TESTROOT`, `MICA_IMAGE_DIR`, `MICA_GUEST_DIR`, `MICA_UPGRADE_DIR`, `MICA_FROM_RELEASE_DIR`, `MICA_TO_RELEASE_DIR`, `MICA_VERSION`. The Makefile also exports `NARU_VERSION`, because `image/pkgs` reads that name; `NARU_TEST_ROOT`, `NARU_PKGS_NO_CACHE`, `NARU_GO_VERSION`, `NARU_BUILDER` (read in `image/`) and `NARU_TEST_CGROUP_ROOT` and `NARU_NAMESPACE_CHILD` (read in `lib/init`) keep their names until those directories are removed or renamed.

## Consequences

- A Node configured with the old `apiVersion` no longer loads; the operator writes it again with the new one. No such Node is deployed outside tests.
- `docs/architecture/naru/` is updated only where it states the current shape (`config.md`, `host.md`); naru ADR bodies keep their text.

## Signs the decision was wrong

- A release ships before this lands, so operators hold files of the old `apiVersion`. If so, init needs to read both for one release.
