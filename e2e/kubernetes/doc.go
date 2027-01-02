// Package kubernetes holds the tests of MICA on one real Kubernetes node: k3s, the package
// mica-node and the chart of this tree, installed by node.sh as docs/operations describes. The tests
// are behind the kubernetes_real build tag, which `make test-kubernetes` sets, and the test of an
// upgrade, which starts from the release before, behind kubernetes_upgrade, which `make
// test-kubernetes-upgrade` sets; this file lets `go list ./...` see the package without a tag.
package kubernetes
