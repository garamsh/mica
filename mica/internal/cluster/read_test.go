package cluster

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

func crd(name, group, rel string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata":   map[string]any{"name": name},
		"spec":       map[string]any{"group": group},
	}}
	if rel != "" {
		u.SetLabels(map[string]string{labelVersion: rel})
	}
	return u
}

func dynamicWith(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{crdResource: "CustomResourceDefinitionList", sandboxResource: "SandboxList", snapshotResource: "SandboxSnapshotList"}, objs...)
}

func TestRead_TakesEachReleaseFromWhereTheChartAndThePartsWriteIt(t *testing.T) {
	micad := map[string]string{labelPartOf: "micad", labelVersion: "v0.2.0"}
	cs := fake.NewClientset(
		&nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "mica-light", Labels: micad, Annotations: map[string]string{"mica.garam.sh/controller-release": "v0.2.1"}}},
		&nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "mica-computer", Labels: micad, Annotations: map[string]string{"mica.garam.sh/controller-release": "v0.2.1"}}},
		&nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "runc"}},
		&appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: "sluice", Namespace: "mica-gateway", Labels: map[string]string{labelPartOf: "micad", labelVersion: "v0.2.0"}}},
		&appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: "mica-node", Namespace: "micad", Labels: map[string]string{labelPartOf: "micad", labelVersion: "v0.2.0"}}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "mica-node-x", Namespace: "micad", Labels: map[string]string{labelName: agentName, labelVersion: "v0.1.3"}}, Spec: corev1.PodSpec{NodeName: "a"}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "mica-node-y", Namespace: "micad", Labels: map[string]string{labelName: agentName}}, Spec: corev1.PodSpec{NodeName: "b"}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Status: corev1.NodeStatus{
			NodeInfo:   corev1.NodeSystemInfo{OSImage: "Ubuntu 24.04"},
			Conditions: []corev1.NodeCondition{{Type: "mica.garam.sh/ReleaseWindow", Status: corev1.ConditionTrue, Reason: "WithinWindow", Message: "node agent v0.1.3, shim v0.1.3, controller v0.2.1"}},
		}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "b"}, Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{OSImage: "Talos (v1.11.0)"}}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "c"}},
	)
	dyn := dynamicWith(crd("trustpolicies.sandbox.garam.sh", "sandbox.garam.sh", "v0.2.0"), crd("egresspolicies.sandbox.garam.sh", "sandbox.garam.sh", ""), crd("sandboxes.agents.x-k8s.io", "agents.x-k8s.io", ""))

	s, err := Read(context.Background(), cs, dyn)
	require.NoError(t, err)
	require.Len(t, s.CRDs, 2, "only MICA's own CRDs")
	assert.Equal(t, Part{Name: "CRD egresspolicies.sandbox.garam.sh", Problem: "it carries no app.kubernetes.io/version label; install a chart that writes it"}, s.CRDs[0])
	assert.Equal(t, Part{Name: "CRD trustpolicies.sandbox.garam.sh", Release: "v0.2.0"}, s.CRDs[1])
	assert.Equal(t, Part{Name: "mica-controller", Release: "v0.2.1"}, s.Controller, "the controller by its RuntimeClasses' annotation, not their label")
	require.NotNil(t, s.Gateway)
	assert.Equal(t, "v0.2.0", s.Gateway.Release)
	require.Len(t, s.Nodes, 2, "a node no node agent runs on is not micad's")
	assert.Equal(t, Node{Name: "a", Agent: Part{Name: "the node agent on a", Release: "v0.1.3"}, Window: &Window{Status: "True", Reason: "WithinWindow", Message: "node agent v0.1.3, shim v0.1.3, controller v0.2.1"}, VMMs: vmmsOf(corev1.Node{}, Part{})}, s.Nodes[0])
	assert.True(t, s.Nodes[1].Talos)
	assert.Empty(t, s.Nodes[1].Agent.Release)
	assert.Nil(t, s.Nodes[1].Window)
}

func TestRead_TheControllerIsNotReadWhileItsRuntimeClassesDisagree(t *testing.T) {
	micad := map[string]string{labelPartOf: "micad"}
	at := func(name, rel string) *nodev1.RuntimeClass {
		return &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: micad, Annotations: map[string]string{"mica.garam.sh/controller-release": rel}}}
	}
	s, err := Read(context.Background(), fake.NewClientset(at("mica-light", "v0.2.0"), at("mica-computer", "v0.2.0")), dynamicWith())
	require.NoError(t, err)
	assert.Equal(t, "v0.2.0", s.Controller.Release, "the control: RuntimeClasses that agree")

	s, err = Read(context.Background(), fake.NewClientset(at("mica-light", "v0.2.0"), at("mica-computer", "v0.1.0")), dynamicWith())
	require.NoError(t, err)
	assert.Empty(t, s.Controller.Release)
	assert.Contains(t, s.Controller.Problem, "different releases")
	assert.Nil(t, s.Gateway, "no gateway DaemonSet, no gateway step")
}
