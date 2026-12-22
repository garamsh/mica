# release

The release a program of mvmd was built for, and the window in which the programs of two releases work together ([ADR 0188](../../docs/architecture/adr/0188-programs-carry-their-release-the-node-agent-checks-the-shim-and-controller-within-one-minor-a-store-reads-the-previous-format-and-mvmctl-checks-upgrades-and-suspends-a-rebooting-node.md), ADR 0120 item 6).

- `Version()` is the tag a release build stamps with `-ldflags '-X github.com/garamsh/mvmd/lib/release.version=<tag>'` (`make packages`, `make bundle`, `packaging/bundle/images.sh`), empty for a build from a checkout.
- `Behind(lower, upper)` holds a node agent or shim to the controller's release or the minor before it; `Beside(a, b)` holds a node agent and its shim to one minor apart, either first. Either side empty is not checked.
- `AnnotationControllerRelease` is the RuntimeClass annotation `mvm-controller` writes its release in and the node agent reads.
- `ShippedVMMs(tag)` names the VMMs a release ships and their versions, which the daemon's Drivers are written against, for the program's own release alone; `AnnotationNodeVMMs` is the Node annotation the node agent writes its handlers' VMMs in and `mvmctl` reads, and `ConditionVMMReplaced` the Sandbox condition of a VM whose node would not restore it ([ADR 0211](../../docs/architecture/adr/0211-a-snapshot-records-the-version-of-the-vmm-its-machine-runs-in-and-upgrade-check-warns-of-the-saved-vms-a-releases-vmm-does-not-restore-amending-adr-0167-items-1-and-4-and-adr-0188-items-8-and-9.md)).
