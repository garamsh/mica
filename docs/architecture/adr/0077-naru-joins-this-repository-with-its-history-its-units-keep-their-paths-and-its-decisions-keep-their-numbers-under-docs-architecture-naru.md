# ADR 0077: naru joins this repository with its history, its units keep their paths, and its decisions keep their numbers under `docs/architecture/naru/`

> Status: accepted
> Date: 2026-12-11

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for #865, stage 5 of moving naru into micad as a host service (garamsh/discussions#3, discussioncomment-20235228). It is done before stages 3 and 4 (#863, #864), so that the packages and the fleet tests are built here rather than built in naru and moved.

## Context

- **What arrives.** garamsh/naru is a Go monorepo of seven units that run beside micad on a host and call it: `host/` (`naru-hostd`, `naru-signer`), `orch/` (`naru-orchd`), `proxy/` (`naru-proxy`), `naructl/`, `node/` (init, retired by naru ADR 0142 and removed by #867), `image/` (the Node image, retired by naru ADR 0144 and removed by #867), ten library modules under `lib/` and four tool modules under `tooling/`. It records 146 decisions as ADRs 0001 to 0146 in `docs/architecture/adr/`, the same numbers this repository uses for its own.
- **What collides.** The code paths do not: naru's `lib/` and `tooling/` folders are named apart from this repository's `lib/runtimeapi/`, `lib/initrd/` and `tooling/{protogen,firecracker,cloud-hypervisor}/`. The repository files do: `README.md`, `AGENTS.md`, `CLAUDE.md`, `Makefile`, `go.work`, `.github/`, `docs/convention/`, `docs/procedure/`, `docs/architecture/README.md`, `structure.md`, `image.md`, and every ADR number from 0001 to 0076.
- **What the rules forbid.** An ADR number is never reused or renumbered, and a renumbered ADR breaks every citation of it (README §Rules, rule 2). naru's code cites its ADRs by number 763 times, in 337 files; garam and its issues cite them too.
- **What a squash loses.** naru merges only by squash. A pull request that carries naru's history must be merged here with a merge commit, or the history it carries is flattened into one commit.

## Decision

**naru's history joins this repository's through one merge commit. Its units keep the paths they had, its decisions keep their numbers in a folder of their own, `docs/architecture/naru/`, and the repository keeps one set of conventions, one build entry point, one `go.work` and one pipeline.**

1. **History.** naru's `dev` branch is merged into this repository's with `--allow-unrelated-histories`, after one commit on naru's side that moves its documents to the paths below and removes the files this repository keeps one copy of. The pull request is merged with a merge commit, not squashed. `git log --follow` reaches each moved file's naru history.
2. **The units keep their paths.** `host/`, `orch/`, `proxy/`, `naructl/`, `node/`, `image/`, `lib/{atomicfile,hostapi,identity,init,iso9660,layout,machineapi,metrics,orchapi,wire}/` and `tooling/{disk,importcheck,probe,qemu}/` arrive where naru had them. Their Go module paths stay `github.com/garamsh/naru/...` in this step. The renames of #865 (`mica-hostd`, `mica-signer`, `mica-orchd`, `mica-proxy`, `mica`, modules under `github.com/garamsh/mica/`) are the next step, made here.
3. **naru's decisions keep their numbers.** naru's responsibility documents and ADRs move to `docs/architecture/naru/` and `docs/architecture/naru/adr/`, with their index in `docs/architecture/naru/README.md`. The rules of `docs/architecture/README.md` govern that folder as they govern this one; naru's own copy of them is not kept. A new decision about a naru unit is a new ADR in `docs/architecture/adr/`, in this repository's sequence; it may supersede a naru ADR, and the naru ADR's status then names it.
4. **Citing them.** Inside `docs/architecture/naru/` a bare "ADR NNNN" names a naru ADR, so the frozen bodies keep their meaning. Everywhere else, a naru ADR is cited as "naru ADR NNNN"; the move rewrites the code's and the tooling's existing citations so, and a bare "ADR NNNN" outside that folder names this repository's ADR. Relative links in the moved documents are rewritten to their new depth, under rule 2's exception for broken links.
5. **One set of conventions and procedures.** This repository's `docs/convention/` and `docs/procedure/` govern every unit. naru's copies differ from them only in the version a claim was checked against and in `stack-rust.md`, which naru lacked, so they are not kept. naru's `docs/procedure/release-a-version.md` goes with the release it describes (item 8).
6. **Operations.** naru's operator steps move to `docs/operations/naru/`, linked from `docs/operations/README.md`.
7. **One `go.work` and one `Makefile`.** `go.work` names every Go module that ships code, from both, with the one `toolchain` line. The `Makefile`'s Go checks (`lint`, `format`, `test`, `build`) run over every module `go.work` names; naru's repository-wide checks (`lint-imports`, `lint-modules`, govulncheck) run over all of them, so the runtime's modules gain the advisory check `docs/convention/ci.md` asks for. Where the two disagreed, the stricter holds for all: every module's tests run once, with `-race`; every module builds on its own outside the workspace; `go fix -diff` and `go mod tidy -diff` must find nothing in any module; and `lint-modules` asks one version of each dependency across all of them. The one module kept out of `go.work`, `tooling/protogen`, is named to `lint-imports` as outside it on purpose. naru's targets for the Node image and the QEMU fleet keep their names until #864 and #867 replace and remove them, but for the image's release: `release` and `VERSION` are this repository's release's, so naru's become `image-release` (`in-builder-image-release` in the builder) and `IMAGE_VERSION`.
8. **One pipeline.** `.github/workflows/ci.yml` runs `make ci`, which now covers both, beside this repository's Driver and end-to-end jobs. naru's release workflow, which publishes the Node image, is not carried: the image is retired (naru ADR 0142, naru ADR 0144), and the packages that replace it are released from here by #863. Until then naru's releases stay where they are.
9. **The runtime still does not know its clients** ([ADR 0001](./0001-micad-is-a-containerd-like-microvm-runtime-that-does-not-know-gaon.md)). `daemon/`, `converter/`, `guest-agent/`, `lib/runtimeapi/` and `lib/initrd/` import nothing of the arrived units, and `make lint-imports` checks it.

## Options considered

- **Renumber naru's ADRs into this sequence (0077 onward).** One folder and one numbering, but rule 2 forbids it, and the 763 citations in naru's code and every citation in garam and the issues would name the wrong decision without failing.
- **Keep naru's documents at their old paths and let the numbers collide.** Nothing moves, but "ADR 0028" would name two decisions in one folder tree and the index could not list both.
- **Bring the code without history (a copy).** A smaller pull request, but `git blame` and `git log` would stop at the copy, and the reasons recorded in naru's commit messages would be in an archived repository.
- **Move and rename in one step.** One pull request fewer, but a rename touches every module path and binary name, and a move that also renames hides each file's history behind two changes.

## Consequences

- The next pull request of #865 renames the binaries and the modules, moves `naructl/` to `mica/`, and adds the import direction `runtime ← hostd ← orchd` to `make lint-imports`; garam changes its import paths only then.
- `structure.md` lists the arrived units and defers their inner rules to `docs/architecture/naru/structure.md` until those documents are rewritten under this repository's names.
- The runtime's modules now go through govulncheck in `make lint`, so an advisory against one of their dependencies fails `make ci` where it did not before. Aligning the versions moves `orch` to the daemon's `go.etcd.io/bbolt` v1.5.0.
- naru ADRs are cited "naru ADR NNNN" from here on. A reviewer treats a bare citation of a naru decision outside `docs/architecture/naru/` as a defect.
- garamsh/naru stays as it is until sauce archives it (#865); its `main` and its releases are not touched.

## Signs the decision was wrong

- A citation names the wrong ADR in a way the "naru ADR" prefix did not prevent, more than once.
- The two architecture indexes drift apart in their rules, or a decision is recorded in `docs/architecture/naru/adr/` after this ADR.
