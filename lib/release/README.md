# release

The release a program of mvmd was built for, and the window in which the programs of two releases work together ([ADR 0188](../../docs/architecture/adr/0188-programs-carry-their-release-the-node-agent-checks-the-shim-and-controller-within-one-minor-a-store-reads-the-previous-format-and-mvmctl-checks-upgrades-and-suspends-a-rebooting-node.md), ADR 0120 item 6).

- `Version()` is the tag a release build stamps with `-ldflags '-X github.com/garamsh/mvmd/lib/release.version=<tag>'` (`make packages`, `make bundle`, `packaging/bundle/images.sh`), empty for a build from a checkout.
- `Behind(lower, upper)` holds a node agent or shim to the controller's release or the minor before it; `Beside(a, b)` holds a node agent and its shim to one minor apart, either first. Either side empty is not checked.
- `AnnotationControllerRelease` is the RuntimeClass annotation `mvm-controller` writes its release in and the node agent reads.
