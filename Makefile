.PHONY: lint lint-go lint-rust lint-shell lint-vuln lint-filters lint-imports lint-modules format format-go format-rust format-apply test test-glob test-rust test-scripts test-go channel-binaries test-cgroup build build-go build-bin build-rust build-initrd audit generate generate-check ci release guest-kernel builder-check packages repository

# The one statement of the Go toolchain is the toolchain line of go.work.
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
# test-cloud-hypervisor, test-e2e, test-controller and the QEMU targets. vet, go fix and govulncheck
# read the files behind them in a pass of their own.
REAL_TAGS := firecracker_real,cloud_hypervisor_real,e2e_real,qemu_real,envtest_real

# Where build puts the static binaries of naru's units.
BIN := $(CURDIR)/bin

# Where the image targets keep their downloads, sources and outputs; git ignores it.
BUILD := $(CURDIR)/build
IMAGE := $(BUILD)/image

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
RUST_WORKSPACES := guest-agent converter lib/initrd
RUST_BINARIES := guest-agent:guest-agent converter:converter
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

# lint is go mod tidy -diff over every module (it fails, and changes nothing, when go.mod or go.sum
# is not tidy); go vet and go fix -diff over every module, the second pass with REAL_TAGS; buf lint
# where a module or workspace has a buf.yaml; clippy over every Rust workspace; shellcheck over the
# scripts of image/ and packaging/ (it must be installed; the GitHub-hosted runner has it); and
# govulncheck over every module, with REAL_TAGS. No golangci-lint is configured: the repository holds no //nolint
# directive.
lint: lint-go lint-rust lint-shell lint-vuln lint-filters

# The five parts of lint, each a name of its own so that a pipeline runs only the parts a change
# needs: lint-go and lint-vuln over the modules MODULES names (every module of go.work by default),
# lint-rust over the workspaces RUST_WORKSPACES names, lint-shell over the scripts, lint-filters over the CI path filters.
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
PUBLISHED_MODULES := lib/runtimeapi
lint-modules:
	cd tooling/importcheck && go run ./cmd/modcheck -root $(CURDIR) $(addprefix -published ,$(PUBLISHED_MODULES))

format: format-go format-rust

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

# The Go tests need neither root nor a VM. Those that need a delegated cgroup are skipped here and
# run by test-cgroup; those that need PID 1 run in the QEMU tests of the image; those that need KVM
# run in test-firecracker, test-cloud-hypervisor and test-e2e. The timeout is above go test's 10
# minutes because tooling/disk builds four disks and sgdisk ends each with sync(2), which waits for
# every dirty page of the machine: on a machine others write to, one build took 40 minutes. One go
# test run takes every module's packages, so its package pool is shared: a module's slowest package
# does not wait for the previous module's.
# test is its parts in order, each a name of its own so that a pipeline runs only the parts a change
# needs: test-glob and test-scripts over the repository, test-rust over the workspaces
# RUST_WORKSPACES names, channel-binaries and test-go over the modules MODULES names. test-rust
# reads erofs-utils and test-go, for mvmctl, reads it too, so a run of either names erofs-utils
# before it; channel-binaries is for the daemon's tests.
test: erofs-utils test-glob test-rust test-scripts channel-binaries test-go

test-glob:
	@cmp $(GLOB_CASES)
	@echo "$@: the glob cases of the Guest Agent and of the in-memory Guest are one file of $$(grep -vc '^#' $(firstword $(GLOB_CASES))) case(s)"

test-rust:
	$(call each_rust, $(count_members); $(CARGO) test --workspace --locked)

test-scripts:
	packaging/release-index-test.sh
	packaging/purge-cache-test.sh
	packaging/repository-inputs-test.sh
	packaging/talos/build-test.sh
	packaging/bundle/bundle-test.sh
	packaging/bundle/talos-image-test.sh
	plugins/engines/install-test.sh
	plugins/display/install-test.sh
	plugins/git-trailer/install-test.sh
	plugins/node/install-test.sh
	plugins/python/install-test.sh
	plugins/go/install-test.sh
	plugins/rust/install-test.sh
	plugins/docker/install-test.sh
	plugins/release-test.sh

channel-binaries:
	cd guest-agent && $(CARGO) build --locked -p guest-agent --bin guest-agent-channel
	cd converter && $(CARGO) build --locked -p converter --bin converter-channel

test-go:
	$(call each_module, $(count_packages))
	go test -race -count=1 -timeout $(TEST_TIMEOUT) $(addsuffix /...,$(MODULES))

# test-cgroup runs the tests that use real cgroups, in a cgroup the user
# delegates to itself with systemd-run --user. They are not part of ci: a
# runner without a user systemd would fail them. It fails, and never skips,
# when the test did not run.
test-cgroup:
	@set -e; \
	bin=$$(mktemp -d); trap 'rm -rf "$$bin"' EXIT; \
	(cd lib/init && go test -c -o "$$bin/linux.test" ./linux); \
	log=$$(mktemp); trap 'rm -rf "$$bin" "$$log"' EXIT; \
	if ! systemd-run --user --scope --quiet -p Delegate=yes sh -c \
	  'NARU_TEST_CGROUP_ROOT=/sys/fs/cgroup$$(cut -d: -f3 /proc/self/cgroup) exec "$$0" -test.v -test.run "^TestCgroups_" -test.count=1' \
	  "$$bin/linux.test" >"$$log" 2>&1; then cat "$$log"; exit 1; fi; \
	cat "$$log"; \
	n=$$(grep -c '^--- PASS: TestCgroups_' "$$log" || true); \
	echo "$@: $$n test(s) passed, selected by -test.run '^TestCgroups_' in a delegated cgroup"; \
	if [ "$$n" -eq 0 ]; then echo "$@: no test ran" >&2; exit 1; fi

