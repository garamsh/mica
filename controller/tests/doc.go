// Package tests runs mica-controller's webhooks, wired as the binary wires them, the ModelProvider
// reader role's refusals and the install bundle's chart against a real API server and etcd from
// envtest. Those tests are behind the envtest_real build tag, which names what they need: the
// envtest binaries in KUBEBUILDER_ASSETS, which `make test-controller` fetches, and helm. The
// chart's copies of files it cannot read outside itself are checked without the tag, by go test.
// This file lets the package be listed without the tag.
package tests
