# lib/wire

The values naru's units agree on by name and not by call: the data disk's label and mount, the EFI system partition's GUID, the mkfs path the image carries, the ports of the APIs, the form of an enrollment key, and what init's spec.proxy names of mvm-proxy (its user, the routes and revision files, the health address and its ports). The values of mvm-proxy, mvm-hostd and orch stay until the host OS that init configures goes (garamsh/mvmd#867); their programs were removed in garamsh/mvmd#1148.

Linked by `lib/init`, `lib/layout`, `host`, `node`, `mvmctl` and `tooling/qemu`. It imports nothing, so a module that needs one value does not take a library with it (naru ADR 0070).
