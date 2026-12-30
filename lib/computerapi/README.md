# computerapi

MICA's Computer contract and Driver contract, version `v1alpha1`, for modules that use or implement them.

- `proto/` holds the authored `.proto` sources. What a computer must do is in `docs/architecture/computer.md`, and what a driver must do in `docs/architecture/device-driver.md`.
- `computer/v1alpha1/` holds the generated Go of the description and the session, and `driver/v1alpha1/` that of the Driver contract, with the type and JSON schema of what a plugin's config declares.
- `monitor/`, `pointer/`, `keyboard/`, `speaker/`, `microphone/` and `elements/` hold the messages of one device each, which both contracts carry.
- `computerapi.go` holds the paths, the capability names, the problems and the names the policy is asked for.
- `dpop/` makes and checks the proofs that come with a token bound to a key, and takes each once.
- `wire/` carries the messages of a session over a WebSocket or a Unix socket, for a client and for a computer.
- `computer/v1alpha1/computertest/` is the conformance suite of the Computer contract: `Run` checks a computer against all of it, and `RunBase` one that serves only the base calls. It reaches the computer as a client does and runs `sh`, `echo`, `cat`, `seq` and `sleep` in it. `Config` says what else the computer under test has to have. Each scenario names the requirements it covers, and a test holds the list of them equal to the tags of the document.
- `computer/v1alpha1/computerfake/` is an in-memory computer that passes the suite, for a client's tests: `New` answers an `http.Handler` to serve at any path, over TLS or on a Unix socket, which has to take HTTP/2 without TLS for the terminal. It knows the commands of the suite and no other, and its screen shows a text field and a button.
- `driver/v1alpha1/drivertest/` is the conformance suite of the Driver contract: `Run` is the host of one driver, which it reaches over the connections `Config` dials, so it runs against a driver in a guest too.
- `driver/v1alpha1/driverfake/` is an in-memory driver of one device, any of the six, that passes the suite, for a host's tests.
- `tooling/protogen/` at the repository root pins the generator. Run `make generate` from the repository root after editing a `.proto` file, and commit the output.

An alpha may change in any release. A module that requires this one pins its exact release, whose tag is `lib/computerapi/<release>`, pushed with the release's own.
