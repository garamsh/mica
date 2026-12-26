// Package workspaceapi holds the Kubernetes resources of MICA's own group, sandbox.garam.sh, that a
// workspace's cluster serves: their Go types and the CustomResourceDefinitions beside them.
package workspaceapi

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// GroupVersion is the group and version of every resource in this package.
var GroupVersion = schema.GroupVersion{Group: "sandbox.garam.sh", Version: "v1alpha1"}

// AddToScheme registers this package's resources in a scheme, as a client of the API server needs.
func AddToScheme(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &TrustPolicy{}, &TrustPolicyList{}, &SandboxSnapshot{}, &SandboxSnapshotList{}, &EgressPolicy{}, &EgressPolicyList{}, &ModelProvider{}, &ModelProviderList{})
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}
