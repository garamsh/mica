# ADR 0212: The project is MICA, its daemon micad and its command mica, with no alias of an earlier name, and a node of v0.1.x is emptied and installed again, amending ADR 0188 item 7

> Status: accepted
> Date: 2026-12-22

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- The project was named `mvmd`, after its daemon. It now holds more than a daemon: a node agent, a containerd shim, a controller, an operator's command, plugins and a chart. Their names began in three ways, `mvmd`, `mvm-` and `mvmctl`, and `mvmd` meant both the project and one of its programs.
- The owner decided the new name on 2026-12-22: MICA, Modular Isolated Computer Architecture. It says what the project makes: an isolated computer for general use, with a terminal and files at its base and devices added as chosen.
- The repository `garamsh/mvmd` is `garamsh/mica` on GitHub, which redirects the old address.
- v0.1.2 is published under the old names. The project is used only by us, so no user outside is held to an old name.

## Decision

1. **Every name of the project changes as the table says**, in code, formats, packages, images, the chart and the documents.

   | What | Was | Is |
   |---|---|---|
   | The project | mvmd | MICA in prose, `mica` in a name |
   | The daemon and its supervisor | `mvmd`, `mvmd-supervisor` | `micad`, `micad-supervisor` |
   | The operator's command and its package | `mvmctl` | `mica` |
   | The node agent, its image and the node's package | `mvm-node`, package `mvmd-node` | `mica-node` |
   | The controller, the guest and VMM packages, the tools | `mvm-*` | `mica-*` |
   | The containerd shim, its runtime type and the Talos extension | `containerd-shim-mvmd-v2`, `io.containerd.mvmd.v2`, `mvmd-shim` | `containerd-shim-mica-v2`, `io.containerd.mica.v2`, `mica-shim` |
   | The RuntimeClasses and handlers | `mvmd-light`, `mvmd-computer` | `mica-light`, `mica-computer` |
   | Go modules | `github.com/garamsh/mvmd/...` | `github.com/garamsh/mica/...` |
   | Protobuf packages | `mvmd.*` | `mica.*` |
   | Directories | `/etc/mvmd`, `/run/mvmd`, `/var/lib/mvmd`, `/usr/lib/mvmd` | the same with `mica` |
   | The daemon's own files | `mvmd.service`, `mvmd.json`, `mvmd.db`, `mvmd.sock` | `micad.*` |
   | The systemd slice and the cgroups | `mvm.slice`, `mvmd-supervisors`, `mvmd-vmm` | `mica.slice`, `mica-supervisors`, `mica-vmm` |
   | The network names, which taps and nftables tables begin with | `mvm`, `mvl`, `mvc` | `mca`, `mcl`, `mcc` |
   | Labels, annotations and conditions of the project's own | `mvmd.garam.sh/...` | `mica.garam.sh/...` |
   | Media and artifact types | `application/vnd.garam.mvmd.*` | `application/vnd.garam.mica.*` |
   | The page list's magic | `mvmpgl01` | `micapg01` |
   | Metrics and traces | `mvmd.*`, `mvmd_*` | `mica.*`, `mica_*` |
   | Environment variables | `MVMD_*` | `MICA_*` |
   | The registry and the release store | `registry.garam.sh/mvmd`, `dl.garam.sh/mvmd` | `registry.garam.sh/mica`, `dl.garam.sh/mica` |
   | The chart, its release and namespaces | `mvmd`, `mvmd-system`, `mvmd-gateway` | `mica`, `mica-system`, `mica-gateway` |
   | The signing key's file | `mvmd.asc` | `mica.asc`, the same key |

2. **`mica` is the project and its command, and `micad` is the daemon.** A directory or a package that several programs share is `mica`; a file only the daemon has is `micad`. Prose writes MICA for the project, and `mica` in code type for the command.
3. **No old name is kept as an alias, and no reader of an old name stays.** No package replaces an old one, no RuntimeClass, label, metric or path has a second name, and a snapshot, plugin or state file of v0.1.x is not read. This amends [ADR 0188](./0188-programs-carry-their-release-the-node-agent-checks-the-shim-and-controller-within-one-minor-a-store-reads-the-previous-format-and-mica-checks-upgrades-and-suspends-a-rebooting-node.md) item 7 once: the first release under the new names does not read the snapshots of the release before it. The fixture of `v0.1.0-dev.6` goes, and one of `application/vnd.garam.mica.snapshot.v1` takes its place, named by the format.
4. **These keep their names**: `sandbox.garam.sh/*`, which is the capability specification's and not ours; upstream projects' names; naru's name and history; and what is said of v0.1.x as published, its files and signatures included.
5. **An installed v0.1.x is moved by emptying it**, removing the old packages or chart and installing the new. [move-from-v0-1.md](../../operations/move-from-v0-1.md) has the steps, and says what is lost. v0.1.2 stays published as it is, and is fixed from `main` if ever needed.
6. **The ADRs are renamed too, this once, their file names included**, so that a reader who searches for a name of today finds the decision about it. Rule 2 of [../README.md](../README.md) freezes an ADR's body; this is the owner's exception, for names alone. No decision, number, date or reason in them changed. A quotation in them of a command, a path or an output from before this date shows today's name for what then had the old one, and git history holds the words as they were.

## Options considered

- **Aliases for a release or two**: packages that replace the old ones, both label groups read, both snapshot types restored. They spare an operator the move. Every program would carry both names, and we are the only operator.
- **Rename the project and keep `mvmd` for the daemon.** It is less work, and leaves two names for one thing in every path, label and package.
- **Leave the ADRs as written.** Rule 2 asks it. A reader who looks for `mica-node` would then find nothing about it before today, and the links between ADRs name files by the old names.
- **`mica` for the daemon too.** The command and the daemon are both in `/usr/bin`, and both have a package.

## Consequences

- A node of v0.1.x keeps no virtual machine, no saved virtual machine and no record through the move, and a cluster moves all at once.
- Every caller changes the RuntimeClass, the plugin references and the labels it uses, on the day of the cutover.
- The registry, the release store and the signature policies need the new names before the first release: a signature names the workflow of `garamsh/mica`.
- Go's module paths changed, so a client of `lib/runtimeapi` changes its import and gets no fix under the old path from `dev`.

## Signs the decision was wrong

- Someone outside turns out to run v0.1.x and cannot lose its saved virtual machines.
- Readers take `mica` in a sentence for the daemon, or `micad` for the project, often enough that issues are filed against the wrong one.