# test-display installs the display plugin's Feature for real in a container of a Debian base, with
# its packages from the network, starts its services and reads the VNC server's version over
# websockify (plugins/display/display-test.sh). It needs docker and the network, so it is not part
# of ci.
.PHONY: test-display
test-display:
	plugins/display/display-test.sh

# test-plugins installs the Features of the default plugins node, python, go, rust, docker and git-trailer for
# real in containers of debian:bookworm and ubuntu:24.04, with their downloads from the network,
# checks that each wrote nothing a plugin build refuses and runs what it installed as a user
# (plugins/real-install-test.sh). It needs docker and the network, so it is not part of ci.
.PHONY: test-plugins
test-plugins:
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

# guest_kernel_env names the kernel and its digest to a test as MVMD_KERNEL and MVMD_KERNEL_SHA256.
guest_kernel_env = export MVMD_KERNEL=$(GUEST_VMLINUX) MVMD_KERNEL_SHA256=$$(sha256sum $(GUEST_VMLINUX) | cut -d' ' -f1)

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
	export MVMD_INITRD=$(CURDIR)/guest-agent/target/initrd.cpio; \
	export MVMD_INITRD_SHA256=$$(sha256sum $(CURDIR)/guest-agent/target/initrd.cpio | cut -d' ' -f1); \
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
	export MVMD_INITRD=$(CURDIR)/guest-agent/target/initrd.cpio; \
	export MVMD_INITRD_SHA256=$$(sha256sum $(CURDIR)/guest-agent/target/initrd.cpio | cut -d' ' -f1); \
	log=$$(mktemp); trap 'rm -f "$$log"' EXIT; \
	if ! (cd daemon && go test -tags cloud_hypervisor_real -count=1 -v -run '^TestReal_' ./internal/cloudhypervisor/) >"$$log" 2>&1; then cat "$$log"; exit 1; fi; \
	cat "$$log"; \
	n=$$(grep -c '^--- PASS: TestReal_' "$$log" || true); \
	echo "$@: $$n test(s) passed, selected by -run '^TestReal_' under the cloud_hypervisor_real tag"; \
	if [ "$$n" -eq 0 ]; then echo "$@: no test ran" >&2; exit 1; fi

# test-controller runs mvm-controller's webhooks, wired as the binary wires them, the
# EgressRoute reader role's refusals, and the install bundle's chart (deploy/helm/mvmd: helm lint,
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

# test-e2e runs the end-to-end tests of e2e/: the built mvmd and mvmd-supervisor on the pinned
# kernel and on the Driver E2E_DRIVER selects (firecracker, the default, or cloud-hypervisor) over
# its pinned VMM binary, with the Guest Agent's and the converter's initrds, against a registry the
# tests serve themselves. The tests pull images through the runtime API, read what the converter
# microVM made, and check the pre-boot check of the cache. One runs a Pod through the pinned
# containerd's CRI plugin and crictl (tooling/containerd/fetch.sh), the built shim and the built
# mvm-node onto that mvmd, as on a cluster node. They run as root, and under passwordless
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
.PHONY: converter-initrd test-e2e
converter-initrd: erofs-utils
	$(call initrd_twice,converter,"$$workspace/target/erofs-utils/mkfs.erofs")

test-e2e: guest-initrd converter-initrd $(GUEST_VMLINUX)
	@set -e; \
	mkdir -p e2e/target; \
	(cd daemon && CGO_ENABLED=0 go build -o $(CURDIR)/e2e/target/mvmd ./cmd/mvmd && CGO_ENABLED=0 go build -o $(CURDIR)/e2e/target/mvmd-supervisor ./cmd/mvmd-supervisor); \
	(cd shim && CGO_ENABLED=0 go build -o $(CURDIR)/e2e/target/containerd-shim-mvmd-v2 ./cmd/containerd-shim-mvmd-v2); \
	(cd host && CGO_ENABLED=0 go build -o $(CURDIR)/e2e/target/mvm-node ./cmd/mvm-node); \
	tooling/containerd/fetch.sh tooling/containerd/target; \
	set -a; . tooling/containerd/target/inputs.env; set +a; \
	export MVMD_E2E_SHIM=$(CURDIR)/e2e/target/containerd-shim-mvmd-v2; \
	export MVMD_E2E_MVM_NODE=$(CURDIR)/e2e/target/mvm-node; \
	case "$(E2E_DRIVER)" in firecracker|cloud-hypervisor) ;; *) echo "$@: E2E_DRIVER is \"$(E2E_DRIVER)\", not firecracker or cloud-hypervisor" >&2; exit 1;; esac; \
	tooling/firecracker/fetch.sh tooling/firecracker/target; \
	set -a; . tooling/firecracker/target/inputs.env; set +a; \
	$(guest_kernel_env); \
	if [ "$(E2E_DRIVER)" = cloud-hypervisor ]; then \
		tooling/cloud-hypervisor/fetch.sh tooling/cloud-hypervisor/target; \
		set -a; . tooling/cloud-hypervisor/target/inputs.env; set +a; \
	fi; \
	export MVMD_E2E_DRIVER=$(E2E_DRIVER); \
	export MVMD_INITRD=$(CURDIR)/guest-agent/target/initrd.cpio; \
	export MVMD_INITRD_SHA256=$$(sha256sum $(CURDIR)/guest-agent/target/initrd.cpio | cut -d' ' -f1); \
	export MVMD_E2E_CONVERTER_INITRD=$(CURDIR)/converter/target/initrd.cpio; \
	export MVMD_E2E_CONVERTER_INITRD_SHA256=$$(sha256sum $(CURDIR)/converter/target/initrd.cpio | cut -d' ' -f1); \
	export MVMD_E2E_MVMD=$(CURDIR)/e2e/target/mvmd; \
	export MVMD_E2E_SUPERVISOR=$(CURDIR)/e2e/target/mvmd-supervisor; \
	export FSCK_EROFS=$(CURDIR)/$(EROFS_UTILS)/fsck.erofs; \
	log=$$(mktemp); trap 'rm -f "$$log"' EXIT; \
	if ! (cd e2e && go test -tags e2e_real -count=1 -v -timeout $(E2E_TIMEOUT) -run '^TestE2E_' ./...) >"$$log" 2>&1; then cat "$$log"; exit 1; fi; \
	cat "$$log"; \
	n=$$(grep -c '^--- PASS: TestE2E_' "$$log" || true); \
	echo "$@: $$n test(s) passed under $(E2E_DRIVER), selected by -run '^TestE2E_' under the e2e_real tag"; \
	if [ "$$n" -eq 0 ]; then echo "$@: no test ran" >&2; exit 1; fi

