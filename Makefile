.PHONY: lint lint-go lint-rust lint-shell lint-vuln lint-filters lint-imports lint-modules format format-go format-rust format-apply test test-glob test-rust test-scripts test-go channel-binaries build build-go build-bin build-rust build-initrd audit generate generate-check breaking e2e-covered go-cache ci ci-go ci-repo ci-rust ci-scripts release guest-kernel builder-check packages repository

# The one statement of the Go toolchain is the toolchain line of go.work. nfpm alone, a tool that
# ships in nothing, builds with the go line of tooling/nfpm/go.mod (packaging/build.sh).
export GOTOOLCHAIN := $(shell sed -n 's/^toolchain //p' go.work)
# The generator is pinned in its own module, which workspace mode refuses.
PROTOGEN = $(CURDIR)/tooling/protogen/go.mod
TOOL_ENV = GOWORK=off
BUF = $(TOOL_ENV) go tool -modfile=$(PROTOGEN) buf

# The modules every check covers: the ones go.work lists, so a new module
# joins by adding its use line there.
MODULES := $(shell GOTOOLCHAIN=$(GOTOOLCHAIN) go list -m -f '{{.Dir}}')

# The modules that stay out of go.work on purpose: the generator's and nfpm, which make packages
# builds the .deb and .rpm files with (ADR 0080), each pinned in a module of its own. lint-imports
# reads them all the same.
OUTSIDE_WORK := tooling/protogen tooling/nfpm

# The build tags of the tests that need real infrastructure: test-firecracker,
# test-cloud-hypervisor, test-e2e, test-devices, test-h264, test-screen, test-kubernetes,
# test-kubernetes-upgrade, test-host-upgrade, test-first-computer, test-controller, test-display-plugin, test-wayland-plugin, test-sound-plugin, test-elements-plugin and test-desk-plugins.
# vet, go fix and govulncheck read the files behind them in a pass of their own.
REAL_TAGS := firecracker_real,cloud_hypervisor_real,devices_real,e2e_real,envtest_real,kubernetes_real,kubernetes_upgrade,host_upgrade,plugins_real,ffmpeg_real,chrome_real,computer_real

# Where build puts the static binary of mica.
BIN := $(CURDIR)/bin

# Where the guest kernel, package and release targets keep their downloads and outputs; git ignores it.
BUILD := $(CURDIR)/build

define each_module
@set -e; \
n=0; \
for dir in $(MODULES); do n=$$((n+1)); $(1); done; \
if [ "$$n" -eq 0 ]; then echo "$@: go.work lists no module" >&2; exit 1; fi; \
echo "$@: covered $$n module(s) selected by go list -m over go.work"
endef

# count_packages prints the packages ./... selects in $$dir and fails on zero.
define count_packages
p=$$(cd "$$dir" && go list ./... | wc -l); \
echo "$@: $$dir: ./... selects $$p package(s)"; \
if [ "$$p" -eq 0 ]; then echo "$@: $$dir: no packages" >&2; exit 1; fi
endef

# The Rust workspaces every check covers, each a directory holding a virtual manifest, and the
# binary crates of them that ship, as workspace:crate, built for the static musl target.
RUST_WORKSPACES := guest-agent converter drivers lib/initrd
RUST_BINARIES := guest-agent:guest-agent converter:converter drivers:device-driver
RUST_TARGET := $(shell uname -m)-unknown-linux-musl
# The pinned erofs-utils tools, built by converter/mkfs-erofs/build.sh. mkfs.erofs goes into the
# converter's initrd; the tests read what it writes with fsck.erofs.
EROFS_UTILS := converter/target/erofs-utils
EROFS_UTILS_BUILD := converter/target/erofs-utils-build
# A RUSTFLAGS that caps lints would let a denied lint pass, so no cargo call inherits one.
CARGO = env -u RUSTFLAGS -u CARGO_ENCODED_RUSTFLAGS cargo

define each_rust
@set -e; \
n=0; \
for ws in $(RUST_WORKSPACES); do n=$$((n+1)); ( cd "$$ws"; $(1) ); done; \
if [ "$$n" -eq 0 ]; then echo "$@: RUST_WORKSPACES lists no workspace" >&2; exit 1; fi; \
echo "$@: covered $$n Rust workspace(s) listed in RUST_WORKSPACES"
endef

# count_members prints the packages --workspace selects in $$ws and fails on zero.
define count_members
m=$$($(CARGO) metadata --no-deps --format-version 1 | grep -o '"manifest_path"' | wc -l); \
echo "$@: $$ws: --workspace selects $$m member(s) per cargo metadata --no-deps"; \
if [ "$$m" -eq 0 ]; then echo "$@: $$ws: no members" >&2; exit 1; fi
endef

# govulncheck is run from source at this version: the module checksum database verifies it. Moved
# by the PM with the other pins (.github/workflows/ci.yml).
GOVULNCHECK := golang.org/x/vuln/cmd/govulncheck@v1.9.0

# What make ci runs, listed once, by the ci.yml job that runs it. A check is added to one of these
# lists and to nothing else: lint, format, test, build and ci are made from them. The initrd job
# takes the targets of build-initrd from its matrix, which lint-filters compares.
CI_GO := lint-go lint-vuln format-go generate-check test-go build-go
CI_REPO := lint-imports lint-modules lint-shell lint-filters test-glob breaking build-bin
CI_RUST := lint-rust format-rust test-rust build-rust
CI_INITRD := build-initrd
CI_SCRIPTS := test-scripts
CI_TARGETS := $(CI_GO) $(CI_REPO) $(CI_RUST) $(CI_INITRD) $(CI_SCRIPTS)

# lint is go mod tidy -diff over every module (it fails, and changes nothing, when go.mod or go.sum
# is not tidy); go vet and go fix -diff over every module, the second pass with REAL_TAGS; buf lint
# where a module or workspace has a buf.yaml; clippy over every Rust workspace; shellcheck over the
# scripts of image/ and packaging/ (it must be installed; the GitHub-hosted runner has it); and
# govulncheck over every module, with REAL_TAGS. No golangci-lint is configured: the repository holds no //nolint
# directive.
lint: $(filter lint-%,$(CI_TARGETS))

# The parts of lint, each a name of its own so that a pipeline runs only the parts a change
# needs: lint-go and lint-vuln over the modules MODULES names (every module of go.work by default),
# lint-rust over the workspaces RUST_WORKSPACES names, lint-shell over the scripts, lint-imports and lint-modules over every module, lint-filters over ci.yml.
lint-go:
	$(call each_module, (cd "$$dir" && go mod tidy -diff))
	$(call each_module, $(count_packages); (cd "$$dir" && go vet ./... && go vet -tags $(REAL_TAGS) ./... && \
	  { fix=$$(go fix -diff -tags $(REAL_TAGS) ./... 2>&1) || { echo "$$fix" >&2; echo "$@: $$dir: go fix would change the files above; run go fix with the tags" >&2; exit 1; }; } && \
	  echo "$@: $$dir: go fix -diff over the $$p package(s) of ./... with $(REAL_TAGS) found nothing to change" && \
	  if [ -f buf.yaml ]; then \
	    lib=$$($(TOOL_ENV) go list -m -f '{{.Version}}' google.golang.org/protobuf); \
	    gen=$$($(TOOL_ENV) go list -modfile=$(PROTOGEN) -m -f '{{.Version}}' google.golang.org/protobuf); \
	    if [ "$$lib" != "$$gen" ]; then echo "$@: $$dir: protobuf $$lib in go.mod but protoc-gen-go $$gen in tooling/protogen" >&2; exit 1; fi; \
	    echo "$@: $$dir: protobuf runtime and protoc-gen-go are both $$lib"; \
	    $(BUF) lint && echo "$@: $$dir: buf lint ok"; \
	  fi))

lint-rust:
	$(call each_rust, $(count_members); \
	  $(CARGO) clippy --workspace --all-targets --locked -- -D warnings; \
	  if [ -f buf.yaml ]; then \
	    (cd $(CURDIR)/tooling/protogen && $(BUF) lint "$(CURDIR)/$$ws") && echo "$@: $$ws: buf lint ok"; \
	  fi)

lint-shell:
	@set -e; \
	command -v shellcheck >/dev/null || { echo "$@: shellcheck is not installed" >&2; exit 1; }; \
	n=$$(git ls-files --cached --others --exclude-standard -z -- 'image/*.sh' 'packaging/*.sh' | tr -cd '\0' | wc -c); \
	echo "$@: $$(shellcheck --version | sed -n 2p): $$n script(s) selected by git ls-files --cached --others --exclude-standard 'image/*.sh' 'packaging/*.sh'"; \
	if [ "$$n" -eq 0 ]; then echo "$@: no script under image/ or packaging/" >&2; exit 1; fi; \
	git ls-files --cached --others --exclude-standard -z -- 'image/*.sh' 'packaging/*.sh' | xargs -0 shellcheck -x -P SCRIPTDIR

lint-vuln:
	$(call each_module, (cd "$$dir" && go run $(GOVULNCHECK) -tags $(REAL_TAGS) ./...))

# go-cache fills the module cache and the build cache that every job of ci.yml restores: what the
# parts of CI_GO, the tests of the VM jobs and the builds of the programs compile, and the pinned
# tools they run. It runs no test or tool: go test and go run hand each built binary to true.
go-cache:
	$(call each_module, (cd "$$dir" && GOWORK=off go mod download && \
	  go test -race -exec true ./... && go test -tags $(REAL_TAGS) -exec true ./... && \
	  go vet ./... && go vet -tags $(REAL_TAGS) ./... && \
	  GOWORK=off go build -o /dev/null ./... && CGO_ENABLED=0 go build -o /dev/null ./... && \
	  CGO_ENABLED=0 go build -trimpath -buildvcs=false -o /dev/null ./...))
	cd tooling/protogen && $(TOOL_ENV) go mod download && $(TOOL_ENV) go build tool
	cd tooling/nfpm && GOWORK=off GOTOOLCHAIN=$$(sed -n 's/^go /go/p' go.mod) go build -o /dev/null github.com/goreleaser/nfpm/v2/cmd/nfpm
	go run -exec true $(GOVULNCHECK)
	go run -exec true $(SETUP_ENVTEST)
	go run -exec true $(GOTESPLIT)

