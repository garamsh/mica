# computerapi

MICA's Computer contract and Driver contract, version `v1alpha1`, for modules that use or implement them.

- `proto/` holds the authored `.proto` sources. What a computer must do is in `docs/architecture/computer.md`, and what a driver must do in `docs/architecture/device-driver.md`.
- `computer/v1alpha1/` holds the generated Go of the description and the session, and `driver/v1alpha1/` that of the Driver contract, with the type and JSON schema of what a plugin's config declares.
- `monitor/`, `pointer/`, `keyboard/`, `speaker/`, `microphone/` and `elements/` hold the messages of one device each, which both contracts carry.
- `computerapi.go` holds the paths, the capability names, the problems and the names the policy is asked for.
- `tooling/protogen/` at the repository root pins the generator. Run `make generate` from the repository root after editing a `.proto` file, and commit the output.

An alpha may change in any release. A module that requires this one pins its exact release, whose tag is `lib/computerapi/<release>`, pushed with the release's own.