# build builds every module on its own, outside the workspace, so a module that builds only with
# go.work's help fails here. Its output goes to /dev/null: a module of one main package would
# otherwise leave the binary in its folder. naru-init (both) is static: each is carried by an
# initramfs with no libc. mvmctl is static too: an operator runs it on any Linux amd64
# host.
# build is its parts in order: build-go over the modules MODULES names, build-bin over the three
# binaries of host, node and mvmctl, build-rust over the workspaces RUST_WORKSPACES names, and
# build-initrd, which builds each initrd twice and compares.
build: build-go build-bin build-rust build-initrd

build-go:
	$(call each_module, $(count_packages); (cd "$$dir" && GOWORK=off go build -o /dev/null ./...))

build-bin:
	CGO_ENABLED=0 go build -trimpath -o $(BIN)/host/naru-init ./host/cmd/naru-init
	CGO_ENABLED=0 go build -trimpath -o $(BIN)/node/naru-init ./node/cmd/naru-init
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -o $(BIN)/mvmctl ./mvmctl/cmd/mvmctl
	@for b in host/naru-init node/naru-init mvmctl; do \
	  echo "$@: $(BIN)/$$b: $$(file -b $(BIN)/$$b | cut -d, -f1-4)"; \
	done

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

# builder-check builds the builder image from image/builder/Dockerfile and fails unless its config
# digest is the one of image/builder/builder.env, which image/pkgs/build.sh checks again for the
# stage 0 of every package. The pull request that changes the Dockerfile carries the new digest, so
# CI runs this on every pull request. A machine that holds the image does not rebuild it, so run
# `docker rmi naru-builder:<digest>` first to check from scratch.
builder-check:
	image/builder/run.sh true

# guest-kernel builds the guest kernel the mvm-guest package carries, the image's kernel-guest-naru
# package (naru ADR 0075), in BuildKit with image/pkgs/build.sh, which needs the Docker daemon, and
# unpacks it into $(GUEST_KERNEL)/kernel-guest-naru: vmlinux, and kernel.config, its .config.
guest-kernel:
	image/pkgs/build.sh $(GUEST_KERNEL)/pkgs guest-kernel
	cd tooling/disk && $(GOBUILD) -o $(GUEST_KERNEL)/naru-pkg ./cmd/naru-pkg
	rm -rf $(GUEST_KERNEL)/kernel-guest-naru
	$(GUEST_KERNEL)/naru-pkg unpack $(GUEST_KERNEL) $(GUEST_KERNEL)/pkgs/kernel-guest-naru.tar
	ls -l $(GUEST_KERNEL)/kernel-guest-naru

# RELEASES_URL is where the release store serves a release's files, without the version, which the
# guest package's SOURCES names. The release workflow sets it from its settings (ADR 0095); a build
# by hand takes the address of the project's store.
RELEASES_URL ?= https://dl.garam.sh/mvmd