# lint-filters fails when a Go test reads a file outside its own module that the path filter of the
# CI group running it does not list: a pull request that changes only that file would skip the test.
# It reads the literal paths of the test files and the filters of .github/workflows/ci.yml, and
# prints how many reads it compared. A script because no maintained tool reads a workflow's filters.
lint-filters:
	python3 -I .github/scripts/check-filters.py $(CURDIR)

# lint-imports fails when a unit imports another unit, when lib/ imports a unit
# (docs/architecture/structure.md), or when a module under the root is neither in go.work's use list
# nor in OUTSIDE_WORK. It reads every Go file of every module under the root, and prints how many.
lint-imports:
	cd tooling/importcheck && go run ./cmd/importcheck -root $(CURDIR) $(addprefix -outside ,$(OUTSIDE_WORK))

# lint-modules fails when two modules of go.work require one dependency at different versions, a
# go.mod's go directive is not go.work's, or a module of PUBLISHED_MODULES, which other repositories
# require, requires a module of go.work at the placeholder version, which they cannot resolve. It
# prints how many dependencies it compared.
PUBLISHED_MODULES := lib/computerapi lib/runtimeapi
lint-modules:
	cd tooling/importcheck && go run ./cmd/modcheck -root $(CURDIR) $(addprefix -published ,$(PUBLISHED_MODULES))

# deps-sync makes the modules of go.work agree again after a bump in some of them: it raises each
# shared dependency to the highest version any of them requires, tidies every module, and then checks
# what lint-modules checks. It is built outside the workspace, which a half-done bump can break.
.PHONY: deps-sync
deps-sync:
	cd tooling/importcheck && GOWORK=off go run ./cmd/modcheck -root $(CURDIR) -fix $(addprefix -published ,$(PUBLISHED_MODULES))

format: $(filter format-%,$(CI_TARGETS))

format-go:
	$(call each_module, \
	files=$$(cd "$$dir" && git ls-files --cached --others --exclude-standard -z -- '*.go' | tr -cd '\0' | wc -c); \
	echo "$@: $$dir: $$files .go file(s) selected by git ls-files --cached --others --exclude-standard"; \
	if [ "$$files" -eq 0 ]; then echo "$@: $$dir: no .go files" >&2; exit 1; fi; \
	bad=$$(cd "$$dir" && git ls-files --cached --others --exclude-standard -z -- '*.go' | xargs -0 gofmt -l); \
	if [ -n "$$bad" ]; then echo "$$bad" >&2; echo "$@: $$dir: unformatted files above" >&2; exit 1; fi)

format-rust:
	$(call each_rust, \
	  files=$$($(CARGO) fmt --all --check -- -v 2>&1 | grep -c '^Formatting ' || true); \
	  echo "$@: $$ws: cargo fmt follows the module tree and checked $$files .rs file(s)"; \
	  if [ "$$files" -eq 0 ]; then echo "$@: $$ws: no .rs files" >&2; exit 1; fi; \
	  $(CARGO) fmt --all --check)

format-apply:
	$(call each_module, (cd "$$dir" && git ls-files --cached --others --exclude-standard -z -- '*.go' | xargs -0 gofmt -w))
	$(call each_rust, $(CARGO) fmt --all)

# erofs-utils builds mkfs.erofs and fsck.erofs, statically linked, from pinned sources. The script
# builds each twice and fails unless the two are identical; it skips the work when its pins are
# unchanged since the last build, and `rebuild` forces it.
.PHONY: erofs-utils rebuild-erofs-utils
erofs-utils:
	@converter/mkfs-erofs/build.sh $(EROFS_UTILS_BUILD) $(EROFS_UTILS)

rebuild-erofs-utils:
	@converter/mkfs-erofs/build.sh $(EROFS_UTILS_BUILD) $(EROFS_UTILS) --rebuild

# The converter's tests convert with the pinned mkfs.erofs and read the result with fsck.erofs.
test test-rust test-go: export MKFS_EROFS := $(CURDIR)/$(EROFS_UTILS)/mkfs.erofs
test test-rust test-go: export FSCK_EROFS := $(CURDIR)/$(EROFS_UTILS)/fsck.erofs
# The daemon's channel tests run the host-side Guest Agent binary, which the line below builds for
# the host and names to them.
test test-rust test-go: export GUEST_AGENT_CHANNEL := $(CURDIR)/guest-agent/target/debug/guest-agent-channel
# The daemon's Converter channel tests run the host-side converter binary, built and named the same
# way.
test test-rust test-go: export CONVERTER_CHANNEL := $(CURDIR)/converter/target/debug/converter-channel
# The glob cases the Guest Agent and the daemon's in-memory Guest are each held to are one file in
# two places, since a unit reads only its own files. The first step of test fails unless the two are
# equal.
GLOB_CASES := guest-agent/crates/guest-agent/testdata/glob_cases.tsv daemon/internal/machine/memory/testdata/glob_cases.tsv
# TEST_TIMEOUT bounds each package's test binary: go test prints every goroutine of a package that
# runs past it and fails it. ci.yml sets it below the job's timeout, so a hung test is named in the log.
TEST_TIMEOUT ?= 60m

# The Go tests need neither root nor a VM; those that need KVM run in test-firecracker,
# test-cloud-hypervisor and test-e2e. One go test run takes every module's packages, so its package
# pool is shared: a module's slowest package does not wait for the previous module's.
# test is its parts in order, each a name of its own so that a pipeline runs only the parts a change
# needs: test-glob and test-scripts over the repository, test-rust over the workspaces
# RUST_WORKSPACES names, channel-binaries and test-go over the modules MODULES names. test-rust
# reads erofs-utils and test-go, for mica, reads it too, so a run of either names erofs-utils
# before it; channel-binaries is for the daemon's tests.
test: erofs-utils channel-binaries $(filter test-%,$(CI_TARGETS))

test-glob:
	@cmp $(GLOB_CASES)
	@echo "$@: the glob cases of the Guest Agent and of the in-memory Guest are one file of $$(grep -vc '^#' $(firstword $(GLOB_CASES))) case(s)"

test-rust:
	$(call each_rust, $(count_members); $(CARGO) test --workspace --locked)

test-scripts:
	python3 -I .github/scripts/release-ci-run-test.py
	python3 -I .github/scripts/ci-passed-test.py
	packaging/release-index-test.sh
	packaging/purge-cache-test.sh
	packaging/repository-inputs-test.sh
	packaging/repository-kept-test.sh
	packaging/repository-upload-test.sh
	packaging/talos/build-test.sh
	packaging/bundle/bundle-test.sh
	packaging/bundle/talos-image-test.sh
	plugins/engines/install-test.sh
	plugins/display/install-test.sh
	plugins/wayland/install-test.sh
	plugins/sound/install-test.sh
	plugins/elements/install-test.sh
	plugins/git-trailer/install-test.sh
	plugins/node/install-test.sh
	plugins/python/install-test.sh
	plugins/go/install-test.sh
	plugins/rust/install-test.sh
	plugins/docker/install-test.sh
	plugins/release-test.sh
	e2e/kubernetes/first-computer.sh check

channel-binaries:
	cd guest-agent && $(CARGO) build --locked -p guest-agent --bin guest-agent-channel
	cd converter && $(CARGO) build --locked -p converter --bin converter-channel

test-go:
	$(call each_module, $(count_packages))
	go test -race -count=1 -timeout $(TEST_TIMEOUT) $(addsuffix /...,$(MODULES))

# test-display installs the display plugin's Feature for real in a container of a Debian base, with
# its packages from the network, starts its services and reads the VNC server's version over
# websockify (plugins/display/display-test.sh). It needs docker and the network, so it is not part
# of ci.
.PHONY: test-display
test-display: device-driver
	plugins/display/display-test.sh

# test-plugins installs the Features of the plugins node, python, go, rust, docker, sound, elements,
# git-trailer and wayland for real in containers of debian:bookworm and ubuntu:24.04, with their downloads from the network,
# checks that each wrote nothing a plugin build refuses and runs what it installed as a user
# (plugins/real-install-test.sh). It needs docker and the network, so it is not part of ci.
.PHONY: test-plugins
test-plugins: device-driver
	plugins/real-install-test.sh

# GUEST_VMLINUX is the guest kernel the Driver tests and the e2e tests boot: the one make guest-kernel
# builds from image/pkgs/kernel/guest-naru, the kernel a release ships, so a test boots what the
# Guest Agent's Pod form needs (project quotas, cgroups). It is a file rule with no prerequisites:
# a missing kernel is built, and a kernel that is there is not, so CI keeps it between runs under
# a key over the files it is built from, and a developer rebuilds by make guest-kernel after a change.
GUEST_KERNEL := $(BUILD)/guest-kernel
GUEST_VMLINUX := $(GUEST_KERNEL)/kernel-guest-naru/vmlinux
$(GUEST_VMLINUX):
	$(MAKE) guest-kernel

# guest_kernel_env names the kernel and its digest to a test as MICA_KERNEL and MICA_KERNEL_SHA256.
guest_kernel_env = export MICA_KERNEL=$(GUEST_VMLINUX) MICA_KERNEL_SHA256=$$(sha256sum $(GUEST_VMLINUX) | cut -d' ' -f1)

# test-firecracker boots the pinned Firecracker on the guest kernel with the Guest Agent's initrd,
# through the Driver, as the user running it. It needs read and write access to /dev/kvm, and it is
# not part of ci: a runner without KVM would fail it, so the pipeline runs it as a job of its own.
# tooling/firecracker/fetch.sh fetches Firecracker by its pinned digest, and the kernel is
# GUEST_VMLINUX; a missing input fails the tests and never skips them.
.PHONY: guest-initrd test-firecracker test-cloud-hypervisor
guest-initrd:
	$(call initrd_twice,guest-agent,)

test-firecracker: guest-initrd $(GUEST_VMLINUX)
	@set -e; \
	tooling/firecracker/fetch.sh tooling/firecracker/target; \
	set -a; . tooling/firecracker/target/inputs.env; set +a; \
	$(guest_kernel_env); \
	export MICA_INITRD=$(CURDIR)/guest-agent/target/initrd.cpio; \
	export MICA_INITRD_SHA256=$$(sha256sum $(CURDIR)/guest-agent/target/initrd.cpio | cut -d' ' -f1); \
	log=$$(mktemp); trap 'rm -f "$$log"' EXIT; \
	if ! (cd daemon && go test -tags firecracker_real -count=1 -v -run '^TestReal_' ./internal/firecracker/) >"$$log" 2>&1; then cat "$$log"; exit 1; fi; \
	cat "$$log"; \
	n=$$(grep -c '^--- PASS: TestReal_' "$$log" || true); \
	echo "$@: $$n test(s) passed, selected by -run '^TestReal_' under the firecracker_real tag"; \
	if [ "$$n" -eq 0 ]; then echo "$@: no test ran" >&2; exit 1; fi

