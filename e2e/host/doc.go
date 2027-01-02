// Package host holds the test of an upgrade of MICA on a host outside Kubernetes: the packages of
// the release before, installed and run by systemd as docs/operations/install.md has it, upgraded to
// the tree's under its Machines and taken back, by docs/operations/upgrade.md. It is behind the
// host_upgrade build tag, which `make test-host-upgrade` sets; this file lets `go list ./...` see the
// package without the tag.
package host