# packages builds the .deb, the .rpm and the Arch package (.pkg.tar.zst) of each package of
# packaging/nfpm (ADR 0080, ADR 0086) into $(PACKAGES_DIR) for VERSION, a tag such as v0.1.0, and
# checks them with mvm-pkgcheck: each package's files, modes and owners, its dependencies, licence
# and maintainer scripts in every format, and systemd-analyze verify over the units. The programs are built as release builds; the guest files are the two initrds and
# guest-kernel's kernel; the VMMs are the Firecracker and Cloud Hypervisor binaries and licence
# notices that tooling/firecracker/fetch.sh and tooling/cloud-hypervisor/fetch.sh download into
# $(VMM_FETCH), which is kept between runs, and verify against their pins (ADR 0090). It also builds containerd-shim-mvmd-v2, which the package mvmd-node carries with the
# containerd drop-in and the k3s template of its two runtime handlers (ADR 0120 item 4), and, with
# packaging/talos/build.sh, the Talos system extension that carries it and the same handlers into
# $(TALOS_EXTENSION_DIR), an OCI image layout tar (ADR 0154). The packages are amd64 only.
PACKAGES_DIR := $(BUILD)/packages
TALOS_EXTENSION_DIR := $(BUILD)/talos-extension
PACKAGE_INPUTS := $(BUILD)/package-inputs
VMM_FETCH := $(BUILD)/vmm
PACKAGE_PROGRAMS := daemon:mvmd daemon:mvmd-supervisor mvmctl:mvmctl shim:containerd-shim-mvmd-v2
# RELEASE_STAMP stamps VERSION into a program as the release it was built for, which the shim, the
# node agent and mvm-controller check their release window by (ADR 0188); a program that does not
# link lib/release is not changed by it.
RELEASE_STAMP = -ldflags='-X github.com/garamsh/mvmd/lib/release.version=$(VERSION)'
packages: guest-initrd converter-initrd guest-kernel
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
	mkdir -p $(PACKAGE_INPUTS)/vmm/firecracker $(PACKAGE_INPUTS)/vmm/cloud_hypervisor; \
	. $(VMM_FETCH)/firecracker/inputs.env; . $(VMM_FETCH)/cloud-hypervisor/inputs.env; \
	cp "$$MVMD_FIRECRACKER" $(VMM_FETCH)/firecracker/firecracker-notices/* $(PACKAGE_INPUTS)/vmm/firecracker/; \
	echo "$$MVMD_FIRECRACKER_VERSION" >$(PACKAGE_INPUTS)/vmm/firecracker/version; \
	cp "$$MVMD_CLOUD_HYPERVISOR" $(VMM_FETCH)/cloud-hypervisor/cloud-hypervisor-notices/* $(PACKAGE_INPUTS)/vmm/cloud_hypervisor/; \
	echo "$$MVMD_CLOUD_HYPERVISOR_VERSION" >$(PACKAGE_INPUTS)/vmm/cloud_hypervisor/version; \
	RELEASES_URL="$(RELEASES_URL)" packaging/build.sh "$(VERSION)" $(PACKAGE_INPUTS) $(PACKAGES_DIR); \
	packaging/talos/build.sh "$(VERSION)" $(RELEASE_ARCH) $(PACKAGE_INPUTS)/bin/containerd-shim-mvmd-v2 $(TALOS_EXTENSION_DIR); \
	cd tooling/packages && go run ./cmd/mvm-pkgcheck $(PACKAGES_DIR) "$(VERSION)"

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

# bundle builds the files of the install bundle (ADR 0120 item 4, ADR 0178) that a release carries as
# assets, into $(BUNDLE_DIR) for VERSION: the chart as mvmd-chart-<VERSION>.tgz, the same objects
# rendered as mvmd-manifests-<VERSION>.yaml (make manifests), and the Talos system extension of the
# shim, which packaging/talos/build.sh writes as an OCI image layout tar. The chart's version and
# appVersion and the tag of its images are VERSION and nothing else: the chart in the repository
# keeps 0.0.0-dev. The container images are not files; packaging/bundle/images.sh builds them.
BUNDLE_DIR := $(BUILD)/bundle
.PHONY: bundle
bundle: manifests
	@set -e; \
	rm -rf $(BUNDLE_DIR); mkdir -p $(BUNDLE_DIR) $(BUILD)/bundle-inputs; \
	(cd shim && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false $(RELEASE_STAMP) -o $(BUILD)/bundle-inputs/containerd-shim-mvmd-v2 ./cmd/containerd-shim-mvmd-v2); \
	packaging/talos/build.sh "$(VERSION)" $(RELEASE_ARCH) $(BUILD)/bundle-inputs/containerd-shim-mvmd-v2 $(BUNDLE_DIR); \
	cp deploy/manifests/mvmd-$(patsubst v%,%,$(VERSION)).tgz $(BUNDLE_DIR)/mvmd-chart-$(VERSION).tgz; \
	cp deploy/manifests/mvmd-$(VERSION).yaml $(BUNDLE_DIR)/mvmd-manifests-$(VERSION).yaml; \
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
	(cd $(BUNDLE_DIR) && sha256sum -- mvmd-* >SHA256SUMS); \
	packaging/release-index.sh $(BUNDLE_DIR)/none.json "$(VERSION)" "$$(git rev-parse HEAD)" $(BUNDLE_DIR) $$images >$(BUNDLE_DIR)/index.json; \
	jq -c '.releases[0] | {version, prerelease, files: [.files[].name], images}' $(BUNDLE_DIR)/index.json

# release builds the assets of a release into build/release, for the architecture of the machine
# running it: the install bundle's chart, manifests and Talos extension (bundle), mvmd and mvmd-supervisor, the Guest Agent's and the converter's initrds, which the two initrd targets build twice and compare, the .deb, .rpm and .pkg.tar.zst files of packages (ADR
# 0086, ADR 0090), and what the GPLv2 asks of the guest kernel the mvm-guest package carries (ADR 0080): the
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
	for bin in mvmd mvmd-supervisor; do \
	  (cd daemon && CGO_ENABLED=0 GOOS=linux GOARCH=$(RELEASE_ARCH) go build -trimpath -buildvcs=false -o $(CURDIR)/$(RELEASE_DIR)/$$bin-$(VERSION)-linux-$(RELEASE_ARCH) ./cmd/$$bin); \
	done; \
	cp guest-agent/target/initrd.cpio $(RELEASE_DIR)/guest-agent-initrd-$(VERSION)-linux-$(RELEASE_ARCH).cpio; \
	cp converter/target/initrd.cpio $(RELEASE_DIR)/converter-initrd-$(VERSION)-linux-$(RELEASE_ARCH).cpio; \
	cp $(PACKAGES_DIR)/*.deb $(PACKAGES_DIR)/*.rpm $(PACKAGES_DIR)/*.pkg.tar.zst $(RELEASE_DIR)/; \
	. image/pkgs/kernel/pin.env; \
	image/pkgs/fetch.sh "$$KERNEL_URL" "$$KERNEL_SHA256" $(RELEASE_DIR)/linux-$$KERNEL_VERSION.tar.xz; \
	cp $(GUEST_KERNEL)/kernel-guest-naru/kernel.config $(RELEASE_DIR)/mvm-guest-kernel-$(VERSION)-linux-$(RELEASE_ARCH).config; \
	git archive --format=tar --prefix=mvm-guest-kernel-build-$(VERSION)/ -o $(RELEASE_DIR)/mvm-guest-kernel-build-$(VERSION).tar HEAD $(GUEST_KERNEL_SCRIPTS); \
	(cd $(RELEASE_DIR) && sha256sum -- * >../SHA256SUMS && mv ../SHA256SUMS SHA256SUMS); \
	n=$$(wc -l <$(RELEASE_DIR)/SHA256SUMS); \
	echo "$@: $$n asset(s) for $(VERSION) linux/$(RELEASE_ARCH), selected by listing $(RELEASE_DIR) after the build"; \
	if [ "$$n" -ne 28 ]; then echo "$@: expected 28 assets: 2 programs, 2 initrds, 18 package files, the guest kernel's source, .config and build scripts, and the install bundle's chart, manifests and Talos extension" >&2; exit 1; fi; \
	cat $(RELEASE_DIR)/SHA256SUMS

# manifests packages the install bundle's chart, deploy/helm/mvmd, at the release's version as
# deploy/manifests/mvmd-<version>.tgz and renders that package as plain manifests (ADR 0120 item 4)
# into deploy/manifests/mvmd-$(VERSION).yaml, both of which the repository ignores: the chart's
# images at the release's version, the release's namespace mvmd-system made in it, agent-sandbox's
# CRDs included, and the webhook's serving pair issued by cert-manager, so no private key is in the
# file. VERSION is the release's tag; it needs helm.
.PHONY: manifests
manifests:
	@set -e; \
	if ! printf '%s' "$(VERSION)" | grep -Eq '^v[0-9A-Za-z][0-9A-Za-z.+-]*$$'; then \
	  echo "$@: VERSION is \"$(VERSION)\", not a tag name starting with v" >&2; exit 1; fi; \
	v=$$(printf '%s' "$(VERSION)" | sed 's/^v//'); out=deploy/manifests/mvmd-$(VERSION).yaml; \
	helm package deploy/helm/mvmd --version "$$v" --app-version "$(VERSION)" --destination deploy/manifests >/dev/null; \
	helm template mvmd "deploy/manifests/mvmd-$$v.tgz" --namespace mvmd-system --include-crds \
	  --set createNamespace=true --set controller.webhook.certManager.enabled=true >"$$out"; \
	if grep -q 'tls.key:' "$$out"; then echo "$@: $$out holds a private key" >&2; rm -f "$$out"; exit 1; fi; \
	echo "$@: deploy/manifests/mvmd-$$v.tgz and $$out, $$(grep -c '^kind:' "$$out") object(s)"

# sign-release signs the package files and SHA256SUMS of $(RELEASE_DIR), as make release wrote them,
# with mvm-pkgsign (ADR 0106): a header signature in each .rpm (rpmsign), a detached <file>.sig beside
# each Arch package, the public key as mvmd.asc, and SHA256SUMS written again over them all and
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
	cd tooling/packages && go run ./cmd/mvm-pkgsign -time "$(SIGN_TIME)" $(CURDIR)/$(RELEASE_DIR) "$(VERSION)"

# The image targets run in the builder container (docs/architecture/naru/image.md §The builder, naru ADR 0063):
# image, image-upgrade, disk, image-release and image-repro start image/builder/run.sh, which runs the
# target of the same name with the in-builder- prefix in the container with the repository mounted
# at /naru. Those prefixed targets are the recipes; run them by hand only inside the builder.
# in_builder runs one of them with the variables the recipes read. A path given in a variable must
# be inside the repository, and the container sees it under /naru.
.PHONY: image image-upgrade disk image-release image-repro source-archive nodes judge-serial test-qemu test-count test-release-upgrade in-builder-image in-builder-image-upgrade in-builder-disk in-builder-image-release
BUILDER := image/builder/run.sh
container_path = $(if $(1),$(if $(filter $(CURDIR)/%,$(abspath $(1))),/naru/$(patsubst $(CURDIR)/%,%,$(abspath $(1))),$(error $(1) is outside the repository, which is all the builder container sees)))
in_builder = $(BUILDER) make $(1) IMAGE_VERSION='$(IMAGE_VERSION)' TEST_ROOT='$(call container_path,$(TEST_ROOT))' PREV_MANIFEST='$(call container_path,$(PREV_MANIFEST))' RECREATE='$(RECREATE)' $(2)

# The packages of image/pkgs are the build (naru ADR 0075): every program, kernel and archive of the image
# is one package, built from pinned sources in BuildKit by image/pkgs/build.sh, which needs the Docker
# daemon and so runs on the host before the builder container starts. in-builder-image lays them out
# into $(IMAGE) (image/pkgs/layout.sh): bzImage (the kernel with the initramfs inside it, naru ADR 0020;
# bzImage.bare is the kernel before that), initramfs.cpio.gz, node-initrd.cpio.gz, boot-sets.json,
# inputs.env (the Firecracker pin the tests read), guest/ (guest.json and what it names, which the
# initramfs carries of the guests) and extensions/ (the naru-orch system extension, naru ADR 0055).
GUEST := $(IMAGE)/guest
# TEST_ROOT, empty for the release, is the PEM file of a throwaway root appended to the bundle: the
# test image's, which test-qemu builds and no release carries.
TEST_ROOT ?=
# PKGS holds the packages as OCI tars, which image/pkgs/build.sh writes, and PKGROOT what naru-pkg
# unpacks from them.
PKGS := $(BUILD)/pkgs
# GOBUILD builds one static program of this repository with the builder's Go: nothing but the flags and
# the sources enters the bytes.
GOBUILD := CGO_ENABLED=0 GOFLAGS=-mod=readonly go build -trimpath -buildvcs=false -ldflags='-s -w'
PKGROOT := $(BUILD)/pkgroot
# PKGS_GROUPS names the groups of image/pkgs/docker-bake.hcl that build.sh builds: default is what
# make image needs and upgrade adds the kernels of make image-upgrade.
PKGS_GROUPS := default
image-upgrade: PKGS_GROUPS := default upgrade
# IMAGE_VERSION is the version naru-init reports on the Node API and the image's release assets
# carry: `git describe --tags --always`, or IMAGE_VERSION=. It is not VERSION, which `make release` takes
# and which has no default.
IMAGE_VERSION ?= $(shell git describe --tags --always)
export MVM_VERSION := $(IMAGE_VERSION)
# image/pkgs reads the version under its older name until image/ goes.
export NARU_VERSION := $(IMAGE_VERSION)
# source-archive writes the git archive of HEAD that the release's sources tar carries (naru ADR 0076). It runs on the
# host: a worktree's .git is outside the builder container's view of the repository.
SOURCE_ARCHIVE := $(CURDIR)/build/source.tar
source-archive:
	mkdir -p $(dir $(SOURCE_ARCHIVE))
	git archive --format=tar -o $(SOURCE_ARCHIVE) HEAD

image-release: source-archive
image image-upgrade disk image-release:
	NARU_TEST_ROOT='$(if $(TEST_ROOT),$(abspath $(TEST_ROOT)))' image/pkgs/build.sh $(PKGS) $(PKGS_GROUPS)
	$(call in_builder,in-builder-$@)

in-builder-image:
	cd tooling/disk && $(GOBUILD) -o $(abspath $(BUILD))/naru-pkg ./cmd/naru-pkg
	image/pkgs/layout.sh $(BUILD)/naru-pkg $(PKGS) $(PKGROOT) $(IMAGE)

# in-builder-image-upgrade lays out the two kernels the upgrade tests (naru ADR 0025) put on a running Node,
# which the upgrade group of image/pkgs builds from the programs and the kernel of the image:
# next/bzImage is the same tree with the version $(IMAGE_VERSION)-next stamped in, refuse/bzImage a
# naru-init that cannot find its data disk (the linker flag is REFUSE_LDFLAGS of the bake file), so a
# trial boot of it refuses, with a seed or without, and rolls back by itself, and guest/bzImage the
# tree with the version $(IMAGE_VERSION)-guest on a guest initrd of another digest, with its guest.json
# beside it, which the test of a changed guest manifest compares with the image's (naru ADR 0106). next/extensions/ is the
# naru-orch extension built for that version, which a bundle of it carries (naru ADR 0084); so does
# refuse/extensions/.
UPGRADE := $(BUILD)/upgrade
in-builder-image-upgrade: in-builder-image
	@set -e; \
	for v in next refuse guest; do \
	  rm -rf $(UPGRADE)/$$v; mkdir -p $(UPGRADE)/$$v; \
	  $(BUILD)/naru-pkg unpack $(PKGROOT) $(PKGS)/bzImage-$$v.tar; \
	  cp $(PKGROOT)/bzImage-$$v/bzImage $(UPGRADE)/$$v/; \
	  $(BUILD)/naru-pkg unpack $(PKGROOT) $(PKGS)/extension-$$v.tar; \
	  cp -r $(PKGROOT)/extension-$$v/extensions $(UPGRADE)/$$v/extensions; \
	done; \
	$(BUILD)/naru-pkg unpack $(PKGROOT) $(PKGS)/initramfs-host-guest.tar; \
	cp $(PKGROOT)/initramfs-host-guest/guest/guest.json $(UPGRADE)/guest/guest.json

# in-builder-disk builds the UEFI disk image from image's outputs: naru.img, a raw GPT
# disk whose ESP holds the kernel as \EFI\BOOT\BOOTX64.EFI and has room for a second one, and
# naru.qcow2, the same disk for Proxmox's import_from. It needs mkfs.fat,
# sgdisk and qemu-img, and neither root nor mtools.
in-builder-disk: in-builder-image
	image/host/disk/build.sh $(BUILD)/disk $(IMAGE)

# image-repro shows that the release assets do not depend on the machine. Without REFERENCE it runs
# `make image-release` twice, in two builder containers with empty build directories, and fails unless the
# SHA256SUMS of both agree (image/repro.sh names the assets that are not reproducible, and why).
# With REFERENCE=<the SHA256SUMS of a release another machine built from this commit> and the
# IMAGE_VERSION of that release, it builds once and compares with that file: `gh release download <tag>
# --pattern SHA256SUMS` fetches the release workflow's.
REFERENCE ?=
image-repro:
	@set -e; \
	$(MAKE) source-archive; \
	if [ -n "$(REFERENCE)" ]; then \
	  $(MAKE) image-release; \
	  image/repro.sh "$(REFERENCE)" $(IMAGE_RELEASE)/SHA256SUMS; \
	else \
	  for i in 1 2; do \
	    rm -rf $(BUILD)/repro/$$i; \
	    NARU_PKGS_NO_CACHE=1 image/pkgs/build.sh $(BUILD)/repro/$$i/pkgs; \
	    $(call in_builder,in-builder-image-release,BUILD=/naru/build/repro/$$i); \
	  done; \
	  image/repro.sh $(BUILD)/repro/1/image-release/SHA256SUMS $(BUILD)/repro/2/image-release/SHA256SUMS $(BUILD)/repro/1/pkgs $(BUILD)/repro/2/pkgs; \
	fi

# nodes boots N (default 2) Nodes of the image under QEMU on one network, as
# the user, and keeps them up until interrupted. Their disks and consoles are
# under $(BUILD)/nodes.
N ?= 2
nodes: disk
	rm -rf $(BUILD)/nodes
	cd tooling/qemu && go run ./cmd/naru-nodes -n $(N) -root $(CURDIR) -image $(IMAGE) -guest $(GUEST) -dir $(BUILD)/nodes

# judge-serial reads the serial logs of two Nodes, node-1 first, and exits 0 only when they show
# what the QEMU tests assert (tooling/qemu/internal/judge). The logs are raw captures: Proxmox's
# termproxy or `qm terminal`, or the console.log of a `make nodes` run started with -probe. With
# JUDGE_RELEASE=1 they are the logs of Nodes started from the release's naru-node-<n>.test.yaml,
# which run mvmd and the registry in place of the stand-ins and the probe. JUDGE_NODE_API=listening|off also requires init's Node API
# line on both Nodes, that it serves the API or that it says the API is off (the release's test
# user-data has no spec.api, so off); left out, the line is not judged.
judge-serial:
	@test -n "$(NODE1)" -a -n "$(NODE2)" || { echo "judge-serial: usage: make judge-serial NODE1=<log> NODE2=<log>" >&2; exit 2; }
	cd tooling/qemu && go run ./cmd/naru-judge $(if $(JUDGE_RELEASE),-release) $(if $(JUDGE_NODE_API),-node-api $(JUDGE_NODE_API)) -node1 "$(abspath $(NODE1))" -node2 "$(abspath $(NODE2))"

# in-builder-image-release writes the assets of a deployment into $(IMAGE_RELEASE): naru-host-<version>.qcow2 (the boot disk),
# naru-host-upgrade-<version>.tar (the upgrade bundle: the kernel and a manifest of its digest),
# naru-node-kernel-<version>, naru-node-initramfs-<version> and naru-node-<version>.json (the Node boot
# set a host takes with `mvmctl host boot-set add`, naru ADR 0046), naru-data-<version>.qcow2 (the one data
# disk both Nodes attach), naru-guest-<version>.json,
# naru-inputs-<version>.json (the inputs tree of the data disk, which the release-upgrade tests read),
# naructl-<version>-linux-amd64 (the operator's tool, which also writes the test user-data below),
# naru-node-1.test.yaml and naru-node-2.test.yaml (example user-data for Proxmox, which carry no key)
# and SHA256SUMS. $(BUILD)/release-figures.env,
# outside $(IMAGE_RELEASE) because every file there is an asset, holds the ESP size and the largest in-place
# upgrade kernel, which the release workflow puts in the notes. IMAGE_VERSION is defined above image.
# PREV_MANIFEST is the path of the manifest.json of the previous release's upgrade bundle: the
# release is refused when its kernel would not fit the trial slot of a Node installed from that
# release's image (naru ADR 0037), unless RECREATE=1, which says the release's notes tell those Nodes to
# be recreated. Without PREV_MANIFEST nothing is checked, and the command says so.
IMAGE_RELEASE := $(BUILD)/image-release
PREV_MANIFEST ?=
RECREATE ?=
in-builder-image-release: in-builder-disk
	rm -rf $(IMAGE_RELEASE)
	mkdir -p $(BUILD)/mvmctl
	rm -rf $(PKGROOT)/naru
	$(BUILD)/naru-pkg unpack $(PKGROOT) $(PKGS)/naru.tar
	cd mvmctl && $(GOBUILD) -o $(abspath $(BUILD))/mvmctl/mvmctl ./cmd/mvmctl
	cd tooling/qemu && go run ./cmd/mvm-release -root $(CURDIR) -image $(IMAGE) -disk $(IMAGE) -guest $(GUEST) -mvmctl $(BUILD)/mvmctl/mvmctl -out $(IMAGE_RELEASE) -version $(IMAGE_VERSION) -notes-figures $(BUILD)/release-figures.env -epoch $$(. $(CURDIR)/image/build.env && echo $$SOURCE_DATE_EPOCH) -binaries $(PKGROOT)/naru/usr/bin -archives $(IMAGE)/initramfs.cpio.gz,$(IMAGE)/node-initrd.cpio.gz -source-archive $(SOURCE_ARCHIVE) $(if $(PREV_MANIFEST),-prev-manifest $(abspath $(PREV_MANIFEST))) $(if $(RECREATE),-requires-recreation)

# test-qemu boots Nodes of the image under QEMU, as the user, and reads their consoles. It needs
# /dev/kvm with nested virtualization and the host's mkfs.ext4 (for the data disk), and fails,
# never skips, when no test ran. It runs on a test image: the release's image with a throwaway
# root appended to the bundle (TEST_ROOT, naru ADR 0026), made here and read by the test that has a
# Node trust a root through the bundle. `make image` and `make image-release` build the image with no
# such root.
TESTROOT := $(BUILD)/testroot
test-qemu:
	@set -e; \
	(cd tooling/qemu && go run ./cmd/naru-testroot -out $(TESTROOT)); \
	$(MAKE) --no-print-directory disk image-upgrade TEST_ROOT=$(TESTROOT)/ca.pem; \
	log=$$(mktemp); trap 'rm -f "$$log"' EXIT; \
	if ! (cd tooling/qemu && MVM_ROOT=$(CURDIR) MVM_IMAGE_DIR=$(IMAGE) MVM_GUEST_DIR=$(GUEST) MVM_UPGRADE_DIR=$(UPGRADE) MVM_TESTROOT=$(TESTROOT) go test -tags qemu_real -count=1 -v -timeout 60m -run '^TestNode_' ./tests) >"$$log" 2>&1; then cat "$$log"; exit 1; fi; \
	cat "$$log"; \
	$(MAKE) --no-print-directory test-count TARGET=$@ LOG="$$log" PATTERN='TestNode_'

# test-count judges the log of a `go test -v` run of the QEMU tests, for the targets above and
# below: it prints how many tests matching PATTERN passed and how many skipped, and fails when none
# passed or when a test skipped that SKIP_ALLOW (test names, space-separated) does not name. Nothing
# is allowed to skip now. Usage: make test-count TARGET=<name> LOG=<file> PATTERN=<test name prefix>
SKIP_ALLOW :=
test-count:
	@test -n "$(TARGET)" -a -n "$(LOG)" -a -n "$(PATTERN)" || { echo "usage: make $@ TARGET=<name> LOG=<go test -v log> PATTERN=<test name prefix, as -run takes it without ^>" >&2; exit 2; }
	@set -e; \
	pass=$$(grep -Ec '^--- PASS: $(PATTERN)' "$(LOG)" || true); \
	skipped=$$(grep -E '^ *--- SKIP: $(PATTERN)' "$(LOG)" | sed -E 's/^ *--- SKIP: ([^ ]+).*/\1/' || true); \
	skip=0; bad=""; \
	for s in $$skipped; do \
	  skip=$$((skip+1)); \
	  case " $(SKIP_ALLOW) " in *" $$s "*) ;; *) bad="$$bad $$s" ;; esac; \
	done; \
	echo "$(TARGET): $$pass test(s) passed, $$skip skipped, selected by -run '^$(PATTERN)' with -tags qemu_real"; \
	if [ -n "$$bad" ]; then echo "$(TARGET): skipped, and not in SKIP_ALLOW:$$bad" >&2; exit 1; fi; \
	if [ "$$pass" -eq 0 ]; then echo "$(TARGET): no test ran" >&2; exit 1; fi

