// Package tests runs mvm-controller's webhooks, wired as the binary wires them, and the EgressRoute
// reader role's refusals against a real API server and etcd from envtest. The tests are behind the
// envtest_real build tag, which names what they need: the envtest binaries in KUBEBUILDER_ASSETS,
// which `make test-controller` fetches.
// This file lets the package be listed without the tag.
package tests