# test-cloud-hypervisor does the same for the pinned Cloud Hypervisor, through its Driver, on the
# same kernel; Firecracker's fetch.sh does not run for it, only the Cloud Hypervisor one. Like test-firecracker it is not part of ci and a missing input fails.
test-cloud-hypervisor: guest-initrd $(GUEST_VMLINUX)
	@set -e; \
	tooling/cloud-hypervisor/fetch.sh tooling/cloud-hypervisor/target; \
	set -a; . tooling/cloud-hypervisor/target/inputs.env; set +a; \
	$(guest_kernel_env); \
	export MICA_INITRD=$(CURDIR)/guest-agent/target/initrd.cpio; \
	export MICA_INITRD_SHA256=$$(sha256sum $(CURDIR)/guest-agent/target/initrd.cpio | cut -d' ' -f1); \
	log=$$(mktemp); trap 'rm -f "$$log"' EXIT; \
	if ! (cd daemon && go test -tags cloud_hypervisor_real -count=1 -v -run '^TestReal_' ./internal/cloudhypervisor/) >"$$log" 2>&1; then cat "$$log"; exit 1; fi; \
	cat "$$log"; \
	n=$$(grep -c '^--- PASS: TestReal_' "$$log" || true); \
	echo "$@: $$n test(s) passed, selected by -run '^TestReal_' under the cloud_hypervisor_real tag"; \
	if [ "$$n" -eq 0 ]; then echo "$@: no test ran" >&2; exit 1; fi

# test-controller runs mica-controller's webhooks, wired as the binary wires them, the
# ModelProvider reader role's refusals, and the install bundle's chart (deploy/helm/mica: helm lint,
# its checks' refusals, and every object it renders created on the API server, whose RBAC is then
# asked by SubjectAccessReview) against the API server and etcd of envtest, with agent-sandbox's
# CRDs from the module controller/go.mod pins. It needs helm on the PATH and the envtest binaries of
# a Kubernetes minor version where in-place Pod resize is GA, named by KUBEBUILDER_ASSETS, which
# `make -s envtest-assets` prints. Like test-firecracker it is not part of ci, and a missing
# KUBEBUILDER_ASSETS or helm fails it and never skips.
.PHONY: test-controller
test-controller:
	@set -e; \
	if [ -z "$$KUBEBUILDER_ASSETS" ]; then echo "$@: KUBEBUILDER_ASSETS names no envtest binaries" >&2; exit 1; fi; \
	log=$$(mktemp); trap 'rm -f "$$log"' EXIT; \
	if ! (cd controller && go test -tags envtest_real -count=1 -v -run '^(TestWebhooks|TestRBAC|TestChart)_' ./tests/) >"$$log" 2>&1; then cat "$$log"; exit 1; fi; \
	cat "$$log"; \
	n=$$(grep -cE '^--- PASS: (TestWebhooks|TestRBAC|TestChart)_' "$$log" || true); \
	echo "$@: $$n test(s) passed, selected by -run '^(TestWebhooks|TestRBAC|TestChart)_' under the envtest_real tag"; \
	if [ "$$n" -eq 0 ]; then echo "$@: no test ran" >&2; exit 1; fi