# test-release-upgrade installs the release in FROM and upgrades the Node in place to the release in
# TO, both directories as `gh release download <tag>` writes them (docs/architecture/naru/image.md). It
# is run before a release is cut, on the previous release and the candidate. It needs what test-qemu
# needs, builds nothing and fails when no test passed or when a test skipped but the control-host
# one, which skips for a FROM that predates naru ADR 0084 (fixture.FirstCarriedExtensions).
test-release-upgrade:
	@test -n "$(FROM)" -a -n "$(TO)" || { echo "usage: make $@ FROM=<release dir> TO=<release dir>" >&2; exit 2; }
	@set -e; \
	log=$$(mktemp); trap 'rm -f "$$log"' EXIT; \
	if ! (cd tooling/qemu && MVM_FROM_RELEASE_DIR=$(abspath $(FROM)) MVM_TO_RELEASE_DIR=$(abspath $(TO)) go test -tags qemu_real -count=1 -v -timeout 30m -run '^TestRelease_' ./tests) >"$$log" 2>&1; then cat "$$log"; exit 1; fi; \
	cat "$$log"; \
	$(MAKE) --no-print-directory test-count TARGET=$@ LOG="$$log" PATTERN='TestRelease_' SKIP_ALLOW=TestRelease_AControlHostRunningTheExtensionUpgradesWithTheBundleAloneAndMountsTheNewImage

ci: lint lint-imports lint-modules format generate-check test build