# envtest-assets downloads the API server and etcd of Kubernetes ENVTEST_K8S_VERSION into
# ENVTEST_DIR with setup-envtest, which checks them against the digests its release index records,
# and prints their directory for KUBEBUILDER_ASSETS. setup-envtest is run from source at the version
# of controller-runtime that controller/go.mod pins, which the module checksum database verifies;
# both versions are moved with that pin.
ENVTEST_K8S_VERSION := 1.36.2
SETUP_ENVTEST := sigs.k8s.io/controller-runtime/tools/setup-envtest@v0.24.1
ENVTEST_DIR ?= $(BUILD)/envtest
.PHONY: envtest-assets
envtest-assets:
	@go run $(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir "$(ENVTEST_DIR)" -p path

# test-e2e runs the end-to-end tests of e2e/: the built micad and micad-supervisor on the pinned
# kernel and on the Driver E2E_DRIVER selects (firecracker, the default, or cloud-hypervisor) over
# its pinned VMM binary, with the Guest Agent's and the converter's initrds, against a registry the
# tests serve themselves. The tests pull images through the runtime API, read what the converter
# microVM made, and check the pre-boot check of the cache. One runs a Pod through the pinned
# containerd's CRI plugin and crictl (tooling/containerd/fetch.sh), the built shim and the built
# mica-node onto that micad, as on a cluster node. host/internal/node's own run the node agent's table through
# the pinned gateway. They run as root, and under passwordless
# sudo when this user is not; they need read and write access to /dev/kvm, under Cloud Hypervisor
# the host's virtiofsd at /usr/libexec/virtiofsd, and a Linux with fs-verity on ext4 and loop
# mounts. Like test-firecracker, it is not part of ci and a missing
# input fails the tests and never skips them. E2E_DRIVER is the one selection input: the tests are
# the same under both Drivers, and a name that is neither fails the run.
E2E_DRIVER ?= firecracker
# E2E_TIMEOUT bounds each e2e test binary: go test fails a package that runs past it, naming the
# tests still running and printing every goroutine. The default of 10 minutes is about the time of
# the whole suite on Cloud Hypervisor in CI (#1028), so it is raised to three times that. It stays
# below the e2e job's timeout in ci.yml, which runs the target once per Driver, so a hung test fails
# its run with the log printed instead of the job being cancelled before the log is.
E2E_TIMEOUT ?= 30m
# The VMM versions before the ones lib/release boots, which test-e2e saves a VM with, as the release
# before did, and restores under this tree (ADR 0234). tooling/*/fetch.sh pins each; a VMM bump
# moves its line to the version it leaves.
E2E_PREVIOUS_FIRECRACKER := v1.16.2
E2E_PREVIOUS_CLOUD_HYPERVISOR := v54.0
# sluice builds the egress gateway's program at the version the node agent's client is of, which
# test-e2e and plugins/release.sh node-start run.
SLUICE_VERSION := $(shell awk '$$1 == "github.com/garamsh/sluice/egressapi" { print $$2 }' host/go.mod)
SLUICE := e2e/target/sluice-$(SLUICE_VERSION)
.PHONY: sluice
sluice: $(SLUICE)
	@echo "$(CURDIR)/$(SLUICE)"
$(SLUICE):
	@set -e; mkdir -p $(@D); rm -rf e2e/target/sluice-source; \
	git -c advice.detachedHead=false clone -q --depth 1 --branch "$(SLUICE_VERSION)" https://github.com/garamsh/sluice e2e/target/sluice-source; \
	(cd e2e/target/sluice-source && GOWORK=off CGO_ENABLED=0 go build -o "$(CURDIR)/$(SLUICE)" ./cmd/sluice); \
	rm -rf e2e/target/sluice-source
.PHONY: converter-initrd test-e2e
converter-initrd: erofs-utils
	$(call initrd_twice,converter,"$$workspace/target/erofs-utils/mkfs.erofs")

# E2E_SHARD of E2E_SHARDS runs one part of the e2e package's tests, split by gotesplit, which reads
# their names from the sources (go test -list would run TestMain); the host's test runs in the first. E2E_INPUTS names what builds the
# initrds; ci sets it empty and gives a shard the ones its initrd job built.
E2E_SHARDS ?= 1
E2E_SHARD ?= 0
E2E_INPUTS ?= guest-initrd converter-initrd
# Run from source at this version: the module checksum database verifies it. Moved by the PM.
GOTESPLIT := github.com/Songmu/gotesplit/cmd/gotesplit@v0.5.0

test-e2e: $(E2E_INPUTS) $(GUEST_VMLINUX) $(SLUICE)
	@set -e; \
	mkdir -p e2e/target; \
	(cd daemon && CGO_ENABLED=0 go build -o $(CURDIR)/e2e/target/micad ./cmd/micad && CGO_ENABLED=0 go build -o $(CURDIR)/e2e/target/micad-supervisor ./cmd/micad-supervisor); \
	(cd shim && CGO_ENABLED=0 go build -o $(CURDIR)/e2e/target/containerd-shim-mica-v2 ./cmd/containerd-shim-mica-v2); \
	(cd host && CGO_ENABLED=0 go build -o $(CURDIR)/e2e/target/mica-node ./cmd/mica-node && CGO_ENABLED=0 go build -o $(CURDIR)/e2e/target/mica-host ./cmd/mica-host && CGO_ENABLED=0 go build -o $(CURDIR)/e2e/target/mica-device-reader ./cmd/mica-device-reader && CGO_ENABLED=0 go test -c -tags e2e_real -o $(CURDIR)/e2e/target/node.test ./internal/node); \
	(cd mica && CGO_ENABLED=0 go build -o $(CURDIR)/e2e/target/mica ./cmd/mica); \
	export MICA_E2E_MICA=$(CURDIR)/e2e/target/mica; \
	export MICA_E2E_SLUICE=$(CURDIR)/$(SLUICE); \
	tooling/containerd/fetch.sh tooling/containerd/target; \
	set -a; . tooling/containerd/target/inputs.env; set +a; \
	export MICA_E2E_SHIM=$(CURDIR)/e2e/target/containerd-shim-mica-v2; \
	export MICA_E2E_MICA_NODE=$(CURDIR)/e2e/target/mica-node; \
	export MICA_E2E_MICA_HOST=$(CURDIR)/e2e/target/mica-host; \
	export MICA_E2E_DEVICE_READER=$(CURDIR)/e2e/target/mica-device-reader; \
	export MICA_E2E_NODE_TEST=$(CURDIR)/e2e/target/node.test; \
	case "$(E2E_DRIVER)" in firecracker|cloud-hypervisor) ;; *) echo "$@: E2E_DRIVER is \"$(E2E_DRIVER)\", not firecracker or cloud-hypervisor" >&2; exit 1;; esac; \
	tooling/$(E2E_DRIVER)/fetch.sh tooling/$(E2E_DRIVER)/target; \
	set -a; . tooling/$(E2E_DRIVER)/target/inputs.env; set +a; \
	$(guest_kernel_env); \
	export MICA_E2E_DRIVER=$(E2E_DRIVER); \
	if [ "$(E2E_DRIVER)" = firecracker ]; then \
		previous=$(E2E_PREVIOUS_FIRECRACKER); tooling=firecracker; name=MICA_FIRECRACKER; \
	else \
		previous=$(E2E_PREVIOUS_CLOUD_HYPERVISOR); tooling=cloud-hypervisor; name=MICA_CLOUD_HYPERVISOR; \
	fi; \
	FETCH_DL=tooling/$$tooling/target/dl tooling/$$tooling/fetch.sh tooling/$$tooling/target/previous $$previous; \
	export MICA_E2E_PREVIOUS_VMM=$$(. tooling/$$tooling/target/previous/inputs.env; eval echo \$$$$name); \
	export MICA_E2E_PREVIOUS_VMM_SHA256=$$(. tooling/$$tooling/target/previous/inputs.env; eval echo \$$$${name}_SHA256); \
	export MICA_E2E_PREVIOUS_VMM_VERSION=$${previous#v}; \
	mkdir -p e2e/target/_previous; \
	sed -e 's/^\(\tFirecrackerVersion *= \)"[^"]*"/\1"$(patsubst v%,%,$(E2E_PREVIOUS_FIRECRACKER))"/' \
		-e 's/^\(\tCloudHypervisorVersion *= \)"[^"]*"/\1"$(patsubst v%,%,$(E2E_PREVIOUS_CLOUD_HYPERVISOR))"/' \
		lib/release/vmm.go >e2e/target/_previous/vmm.go; \
	printf '{"Replace": {"%s": "%s"}}\n' $(CURDIR)/lib/release/vmm.go $(CURDIR)/e2e/target/_previous/vmm.go >e2e/target/previous-overlay.json; \
	(cd daemon && CGO_ENABLED=0 go build -overlay=$(CURDIR)/e2e/target/previous-overlay.json -o $(CURDIR)/e2e/target/micad-previous ./cmd/micad); \
	export MICA_E2E_PREVIOUS_MICAD=$(CURDIR)/e2e/target/micad-previous; \
	export MICA_INITRD=$(CURDIR)/guest-agent/target/initrd.cpio; \
	export MICA_INITRD_SHA256=$$(sha256sum $(CURDIR)/guest-agent/target/initrd.cpio | cut -d' ' -f1); \
	export MICA_E2E_CONVERTER_INITRD=$(CURDIR)/converter/target/initrd.cpio; \
	export MICA_E2E_CONVERTER_INITRD_SHA256=$$(sha256sum $(CURDIR)/converter/target/initrd.cpio | cut -d' ' -f1); \
	export MICA_E2E_MICAD=$(CURDIR)/e2e/target/micad; \
	export MICA_E2E_SUPERVISOR=$(CURDIR)/e2e/target/micad-supervisor; \
	export FSCK_EROFS=$(CURDIR)/$(EROFS_UTILS)/fsck.erofs MKFS_EROFS=$(CURDIR)/$(EROFS_UTILS)/mkfs.erofs; \
	log=$$(mktemp); trap 'rm -f "$$log"' EXIT; \
	if ! (cd e2e && go run $(GOTESPLIT) -list-mode=ast -total $(E2E_SHARDS) -index $(E2E_SHARD) ./... -- -tags e2e_real -count=1 -v -timeout $(E2E_TIMEOUT) -run '^TestE2E_') >"$$log" 2>&1; then cat "$$log"; exit 1; fi; \
	root=; [ "$$(id -u)" = 0 ] || root='-exec=sudo -n -E'; \
	if [ "$(E2E_SHARD)" = 0 ] && ! (cd host && go test -tags e2e_real -count=1 -v -timeout $(E2E_TIMEOUT) $${root:+"$$root"} -run '^TestE2E_' ./internal/node/) >>"$$log" 2>&1; then cat "$$log"; exit 1; fi; \
	cat "$$log"; \
	grep -oE '^--- (PASS|SKIP): TestE2E_[A-Za-z0-9_]+' "$$log" | awk '{print $$3}' >e2e/target/ran-$(E2E_DRIVER)-$(E2E_SHARD).txt || true; \
	n=$$(grep -c '^--- PASS: TestE2E_' "$$log" || true); \
	echo "$@: $$n test(s) passed under $(E2E_DRIVER), shard $(E2E_SHARD) of $(E2E_SHARDS) of the TestE2E_ tests under the e2e_real tag"; \
	if [ "$$n" -eq 0 ]; then echo "$@: no test ran" >&2; exit 1; fi

# e2e-covered fails when a TestE2E_ function ran in no shard: E2E_RAN holds the ran-<driver>-<shard>
# files the shards of both Drivers wrote.
E2E_RAN ?= e2e/target
e2e-covered:
	@set -e; \
	want=$$(sed -nE 's/^func (TestE2E_[A-Za-z0-9_]+)\(.*/\1/p' e2e/*_test.go host/internal/node/*_test.go | sort); \
	test -n "$$want" || { echo "$@: no TestE2E_ function found" >&2; exit 1; }; \
	for driver in firecracker cloud-hypervisor; do \
		missing=$$(for t in $$want; do grep -qxF "$$t" $(E2E_RAN)/ran-$$driver-*.txt || echo "$$t"; done); \
		test -z "$$missing" || { echo "$@: $$driver: in no shard:" $$missing >&2; exit 1; }; \
		echo "$@: $$driver: each of $$(printf '%s\n' "$$want" | wc -l) TestE2E_ function(s) ran in a shard"; \
	done

# build builds every module on its own, outside the workspace, so a module that builds only with
# go.work's help fails here. Its output goes to /dev/null: a module of one main package would
# otherwise leave the binary in its folder. mica is static: an operator runs it on any Linux
# amd64 host.
# build is its parts in order: build-go over the modules MODULES names, build-bin over mica, build-rust over the workspaces RUST_WORKSPACES names, and
# build-initrd, which builds each initrd twice and compares.
build: $(filter build-%,$(CI_TARGETS))

build-go:
	$(call each_module, $(count_packages); (cd "$$dir" && GOWORK=off go build -o /dev/null ./...))

build-bin:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -o $(BIN)/mica ./mica/cmd/mica
	@echo "$@: $(BIN)/mica: $$(file -b $(BIN)/mica | cut -d, -f1-4)"

build-rust:
	$(call each_rust, $(count_members); $(CARGO) build --workspace --locked; \
	  for pair in $(RUST_BINARIES); do \
	    if [ "$${pair%%:*}" = "$$ws" ]; then \
	      bin="$${pair#*:}"; \
	      $(CARGO) build --release --locked --target $(RUST_TARGET) -p "$$bin"; \
	      echo "$@: $$ws: built $$bin for $(RUST_TARGET)"; \
	    fi; \
	  done)

build-initrd: rebuild-erofs-utils guest-initrd converter-initrd

# Each initrd is part of build: it is written to <workspace>/target/initrd.cpio and its digest
# printed. The binary is built a second time in a fresh target directory, and build fails unless
# that build gives the same digest: the initrd is reproducible. The build line clears RUSTC_WRAPPER,
# so neither build is answered from a compiler cache and the digest comparison reflects the compiler
# rather than the cache. The workspace, Cargo's home and the
# target directory are remapped to fixed names, so no path of the machine that builds is in the
# binary, and the digest does not depend on where the checkout is. The converter's initrd also
# holds the pinned mkfs.erofs, which build.sh has built twice and compared.
# build_initrd takes the target directory, the output, the build's number, the crate and the
# files the initrd holds beside the crate's binary.
define build_initrd
CARGO_TARGET_DIR="$(1)" RUSTC_WRAPPER= $(CARGO) build --release --locked --target $(RUST_TARGET) -p $(4) \
  --config "build.rustflags=[\"--remap-path-prefix=$$workspace=/build\", \"--remap-path-prefix=$$cargo_home=/cargo\", \"--remap-path-prefix=$(1)=/build/target\"]"; \
$(CARGO) run --locked --quiet -p mkinitrd -- "$(1)/$(RUST_TARGET)/release/$(4)" $(5) "$(2)"; \
echo "$@: $(4) build $(3): $$(sha256sum "$(2)" | cut -d' ' -f1)  $$(wc -c < "$(2)") bytes"
endef

# initrd_twice takes the crate, which names its workspace directory, and the files its initrd
# holds beside its binary.
define initrd_twice
@set -e; \
cd $(1); \
workspace=$$PWD; \
cargo_home=$${CARGO_HOME:-$$HOME/.cargo}; \
fresh=$$(mktemp -d); \
trap 'rm -rf "$$fresh"' EXIT; \
$(call build_initrd,$$workspace/target,target/initrd.cpio,1,$(1),$(2)); \
$(call build_initrd,$$fresh/target,$$fresh/initrd.cpio,2,$(1),$(2)); \
if ! cmp -s target/initrd.cpio "$$fresh/initrd.cpio"; then echo "$@: the two $(1) initrd builds differ" >&2; exit 1; fi; \
echo "$@: both $(1) initrd builds give $$(sha256sum target/initrd.cpio | cut -d' ' -f1)"
endef

# audit checks each Rust workspace's dependencies against the RustSec advisories and its sources.
# It fetches the advisory database, so it needs the network and is not part of ci.
audit:
	$(call each_rust, $(count_members); $(CARGO) deny --locked check advisories sources)

# generate regenerates the committed output of every module that has a buf.gen.yaml.
generate:
	$(call each_module, if [ -f "$$dir/buf.gen.yaml" ]; then (cd "$$dir" && $(BUF) generate) && echo "$@: $$dir: generated"; fi)

# generate-check fails when regenerating changes a file of a module that has a buf.gen.yaml.
generate-check:
	$(call each_module, if [ -f "$$dir/buf.gen.yaml" ]; then \
	  snap() { (cd "$$dir" && git ls-files --cached --others --exclude-standard -z | xargs -0 sha256sum); }; \
	  before=$$(snap); \
	  (cd "$$dir" && $(BUF) generate); \
	  after=$$(snap); \
	  if [ "$$before" != "$$after" ]; then echo "$@: $$dir: regenerating changed files" >&2; exit 1; fi; \
	  echo "$@: $$dir: regenerating changed nothing ($$(printf '%s\n' "$$before" | wc -l) files compared)"; \
	fi)

# breaking compares the .proto files with those of the commit where this branch left BREAKING_BASE. A
# change that breaks a caller fails, except in an alpha package, one whose version directory says
# alpha: there it is printed and passes (docs/architecture/target.md, Compatibility). buf's own
# ignore_unstable_packages lets a beta pass too, so the alpha directories are named to buf here, those
# of both sides, as an alpha may go. It prints how many directories with a buf.yaml it compared.
BREAKING_BASE ?= origin/dev
breaking:
	@set -e; \
	base=$$(git merge-base HEAD "$(BREAKING_BASE)"); \
	tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	mkdir "$$tmp/base"; \
	git archive "$$base" | tar -x -C "$$tmp/base"; \
	n=0; alphas=0; failed=0; \
	cd $(CURDIR)/tooling/protogen; \
	for file in $$(cd "$$tmp/base" && find . -name buf.yaml | sort); do \
	  n=$$((n+1)); dir=$$(dirname "$${file#./}"); old="$$tmp/base/$$dir"; new="$(CURDIR)/$$dir"; \
	  if [ ! -f "$$new/buf.yaml" ]; then \
	    kept=$$(find "$$old" -name '*.proto' | grep -Ev '/v[0-9]+alpha[0-9]+/' || true); \
	    if [ -n "$$kept" ]; then echo "$@: $$dir: removed with packages that are not alpha" >&2; failed=1; \
	    else echo "$@: $$dir: removed, alpha packages only"; fi; \
	    continue; \
	  fi; \
	  alpha=$$(for side in "$$old" "$$new"; do (cd "$$side" && find . -name '*.proto' -exec dirname {} +); done | sed 's|^\./||' | grep -E '/v[0-9]+alpha[0-9]+$$' | sort -u || true); \
	  cp "$$new/buf.yaml" "$$tmp/buf.yaml"; \
	  if [ -n "$$alpha" ]; then { echo 'breaking:'; echo '  ignore:'; echo "$$alpha" | sed 's/^/    - /'; } >> "$$tmp/buf.yaml"; fi; \
	  echo "$@: $$dir: $$(find "$$new" -name '*.proto' | wc -l) .proto file(s), $$(echo "$$alpha" | grep -c . || true) alpha package(s)"; \
	  if [ -n "$$alpha" ]; then \
	    alphas=$$((alphas+1)); rc=0; $(BUF) breaking "$$new" --against "$$old" || rc=$$?; \
	    case $$rc in 0) ;; 100) echo "$@: $$dir: the breaks above that are in an alpha package are allowed" ;; *) exit $$rc ;; esac; \
	  fi; \
	  $(BUF) breaking "$$new" --config "$$tmp/buf.yaml" --against "$$old" --against-config "$$tmp/buf.yaml" || \
	    { echo "$@: $$dir: a package that is not alpha breaks its callers, or buf failed" >&2; failed=1; }; \
	done; \
	if [ "$$n" -eq 0 ]; then echo "$@: no buf.yaml at $$base" >&2; exit 1; fi; \
	echo "$@: compared $$n directories with a buf.yaml at $$base; $$alphas hold alpha packages"; \
	exit "$$failed"

# builder-check builds the builder image from image/builder/Dockerfile and fails unless its config
# digest is the one of image/builder/builder.env, which image/pkgs/build.sh checks again for the
# stage 0 of the kernel. The pull request that changes the Dockerfile carries the new digest, so
# CI runs this on every pull request. A machine that holds the image does not rebuild it, so run
# `docker rmi naru-builder:<digest>` first to check from scratch.
builder-check:
	image/builder/run.sh true

# guest-kernel builds the guest kernel the mica-guest package carries in BuildKit, with
# image/pkgs/build.sh, which needs the Docker daemon, into $(GUEST_KERNEL)/kernel-guest-naru:
# vmlinux, and kernel.config, its .config.
guest-kernel:
	image/pkgs/build.sh $(GUEST_KERNEL)
	ls -l $(GUEST_KERNEL)/kernel-guest-naru

# RELEASES_URL is where the release store serves a release's files, without the version, which the
# guest package's SOURCES names. The release workflow sets it from its settings (ADR 0095); a build
# by hand takes the address of the project's store.
RELEASES_URL ?= https://dl.garam.sh/mica

# packages builds the .deb, the .rpm and the Arch package (.pkg.tar.zst) of each package of
# packaging/nfpm (ADR 0080, ADR 0086) into $(PACKAGES_DIR) for VERSION, a tag such as v0.1.0, and
# checks them with mica-pkgcheck: each package's files, modes and owners, its dependencies, licence
# and maintainer scripts in every format, and systemd-analyze verify over the units. The programs are built as release builds; the guest files are the two initrds and
# guest-kernel's kernel; the VMMs are the Firecracker and Cloud Hypervisor binaries and licence
# notices that tooling/firecracker/fetch.sh and tooling/cloud-hypervisor/fetch.sh download into
# $(VMM_FETCH), which is kept between runs, and verify against their pins (ADR 0090). It also builds containerd-shim-mica-v2, which the package mica-node carries with the
# containerd drop-in and the k3s template of its two runtime handlers (ADR 0120 item 4), and, with
# packaging/talos/build.sh, the Talos system extension that carries it and the same handlers into
# $(TALOS_EXTENSION_DIR), an OCI image layout tar (ADR 0154). The packages are amd64 only.
PACKAGES_DIR := $(BUILD)/packages
TALOS_EXTENSION_DIR := $(BUILD)/talos-extension
PACKAGE_INPUTS := $(BUILD)/package-inputs
VMM_FETCH := $(BUILD)/vmm
PACKAGE_PROGRAMS := daemon:micad daemon:micad-supervisor mica:mica shim:containerd-shim-mica-v2
# RELEASE_STAMP stamps VERSION into a program as the release it was built for, which the shim, the
# node agent and mica-controller check their release window by (ADR 0188); a program that does not
# link lib/release is not changed by it.
RELEASE_STAMP = -ldflags='-X github.com/garamsh/mica/lib/release.version=$(VERSION)'
# PACKAGES_KERNEL is the target that makes the guest kernel of the packages: guest-kernel builds it
# anew, and test-kubernetes takes the one that is there.
PACKAGES_KERNEL ?= guest-kernel
packages: guest-initrd converter-initrd $(PACKAGES_KERNEL)
	@set -e; \
	if [ "$(RELEASE_ARCH)" != amd64 ]; then echo "$@: the packages are amd64 only, not $(RELEASE_ARCH)" >&2; exit 1; fi; \
	rm -rf $(PACKAGE_INPUTS) $(PACKAGES_DIR) $(TALOS_EXTENSION_DIR); \
	mkdir -p $(PACKAGE_INPUTS)/bin $(PACKAGE_INPUTS)/guest; \
	for prog in $(PACKAGE_PROGRAMS); do \
	  (cd $${prog%%:*} && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false $(RELEASE_STAMP) -o $(PACKAGE_INPUTS)/bin/$${prog#*:} ./cmd/$${prog#*:}); \
	done; \
	cp $(GUEST_KERNEL)/kernel-guest-naru/vmlinux $(GUEST_KERNEL)/kernel-guest-naru/kernel.config $(PACKAGE_INPUTS)/guest/; \
	cp guest-agent/target/initrd.cpio $(PACKAGE_INPUTS)/guest/guest-initrd.cpio; \
	cp converter/target/initrd.cpio $(PACKAGE_INPUTS)/guest/converter-initrd.cpio; \
	tooling/firecracker/fetch.sh $(VMM_FETCH)/firecracker; \
	tooling/cloud-hypervisor/fetch.sh $(VMM_FETCH)/cloud-hypervisor; \
	packaging/vmm-inputs.sh $(VMM_FETCH)/firecracker $(VMM_FETCH)/cloud-hypervisor $(PACKAGE_INPUTS); \
	RELEASES_URL="$(RELEASES_URL)" packaging/build.sh "$(VERSION)" $(PACKAGE_INPUTS) $(PACKAGES_DIR); \
	packaging/talos/build.sh "$(VERSION)" $(RELEASE_ARCH) $(PACKAGE_INPUTS)/bin/containerd-shim-mica-v2 $(TALOS_EXTENSION_DIR); \
	cd tooling/packages && go run ./cmd/mica-pkgcheck $(PACKAGES_DIR) "$(VERSION)"

# repository builds the signed package repositories of $(PACKAGES_DIR) into $(REPOSITORY_DIR) with
# packaging/repository.sh: an apt repository under deb/ and a dnf repository under rpm/, signed with
# the OpenPGP key in the environment variable PACKAGES_SIGNING_KEY (and PACKAGES_SIGNING_PASSPHRASE
# when the key has one), which only a workflow's secrets hold (ADR 0080, ADR 0095), with the public
# key, the dnf .repo file and the apt source for REPOSITORY_URL, which the caller gives: the release
# workflow runs it for a release that is not a pre-release (ADR 0116). It needs dpkg-scanpackages, gpg, rpmsign and createrepo_c.
REPOSITORY_DIR := $(BUILD)/repository
REPOSITORY_URL ?= $(error REPOSITORY_URL is not set)
repository:
	packaging/repository.sh $(PACKAGES_DIR) $(REPOSITORY_DIR) $(REPOSITORY_URL)

# device-driver builds the device driver and leaves it in the Features display, sound, elements and wayland, whose
# install.sh installs it: mica plugin build takes nothing but a Feature's directory. Git ignores it there.
.PHONY: device-driver
device-driver:
	cd drivers && cargo build --release --locked --target $(RUST_TARGET) --bin mica-device-driver
	for id in display sound elements wayland; do install -D -m 0755 drivers/target/$(RUST_TARGET)/release/mica-device-driver plugins/$$id/bin/mica-device-driver || exit 1; done

# test-devices runs the drivers of a computer's devices (drivers/) on real X screens, Wayland
# compositors and sound servers, and on the elements of real programs: the tests of e2e/devices/, the
# Driver contract's suite among them. It needs Xvfb, sway with Xwayland, PipeWire with WirePlumber 0.4,
# pacat, D-Bus's daemon, at-spi2-core, Python 3 with PyGObject, GTK 3 and GTK 4, Google Chrome and
# Firefox, and neither root nor a VM, and it is not part of ci: the pipeline runs it in the job of the drivers' Rust workspace.
.PHONY: test-devices
test-devices:
	cd drivers && cargo build --locked --bin mica-device-driver-unix
	@log=$$(mktemp); trap 'rm -f "$$log"' EXIT; \
	export MICA_DEVICE_DRIVER=$(CURDIR)/drivers/target/debug/mica-device-driver-unix; \
	if ! (cd e2e && go test -tags devices_real -count=1 -v -timeout 5m ./devices) >"$$log" 2>&1; then cat "$$log"; exit 1; fi; \
	grep '^ *--- ' "$$log"; \
	n=$$(grep -c '^--- PASS: Test' "$$log" || true); \
	echo "$@: $$n test(s) passed, selected by the devices_real tag in e2e/devices"; \
	[ "$$n" -gt 0 ]

# test-h264 decodes with ffmpeg what the encoder of a computer's screen writes, and compares every sample
# with what the encoder takes a decoder to have (host/internal/devices/h264/). It needs ffmpeg, and it is
# not part of ci: the pipeline runs it in the job of the host's Go module.
.PHONY: test-h264
test-h264:
	cd host && go test -tags ffmpeg_real -count=1 ./internal/devices/h264

# test-screen opens the page of mica computer screen in Chrome and works a fake computer with its mouse and
# keyboard (mica/internal/screen/). It needs Chrome, which CHROME names (google-chrome without it), and it
# is not part of ci: the pipeline runs it in the job of the mica Go module.
.PHONY: test-screen
test-screen:
	cd mica && go test -tags chrome_real -count=10 -run '^TestChrome' -v ./internal/screen

# test-display-plugin starts the display plugin of the image layout DISPLAY_LAYOUT, which mica plugin build
# made, in VMs of the micad that serves at MICAD_SOCKET and has its layers in MICAD_LAYERS: its drivers
# answer in e2e/plugins, and with the node agent of host/internal/node, which turns them on by a Sandbox's
# list, they pass the Computer contract's suite. The log says how long a click and a wake take until a
# client has their picture. It runs as root. It is not part of ci:
# .github/workflows/plugins.yml runs it on the plugin it built.
DISPLAY_TEST := $(CURDIR)/e2e/target/display
.PHONY: test-display-plugin
test-display-plugin:
	@set -e; mkdir -p $(DISPLAY_TEST)/reader; log=$(DISPLAY_TEST)/log; \
	(cd host && CGO_ENABLED=0 go build -o $(DISPLAY_TEST)/reader/mica-device-reader ./cmd/mica-device-reader && CGO_ENABLED=0 go test -c -tags e2e_real,plugins_real -o $(DISPLAY_TEST)/node.test ./internal/node); \
	(cd e2e && CGO_ENABLED=0 go build -o $(DISPLAY_TEST)/window ./testdata/window); \
	export MICAD_SOCKET=$(MICAD_SOCKET) MICAD_LAYERS=$(MICAD_LAYERS) DISPLAY_LAYOUT=$(DISPLAY_LAYOUT); \
	export DEVICE_READER=$(DISPLAY_TEST)/reader/mica-device-reader DISPLAY_WINDOW=$(DISPLAY_TEST)/window; \
	if ! (cd e2e && go test -tags plugins_real -count=1 -v -timeout 10m -run '^TestTheDisplayPlugin' ./plugins) >$$log 2>&1; then cat $$log; exit 1; fi; \
	if ! (cd $(DISPLAY_TEST) && ./node.test -test.run '^TestDisplayPlugin_' -test.v -test.parallel 4 -test.timeout 20m) >>$$log 2>&1; then cat $$log; exit 1; fi; \
	cat $$log; \
	for test in TestTheDisplayPluginServesItsScreenAndItsDrivers TestDisplayPlugin_PassesTheComputerContract TestDisplayPlugin_SaysHowLongAClickAndAWakeTakeToBeSeen; do \
	  grep -q "^--- PASS: $$test " $$log || { echo "$@: $$test did not run" >&2; exit 1; }; \
	done; \
	echo "$@: the display plugin passed its test and the Computer contract's"

# test-wayland-plugin starts the wayland plugin of the image layout WAYLAND_LAYOUT as test-display-plugin
# starts the display plugin, with the same scenarios, and turns both on in one computer, where the drivers
# of the later one stay off. The log says what test-display-plugin's says of the display plugin.
WAYLAND_TEST := $(CURDIR)/e2e/target/wayland
.PHONY: test-wayland-plugin
test-wayland-plugin:
	@set -e; mkdir -p $(WAYLAND_TEST)/reader; log=$(WAYLAND_TEST)/log; \
	(cd host && CGO_ENABLED=0 go build -o $(WAYLAND_TEST)/reader/mica-device-reader ./cmd/mica-device-reader && CGO_ENABLED=0 go test -c -tags e2e_real,plugins_real -o $(WAYLAND_TEST)/node.test ./internal/node); \
	(cd e2e && CGO_ENABLED=0 go build -o $(WAYLAND_TEST)/ ./testdata/window ./testdata/waylandwindow); \
	export MICAD_SOCKET=$(MICAD_SOCKET) MICAD_LAYERS=$(MICAD_LAYERS) DISPLAY_LAYOUT=$(DISPLAY_LAYOUT) WAYLAND_LAYOUT=$(WAYLAND_LAYOUT); \
	export DEVICE_READER=$(WAYLAND_TEST)/reader/mica-device-reader DISPLAY_WINDOW=$(WAYLAND_TEST)/window WAYLAND_WINDOW=$(WAYLAND_TEST)/waylandwindow; \
	if ! (cd e2e && go test -tags plugins_real -count=1 -v -timeout 10m -run '^TestTheWaylandPlugin' ./plugins) >$$log 2>&1; then cat $$log; exit 1; fi; \
	if ! (cd $(WAYLAND_TEST) && ./node.test -test.run '^TestWaylandPlugin_' -test.v -test.parallel 4 -test.timeout 20m) >>$$log 2>&1; then cat $$log; exit 1; fi; \
	cat $$log; \
	for test in TestTheWaylandPluginServesItsScreenAndItsDrivers TestWaylandPlugin_PassesTheComputerContract TestWaylandPlugin_AndTheDisplayPluginShareNoComputer TestWaylandPlugin_SaysHowLongAClickAndAWakeTakeToBeSeen; do \
	  grep -q "^--- PASS: $$test " $$log || { echo "$@: $$test did not run" >&2; exit 1; }; \
	done; \
	echo "$@: the wayland plugin passed its test and the Computer contract's"

# test-sound-plugin starts the sound plugin of the image layout SOUND_LAYOUT, which mica plugin build made,
# in VMs of the micad that serves at MICAD_SOCKET and has its layers in MICAD_LAYERS: its drivers pass the
# Driver contract's suite, and a program in the VM plays and records with them (e2e/plugins). The log says
# how long sound takes each way and what memory the drivers and their sound server have. It runs as root. It
# is not part of ci: .github/workflows/plugins.yml runs it on the plugin it built.
SOUND_TEST := $(CURDIR)/e2e/target/sound
.PHONY: test-sound-plugin
test-sound-plugin:
	@set -e; mkdir -p $(SOUND_TEST)/reader; log=$(SOUND_TEST)/log; \
	(cd host && CGO_ENABLED=0 go build -o $(SOUND_TEST)/reader/mica-device-reader ./cmd/mica-device-reader && CGO_ENABLED=0 go test -c -tags e2e_real,plugins_real -o $(SOUND_TEST)/node.test ./internal/node); \
	(cd e2e && CGO_ENABLED=0 go build -o $(SOUND_TEST)/sound ./plugins/sound); \
	export MICAD_SOCKET=$(MICAD_SOCKET) MICAD_LAYERS=$(MICAD_LAYERS) SOUND_LAYOUT=$(SOUND_LAYOUT) SOUND_PROGRAM=$(SOUND_TEST)/sound DEVICE_READER=$(SOUND_TEST)/reader/mica-device-reader; \
	if ! (cd e2e && go test -tags plugins_real -count=1 -v -timeout 15m -run '^TestTheSoundPlugin' ./plugins) >$$log 2>&1; then cat $$log; exit 1; fi; \
	if ! (cd $(SOUND_TEST) && ./node.test -test.run '^TestSoundPlugin_' -test.v -test.timeout 10m) >>$$log 2>&1; then cat $$log; exit 1; fi; \
	cat $$log; \
	for test in TestTheSoundPluginServesItsSpeakerAndItsMicrophone TestSoundPlugin_SaysHowLongSoundTakesThroughASession; do \
	  grep -q "^--- PASS: $$test " $$log || { echo "$@: $$test did not run" >&2; exit 1; }; \
	done; \
	echo "$@: the sound plugin passed its test and the Driver contract's"

# test-elements-plugin starts the elements plugin of the image layout ELEMENTS_LAYOUT beside the display
# plugin of DISPLAY_LAYOUT, which mica plugin build made, in VMs of the micad that serves at MICAD_SOCKET and
# has its layers in MICAD_LAYERS: its driver passes the Driver contract's suite on a dialog that the test
# installs in the VM from the base's packages, which it reaches through the egress gateway at EGRESS_CONTROL,
# and presses its button (e2e/plugins). The log says how long a
# reading takes and what memory the driver and its bus have. It runs as root. It is not part of ci:
# .github/workflows/plugins.yml runs it on the plugins it built.
ELEMENTS_TEST := $(CURDIR)/e2e/target/elements
.PHONY: test-elements-plugin
test-elements-plugin:
	@set -e; mkdir -p $(ELEMENTS_TEST); log=$(ELEMENTS_TEST)/log; \
	export MICAD_SOCKET=$(MICAD_SOCKET) MICAD_LAYERS=$(MICAD_LAYERS) EGRESS_CONTROL=$(EGRESS_CONTROL) DISPLAY_LAYOUT=$(DISPLAY_LAYOUT) ELEMENTS_LAYOUT=$(ELEMENTS_LAYOUT); \
	if ! (cd e2e && go test -tags plugins_real -count=1 -v -timeout 15m -run '^TestTheElementsPlugin' ./plugins) >$$log 2>&1; then cat $$log; exit 1; fi; \
	cat $$log; \
	grep -q "^--- PASS: TestTheElementsPluginReadsAndPressesWhatTheScreenShows " $$log || { echo "$@: the test did not run" >&2; exit 1; }; \
	echo "$@: the elements plugin passed its test and the Driver contract's"

# test-desk-plugins turns on the display, the sound and the elements plugins of the image layouts
# DISPLAY_LAYOUT, SOUND_LAYOUT and ELEMENTS_LAYOUT, which mica plugin build made, by a Sandbox's list in one
# VM of the micad that serves at MICAD_SOCKET and has its layers in MICAD_LAYERS: in a session with that
# computer their drivers pass what the Computer contract's suite asks of the speaker, the microphone and the
# elements (host/internal/node). The test's window is of the base's packages, which the VM reaches through the
# egress gateway at EGRESS_CONTROL. It runs as root. It is not part of ci: .github/workflows/plugins.yml runs it
# on the plugins it built.
DESK_TEST := $(CURDIR)/e2e/target/desk
.PHONY: test-desk-plugins
test-desk-plugins:
	@set -e; mkdir -p $(DESK_TEST)/reader; log=$(DESK_TEST)/log; \
	(cd host && CGO_ENABLED=0 go build -o $(DESK_TEST)/reader/mica-device-reader ./cmd/mica-device-reader && CGO_ENABLED=0 go test -c -tags e2e_real,plugins_real -o $(DESK_TEST)/node.test ./internal/node); \
	export MICAD_SOCKET=$(MICAD_SOCKET) MICAD_LAYERS=$(MICAD_LAYERS) EGRESS_CONTROL=$(EGRESS_CONTROL) DISPLAY_LAYOUT=$(DISPLAY_LAYOUT) SOUND_LAYOUT=$(SOUND_LAYOUT) ELEMENTS_LAYOUT=$(ELEMENTS_LAYOUT); \
	export DEVICE_READER=$(DESK_TEST)/reader/mica-device-reader ELEMENTS_WINDOW=$(CURDIR)/e2e/testdata/elements/window.py; \
	if ! (cd $(DESK_TEST) && ./node.test -test.run '^TestDesk_' -test.v -test.timeout 15m) >$$log 2>&1; then cat $$log; exit 1; fi; \
	cat $$log; \
	grep -q "^--- PASS: TestDesk_PassesTheComputerContractWithEveryDevice " $$log || { echo "$@: the test did not run" >&2; exit 1; }; \
	echo "$@: the three plugins passed the Computer contract's suite"

# test-kubernetes makes this machine a Kubernetes node that runs MICA (e2e/kubernetes/node.sh: k3s,
# the package mica-node and the chart, built from this tree) and runs the tests of e2e/kubernetes/ on
# it, Pods of mica-light with a claim among them. It changes the whole machine and takes nothing
# back, so it needs MICA_DISPOSABLE_MACHINE=1, and with it sudo, KVM, Docker and helm. It is not part
# of ci: the pipeline runs it on a full run (.github/workflows/kubernetes.yml). It takes the guest
# kernel test-e2e boots, which is built only when it is missing.
KUBERNETES_OUT := $(BUILD)/kubernetes
KUBERNETES_VERSION := v0.0.0
KUBERNETES_NODE := sudo MICA_DISPOSABLE_MACHINE=1 e2e/kubernetes/node.sh
# kubernetes_tree <version>: the arguments node.sh takes the tree's MICA by: the version, and its
# packages, chart and images.
kubernetes_tree = $(1) $(PACKAGES_DIR) $(BUNDLE_DIR)/mica-chart-$(1).tgz $(KUBERNETES_OUT)/images

define require_disposable_machine
@if [ "$$MICA_DISPOSABLE_MACHINE" != 1 ]; then \
  echo "$@: this installs a Kubernetes node on this machine and takes nothing back; set MICA_DISPOSABLE_MACHINE=1 on one that is thrown away" >&2; exit 1; fi
endef

# build_kubernetes_tree <version>: what kubernetes_tree names.
define build_kubernetes_tree
$(MAKE) packages VERSION=$(1) PACKAGES_KERNEL=$(GUEST_VMLINUX)
$(MAKE) bundle VERSION=$(1)
@set -e; mkdir -p $(KUBERNETES_OUT); \
docker buildx create --name mica-kubernetes --driver docker-container >/dev/null; \
BUILDX_BUILDER=mica-kubernetes packaging/bundle/images.sh $(1) $(PACKAGES_DIR) $(KUBERNETES_OUT)/images; \
docker buildx rm mica-kubernetes
endef

# run_kubernetes_tests <build tag>,<node.sh's arguments of the MICA to install>,<time limit>,<environment>
define run_kubernetes_tests
tooling/k3s/fetch.sh tooling/k3s/target
@set -e; \
(cd e2e && go test -c -tags $(1) -o $(KUBERNETES_OUT)/kubernetes.test ./kubernetes && CGO_ENABLED=0 go build -o $(KUBERNETES_OUT)/ ./kubernetes/ask ./kubernetes/app); \
log=$$(mktemp); trap 'rm -f "$$log"' EXIT; \
$(KUBERNETES_NODE) $(2) tooling/k3s/target $(CURDIR)/build/test-images || { $(KUBERNETES_NODE) logs; exit 1; }; \
sudo MICA_DISPOSABLE_MACHINE=1 KUBECONFIG=/etc/rancher/k3s/k3s.yaml $(4) $(KUBERNETES_OUT)/kubernetes.test -test.v -test.parallel 8 -test.timeout $(3) 2>&1 | tee "$$log"; \
n=$$(grep -c '^--- PASS: Test' "$$log" || true); \
echo "$@: $$n test(s) passed, selected by the $(1) tag in e2e/kubernetes"; \
if [ "$$n" -eq 0 ] || grep -q '^FAIL\|^panic:\|^--- FAIL' "$$log" || ! grep -q '^PASS$$' "$$log"; then $(KUBERNETES_NODE) logs; exit 1; fi
endef

.PHONY: test-kubernetes
test-kubernetes:
	$(require_disposable_machine)
	$(call build_kubernetes_tree,$(KUBERNETES_VERSION))
	$(call run_kubernetes_tests,kubernetes_real,$(call kubernetes_tree,$(KUBERNETES_VERSION)),30m,MICA_CHART=$(BUNDLE_DIR)/mica-chart-$(KUBERNETES_VERSION).tgz)

# test-kubernetes-upgrade makes this machine a node of the release before this tree's
# (tooling/previous-release/fetch.sh) as test-kubernetes makes one of the tree, and upgrades it to the
# tree by the steps of docs/operations/cluster-upgrade.md under running and saved VMs. The tree is
# built as the first release of the next minor, since the upgrade's checks go by the versions. It
# needs what test-kubernetes needs, and skopeo.
PREVIOUS_RELEASE = $(shell tooling/previous-release/fetch.sh version)
PREVIOUS_RELEASE_DIR = $(CURDIR)/tooling/previous-release/target/$(PREVIOUS_RELEASE)
KUBERNETES_BEFORE = $(PREVIOUS_RELEASE) $(PREVIOUS_RELEASE_DIR) $(PREVIOUS_RELEASE_DIR)/mica-chart-$(PREVIOUS_RELEASE).tgz $(PREVIOUS_RELEASE_DIR)
UPGRADE_VERSION = $(shell tooling/previous-release/fetch.sh next)
.PHONY: test-kubernetes-upgrade
test-kubernetes-upgrade:
	$(require_disposable_machine)
	tooling/previous-release/fetch.sh tooling/previous-release/target
	$(call build_kubernetes_tree,$(UPGRADE_VERSION))
	$(call run_kubernetes_tests,kubernetes_upgrade,$(KUBERNETES_BEFORE),40m,UPGRADE_FROM="$(KUBERNETES_BEFORE)" UPGRADE_TO="$(call kubernetes_tree,$(UPGRADE_VERSION))")

# test-host-upgrade installs the release before's packages on this machine, has systemd run micad
# with Machines, upgrades the packages to the tree's and goes back, by docs/operations/upgrade.md, on
# each VMM. It needs what test-kubernetes-upgrade needs but helm.
.PHONY: test-host-upgrade
test-host-upgrade:
	$(require_disposable_machine)
	tooling/previous-release/fetch.sh tooling/previous-release/target
	$(MAKE) packages VERSION=$(UPGRADE_VERSION) PACKAGES_KERNEL=$(GUEST_VMLINUX)
	sudo e2e/kubernetes/registry.sh $(CURDIR)/build/test-images
	@set -e; mkdir -p $(BUILD)/host; \
	(cd e2e && go test -c -tags host_upgrade -o $(BUILD)/host/host.test ./host); \
	image=$$(grep -oE 'registry\.test:5443/library/busybox@sha256:[0-9a-f]{64}' e2e/kubernetes/cluster_test.go); \
	sudo MICA_DISPOSABLE_MACHINE=1 UPGRADE_IMAGE="$$image" UPGRADE_FROM="$(PREVIOUS_RELEASE) $(PREVIOUS_RELEASE_DIR)" \
	  UPGRADE_TO="$(UPGRADE_VERSION) $(PACKAGES_DIR)" $(BUILD)/host/host.test -test.v -test.timeout 30m

# test-first-computer runs the commands of docs/operations/first-computer.md on this machine, from nothing
# of Kubernetes to a computer whose screen Chrome clicks and types in, before and after its sleep
# (e2e/kubernetes/first-computer.sh). DISPLAY_LAYOUT is the plugin display as mica plugin build leaves it.
# It needs what test-kubernetes needs, skopeo and Chrome, and runs in .github/workflows/plugins.yml.
.PHONY: test-first-computer
test-first-computer:
	$(require_disposable_machine)
	@test -d "$(DISPLAY_LAYOUT)" || { echo "$@: DISPLAY_LAYOUT names no image layout" >&2; exit 1; }
	$(call build_kubernetes_tree,$(KUBERNETES_VERSION))
	tooling/k3s/fetch.sh tooling/k3s/target
	cd mica && go test -c -tags computer_real -o $(KUBERNETES_OUT)/screen.test ./internal/screen
	e2e/kubernetes/first-computer.sh $(call kubernetes_tree,$(KUBERNETES_VERSION)) $(CURDIR)/tooling/k3s/target $(CURDIR)/build/test-images \
	  $(abspath $(DISPLAY_LAYOUT)) $(KUBERNETES_OUT)/screen.test || { $(KUBERNETES_NODE) logs; exit 1; }

# bundle builds the files of the install bundle (ADR 0120 item 4, ADR 0178) that a release carries as
# assets, into $(BUNDLE_DIR) for VERSION: the chart as mica-chart-<VERSION>.tgz, the same objects
# rendered as mica-manifests-<VERSION>.yaml (make manifests), and the Talos system extension of the
# shim, which packaging/talos/build.sh writes as an OCI image layout tar. The chart's version and
# appVersion and the tag of its images are VERSION and nothing else: the chart in the repository
# keeps 0.0.0-dev. The container images are not files; packaging/bundle/images.sh builds them.
BUNDLE_DIR := $(BUILD)/bundle
.PHONY: bundle
bundle: manifests
	@set -e; \
	rm -rf $(BUNDLE_DIR); mkdir -p $(BUNDLE_DIR) $(BUILD)/bundle-inputs; \
	(cd shim && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false $(RELEASE_STAMP) -o $(BUILD)/bundle-inputs/containerd-shim-mica-v2 ./cmd/containerd-shim-mica-v2); \
	packaging/talos/build.sh "$(VERSION)" $(RELEASE_ARCH) $(BUILD)/bundle-inputs/containerd-shim-mica-v2 $(BUNDLE_DIR); \
	cp deploy/manifests/mica-$(patsubst v%,%,$(VERSION)).tgz $(BUNDLE_DIR)/mica-chart-$(VERSION).tgz; \
	cp deploy/manifests/mica-$(VERSION).yaml $(BUNDLE_DIR)/mica-manifests-$(VERSION).yaml; \
	echo "$@: $$(ls $(BUNDLE_DIR) | wc -l) file(s) in $(BUNDLE_DIR), selected by listing it after the build"

# release-bundle is what the release workflow does with the install bundle, run on this machine and
# publishing nothing: make bundle, then SHA256SUMS over its files and the release index entry of
# them (packaging/release-index.sh), printed with the checks that the chart and the manifests name
# VERSION's images. With BUNDLE_PACKAGES, a directory of the .deb files make packages built, it also
# builds the container images as OCI layout tars and lists them in the entry (packaging/bundle/images.sh),
# which needs Docker.
BUNDLE_PACKAGES ?=
.PHONY: release-bundle
release-bundle: bundle
	@set -e; \
	packaging/bundle/check.sh "$(VERSION)" $(BUNDLE_DIR); \
	images=; \
	if [ -n "$(BUNDLE_PACKAGES)" ]; then packaging/bundle/images.sh "$(VERSION)" "$(BUNDLE_PACKAGES)" $(BUNDLE_DIR)/images; images=$(BUNDLE_DIR)/images/images.json; fi; \
	(cd $(BUNDLE_DIR) && sha256sum -- mica-* >SHA256SUMS); \
	packaging/release-index.sh $(BUNDLE_DIR)/none.json "$(VERSION)" "$$(git rev-parse HEAD)" $(BUNDLE_DIR) $$images >$(BUNDLE_DIR)/index.json; \
	jq -c '.releases[0] | {version, prerelease, files: [.files[].name], images}' $(BUNDLE_DIR)/index.json

# release builds the assets of a release into build/release, for the architecture of the machine
# running it: the install bundle's chart, manifests and Talos extension (bundle), micad and micad-supervisor, the Guest Agent's and the converter's initrds, which the two initrd targets build twice and compare, the .deb, .rpm and .pkg.tar.zst files of packages (ADR
# 0086, ADR 0090), and what the GPLv2 asks of the guest kernel the mica-guest package carries (ADR 0080): the
# kernel's source tarball, fetched from its pin and checked against its SHA-256, the .config it was
# built with, and the scripts and configuration that build it, a git archive of HEAD. Every file is
# named for what it is, VERSION and the architecture, and SHA256SUMS lists them all, so a file added
# to the directory is an asset. Go builds with -trimpath and -buildvcs=false and without cgo, so the
# binaries do not depend on the checkout's path, its history or the host's libc. sign-release signs
# the package files and SHA256SUMS, and the release workflow signs SHA256SUMS with cosign too. VERSION
# is the tag the release is cut for and has no default.
RELEASE_DIR := build/release
RELEASE_ARCH := $(if $(filter x86_64,$(shell uname -m)),amd64,$(if $(filter aarch64 arm64,$(shell uname -m)),arm64,$(error release: no architecture for $(shell uname -m))))
GUEST_KERNEL_SCRIPTS := image/build.env image/builder image/pkgs/build.sh image/pkgs/docker-bake.hcl image/pkgs/fetch.sh image/pkgs/kernel
.PHONY: release
release: packages bundle
	@set -e; \
	if ! printf '%s' "$(VERSION)" | grep -Eq '^v[0-9A-Za-z][0-9A-Za-z.+-]*$$'; then \
	  echo "$@: VERSION is \"$(VERSION)\", not a tag name starting with v" >&2; exit 1; fi; \
	rm -rf $(RELEASE_DIR); mkdir -p $(RELEASE_DIR); \
	cp $(BUNDLE_DIR)/* $(RELEASE_DIR)/; \
	for bin in micad micad-supervisor; do \
	  (cd daemon && CGO_ENABLED=0 GOOS=linux GOARCH=$(RELEASE_ARCH) go build -trimpath -buildvcs=false -o $(CURDIR)/$(RELEASE_DIR)/$$bin-$(VERSION)-linux-$(RELEASE_ARCH) ./cmd/$$bin); \
	done; \
	cp guest-agent/target/initrd.cpio $(RELEASE_DIR)/guest-agent-initrd-$(VERSION)-linux-$(RELEASE_ARCH).cpio; \
	cp converter/target/initrd.cpio $(RELEASE_DIR)/converter-initrd-$(VERSION)-linux-$(RELEASE_ARCH).cpio; \
	cp $(PACKAGES_DIR)/*.deb $(PACKAGES_DIR)/*.rpm $(PACKAGES_DIR)/*.pkg.tar.zst $(RELEASE_DIR)/; \
	. image/pkgs/kernel/pin.env; \
	image/pkgs/fetch.sh "$$KERNEL_URL" "$$KERNEL_SHA256" $(RELEASE_DIR)/linux-$$KERNEL_VERSION.tar.xz; \
	cp $(GUEST_KERNEL)/kernel-guest-naru/kernel.config $(RELEASE_DIR)/mica-guest-kernel-$(VERSION)-linux-$(RELEASE_ARCH).config; \
	git archive --format=tar --prefix=mica-guest-kernel-build-$(VERSION)/ -o $(RELEASE_DIR)/mica-guest-kernel-build-$(VERSION).tar HEAD $(GUEST_KERNEL_SCRIPTS); \
	(cd $(RELEASE_DIR) && sha256sum -- * >../SHA256SUMS && mv ../SHA256SUMS SHA256SUMS); \
	n=$$(wc -l <$(RELEASE_DIR)/SHA256SUMS); \
	echo "$@: $$n asset(s) for $(VERSION) linux/$(RELEASE_ARCH), selected by listing $(RELEASE_DIR) after the build"; \
	if [ "$$n" -ne 28 ]; then echo "$@: expected 28 assets: 2 programs, 2 initrds, 18 package files, the guest kernel's source, .config and build scripts, and the install bundle's chart, manifests and Talos extension" >&2; exit 1; fi; \
	cat $(RELEASE_DIR)/SHA256SUMS

# manifests packages the install bundle's chart, deploy/helm/mica, at the release's version as
# deploy/manifests/mica-<version>.tgz and renders that package as plain manifests (ADR 0120 item 4)
# into deploy/manifests/mica-$(VERSION).yaml, both of which the repository ignores: the chart's
# images at the release's version, the release's namespace mica-system made in it, agent-sandbox's
# CRDs included, and the webhook's serving pair issued by cert-manager, so no private key is in the
# file. VERSION is the release's tag; it needs helm.
.PHONY: manifests
manifests:
	@set -e; \
	if ! printf '%s' "$(VERSION)" | grep -Eq '^v[0-9A-Za-z][0-9A-Za-z.+-]*$$'; then \
	  echo "$@: VERSION is \"$(VERSION)\", not a tag name starting with v" >&2; exit 1; fi; \
	v=$$(printf '%s' "$(VERSION)" | sed 's/^v//'); out=deploy/manifests/mica-$(VERSION).yaml; \
	helm package deploy/helm/mica --version "$$v" --app-version "$(VERSION)" --destination deploy/manifests >/dev/null; \
	helm template mica "deploy/manifests/mica-$$v.tgz" --namespace mica-system --include-crds \
	  --set createNamespace=true --set controller.webhook.certManager.enabled=true >"$$out"; \
	if grep -q 'tls.key:' "$$out"; then echo "$@: $$out holds a private key" >&2; rm -f "$$out"; exit 1; fi; \
	echo "$@: deploy/manifests/mica-$$v.tgz and $$out, $$(grep -c '^kind:' "$$out") object(s)"

# sign-release signs the package files and SHA256SUMS of $(RELEASE_DIR), as make release wrote them,
# with mica-pkgsign (ADR 0106): a header signature in each .rpm (rpmsign), a detached <file>.sig beside
# each Arch package, the public key as mica.asc, and SHA256SUMS written again over them all and
# signed as SHA256SUMS.asc, which covers the .deb files and every other asset. It then checks each
# signature with the public key alone. The key is the armored OpenPGP secret key in the environment
# variable PACKAGES_SIGNING_KEY, with its passphrase, if any, in PACKAGES_SIGNING_PASSPHRASE, which
# only the release workflow's secrets hold; without it a pre-release is left unsigned and a release
# fails. Every signature is dated SIGN_TIME, HEAD's commit time, or the signing key's creation if that
# is later, so a second run over the same build writes the same bytes. It needs gpg, gpgv, rpmsign
# and rpmkeys. VERSION is the release's tag.
SIGN_TIME ?= $(shell git log -1 --format=%ct HEAD)
.PHONY: sign-release
sign-release:
	@test -n "$(VERSION)" || { echo "$@: VERSION is not set; it is the tag of the release in $(RELEASE_DIR)" >&2; exit 2; }
	cd tooling/packages && go run ./cmd/mica-pkgsign -time "$(SIGN_TIME)" $(CURDIR)/$(RELEASE_DIR) "$(VERSION)"

# ci is every target of the CI_ lists, and ci.yml's jobs run the same lists through ci-go, ci-repo,
# ci-rust and ci-scripts.
ci: lint format $(filter-out lint-% format-% test-% build-%,$(CI_TARGETS)) test build

ci-go: $(CI_GO)
ci-repo: $(CI_REPO)
ci-rust: $(CI_RUST)
ci-scripts: $(CI_SCRIPTS)
