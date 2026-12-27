package cluster

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/garamsh/mica/lib/release"
)

// saveVMs puts on world's cluster one VM saved in each way on n1, a Sandbox
// asleep in memory and a SandboxSnapshot not taken, which are saved nowhere.
func saveVMs(t *testing.T, cs *fake.Clientset, dyn *dynamicfake.FakeDynamicClient) {
	t.Helper()
	ctx := context.Background()
	sleeping := func(name, reason string) *unstructured.Unstructured {
		sb := sandbox(name, "Running")
		sb.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "sandbox.garam.sh/Sleep", "status": "True", "reason": reason}}}
		return sb
	}
	kept := sandbox("kept", "Suspended")
	kept.SetAnnotations(map[string]string{"sandbox.garam.sh/suspend-snapshot": `{"node":"n1","handler":"mica-light","snapshotId":"s","digest":"sha256:1"}`})
	for _, sb := range []*unstructured.Unstructured{kept, sleeping("disk", "NodeSnapshot"), sleeping("paused", "Paused")} {
		_, err := dyn.Resource(sandboxResource).Namespace("ws").Create(ctx, sb, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	for _, p := range []*corev1.Pod{podOf("disk-pod", "disk", "n1", "mica-computer"), podOf("paused-pod", "paused", "n1", "mica-light")} {
		_, err := cs.CoreV1().Pods("ws").Create(ctx, p, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	for name, ready := range map[string]string{"snap": "True", "untaken": "False"} {
		_, err := dyn.Resource(snapshotResource).Namespace("ws").Create(ctx, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "sandbox.garam.sh/v1alpha1", "kind": "SandboxSnapshot",
			"metadata": map[string]any{"name": name, "namespace": "ws"},
			"spec":     map[string]any{"sandboxName": "a"},
			"status": map[string]any{"node": "n1", "handler": "mica-light", "digest": "sha256:2",
				"conditions": []any{map[string]any{"type": "Ready", "status": ready, "reason": "x", "message": "", "lastTransitionTime": "2026-12-22T00:00:00Z"}}},
		}}, metav1.CreateOptions{})
		require.NoError(t, err)
	}
}

// runAgent runs a node agent of release rel on n1, whose Node names the VMMs
// one of release wrote put there, or none where wrote is empty.
func runAgent(t *testing.T, cs *fake.Clientset, rel, wrote string) {
	t.Helper()
	ctx := context.Background()
	_, err := cs.CoreV1().Pods("mica").Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "mica-node-x", Namespace: "mica", Labels: map[string]string{labelName: agentName, labelVersion: rel}}, Spec: corev1.PodSpec{NodeName: "n1"}}, metav1.CreateOptions{})
	require.NoError(t, err)
	if wrote == "" {
		return
	}
	n, err := cs.CoreV1().Nodes().Get(ctx, "n1", metav1.GetOptions{})
	require.NoError(t, err)
	metav1.SetMetaDataAnnotation(&n.ObjectMeta, "mica.garam.sh/vmms", release.NodeVMMs{Release: wrote, Handlers: map[string]release.VMM{
		"mica-light": {Name: "firecracker", Version: "1.17.0"}, "mica-computer": {Name: "cloud-hypervisor", Version: "54.0"},
	}}.String())
	_, err = cs.CoreV1().Nodes().Update(ctx, n, metav1.UpdateOptions{})
	require.NoError(t, err)
}

const allSaved = "saved there: Sandbox ws/disk (asleep on disk), Sandbox ws/kept (suspended), SandboxSnapshot ws/snap"

func TestUpgradeCheck_WarnsOfTheSavedVMsATargetsVMMDoesNotRestore(t *testing.T) {
	for _, c := range []struct {
		name string
		// wrote is the release of the node agent that wrote the VMMs, of
		// which the one of v0.1.0 runs.
		wrote string
		to    Shipped
		want  []string
	}{
		{"the control: the same VMMs", "v0.1.0", Shipped{Release: "v0.2.0", VMMs: map[string][]string{"firecracker": {"1.17.0"}, "cloud-hypervisor": {"54.0"}}}, nil},
		{"one handler's VMM changes", "v0.1.0", Shipped{Release: "v0.2.0", VMMs: map[string][]string{"firecracker": {"1.17.1"}, "cloud-hypervisor": {"54.0"}}},
			[]string{"node n1: handler mica-light runs firecracker 1.17.0 and v0.2.0 ships 1.17.1: a VM saved before the upgrade is not restored after it, nor is one started before it and suspended after; saved there: Sandbox ws/kept (suspended), SandboxSnapshot ws/snap", vmmAdvice}},
		{"a VMM the target does not name", "v0.1.0", Shipped{Release: "v0.2.0", VMMs: map[string][]string{"firecracker": {"1.17.0"}}},
			[]string{"handler mica-computer runs cloud-hypervisor 54.0, which that release does not name; saved there: Sandbox ws/disk (asleep on disk)", vmmAdvice}},
		{"a node agent too old to write them", "", Shipped{Release: "v0.2.0", VMMs: map[string][]string{"firecracker": {"1.17.0"}, "cloud-hypervisor": {"54.0"}}},
			[]string{"node n1: cannot tell whether a saved VM is restored after the upgrade to v0.2.0: its node agent is too old", vmmAdvice}},
		{"written by a node agent gone back from", "v0.2.0", Shipped{Release: "v0.2.0", VMMs: map[string][]string{"firecracker": {"1.17.0"}, "cloud-hypervisor": {"54.0"}}},
			[]string{`written by a node agent of release "v0.2.0", not by the one running, of "v0.1.0"`, vmmAdvice}},
		{"an mica of another release", "v0.1.0", ShippedBy("v0.2.0"),
			[]string{"cannot tell whether the VMs saved on the nodes are restored after the upgrade: this program was built from a checkout and is of no release; run the mica of v0.2.0"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			cs, dyn := world(t, false)
			saveVMs(t, cs, dyn)
			runAgent(t, cs, "v0.1.0", c.wrote)
			read, err := Read(context.Background(), cs, dyn)
			require.NoError(t, err)
			require.Len(t, read.Nodes, 1)
			// The releases of the rest, so that nothing else is refused.
			s := cluster("v0.1.0")
			read.Nodes[0].Window = s.Nodes[0].Window
			s.Nodes = read.Nodes

			p, err := NewPlan(s, c.to)
			require.NoError(t, err)
			require.Len(t, p.Warnings, len(c.want))
			for i, want := range c.want {
				assert.Contains(t, p.Warnings[i], want)
			}
			if len(read.Nodes[0].VMMs.Handlers) == 0 {
				assert.Contains(t, p.Warnings[0], allSaved, "every VM saved there is named while its handler's VMM is not known")
			}
			var out bytes.Buffer
			for _, unsaved := range []string{"ws/paused", "ws/untaken", "ws/a "} {
				assert.NotContains(t, strings.Join(p.Warnings, " "), unsaved)
			}
			require.NoError(t, p.Print(&out), "a warning refuses nothing")
			for _, w := range p.Warnings {
				assert.Contains(t, out.String(), w)
			}
		})
	}
}

func TestSuspendNode_WarnsBeforeItSuspendsOfAVMMTheUpgradeChanges(t *testing.T) {
	changed := Shipped{Release: "v0.2.0", VMMs: map[string][]string{"firecracker": {"1.17.1"}, "cloud-hypervisor": {"54.0"}}}
	for _, c := range []struct {
		name, agent, wrote string
		shipped            Shipped
		want               string
	}{
		{"the VMM changes", "v0.1.0", "v0.1.0", changed, "saved there: Sandbox ws/a (to be suspended)"},
		{"the control: the same VMMs", "v0.1.0", "v0.1.0", Shipped{Release: "v0.2.0", VMMs: map[string][]string{"firecracker": {"1.17.0"}, "cloud-hypervisor": {"54.0"}}}, ""},
		{"a node agent too old to write them", "v0.1.0", "", changed, "cannot tell whether a saved VM is restored"},
		{"a node agent newer than mica", "v0.3.0", "v0.3.0", changed, "is of v0.3.0, newer than this mica of v0.2.0"},
		{"an mica of no release", "v0.1.0", "v0.1.0", ShippedBy(""), "cannot tell whether the VMs of node n1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cs, dyn := world(t, false)
			runAgent(t, cs, c.agent, c.wrote)
			go keepVM(t, cs, dyn, "a")
			var out bytes.Buffer
			s := Suspend{Kube: cs, Dynamic: dyn, Out: &out, Poll: time.Millisecond, Shipped: c.shipped}
			require.NoError(t, s.SuspendNode(context.Background(), "n1", 5*time.Second), "a warning refuses nothing")
			if c.want == "" {
				assert.NotContains(t, out.String(), "warning")
				return
			}
			warned, suspended := strings.Index(out.String(), c.want), strings.Index(out.String(), "suspending Sandbox ws/a")
			require.GreaterOrEqual(t, warned, 0, out.String())
			assert.Less(t, warned, suspended)
		})
	}
}

// refuse has a fake cluster refuse to list a resource, as the API server does
// a caller without the permission.
func refuse(f interface {
	PrependReactor(verb, resource string, reaction k8stesting.ReactionFunc)
}, resource string, only func(k8stesting.ListAction) bool) {
	f.PrependReactor("list", resource, func(a k8stesting.Action) (bool, runtime.Object, error) {
		if l, ok := a.(k8stesting.ListAction); !ok || !only(l) {
			return false, nil, nil
		}
		return true, nil, errors.New(resource + " is forbidden")
	})
}

func anyList(k8stesting.ListAction) bool { return true }

// A handler whose micad never answered, or a node agent that names none, is
// said though no VM is saved there now.
func TestUpgradeCheck_CannotTellOfAHandlerThatNamedNoVMM(t *testing.T) {
	light := release.VMM{Name: "firecracker", Version: "1.17.0"}
	for _, c := range []struct {
		name     string
		handlers map[string]release.VMM
		want     string
	}{
		{"one handler", map[string]release.VMM{"mica-light": light, "mica-computer": {}}, "its node agent has no answer of handler mica-computer that names its VMM; none is saved there now"},
		{"no handler", nil, "its node agent names no handler in mica.garam.sh/vmms; none is saved there now"},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := corev1.Node{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"mica.garam.sh/vmms": release.NodeVMMs{Release: "v0.1.0", Handlers: c.handlers}.String()}}}
			warnings := vmmWarnings(Node{Name: "n1", VMMs: vmmsOf(n, Part{Release: "v0.1.0"})}, Shipped{Release: "v0.2.0", VMMs: map[string][]string{"firecracker": {"1.17.0"}, "cloud-hypervisor": {"54.0"}}})
			require.Len(t, warnings, 1)
			assert.Contains(t, warnings[0], "node n1: cannot tell whether a saved VM is restored after the upgrade to v0.2.0: "+c.want)
		})
	}
}

// The saved VMs serve a warning, so a list the caller may not read is said and
// stops neither command; what could be read is still named.
func TestAListRefusedIsSaidAndStopsNoCommand(t *testing.T) {
	changed := Shipped{Release: "v0.2.0", VMMs: map[string][]string{"firecracker": {"1.17.1"}, "cloud-hypervisor": {"54.0"}}}

	t.Run("upgrade-check", func(t *testing.T) {
		cs, dyn := world(t, false)
		saveVMs(t, cs, dyn)
		runAgent(t, cs, "v0.1.0", "v0.1.0")
		refuse(dyn, "sandboxsnapshots", anyList)
		read, err := Read(context.Background(), cs, dyn)
		require.NoError(t, err)
		p, err := NewPlan(read, changed)
		require.NoError(t, err)
		require.NotEmpty(t, p.Warnings)
		assert.Contains(t, p.Warnings[0], "saved there: Sandbox ws/kept (suspended); cannot tell every VM saved there: list the SandboxSnapshots: sandboxsnapshots is forbidden")
	})

	for _, c := range []struct {
		name   string
		refuse func(*fake.Clientset, *dynamicfake.FakeDynamicClient)
		want   string
	}{
		{"SandboxSnapshots", func(_ *fake.Clientset, dyn *dynamicfake.FakeDynamicClient) { refuse(dyn, "sandboxsnapshots", anyList) },
			"cannot tell every VM saved there: list the SandboxSnapshots: sandboxsnapshots is forbidden"},
		{"the node agents' Pods", func(cs *fake.Clientset, _ *dynamicfake.FakeDynamicClient) {
			refuse(cs, "pods", func(l k8stesting.ListAction) bool { return !l.GetListRestrictions().Labels.Empty() })
		}, "cannot tell whether a saved VM is restored after the upgrade to v0.2.0: list the node agents' Pods: pods is forbidden"},
	} {
		t.Run("suspend-node without "+c.name, func(t *testing.T) {
			cs, dyn := world(t, false)
			runAgent(t, cs, "v0.1.0", "v0.1.0")
			c.refuse(cs, dyn)
			go keepVM(t, cs, dyn, "a")
			var out bytes.Buffer
			s := Suspend{Kube: cs, Dynamic: dyn, Out: &out, Poll: time.Millisecond, Shipped: changed}
			require.NoError(t, s.SuspendNode(context.Background(), "n1", 5*time.Second))
			assert.Contains(t, out.String(), c.want)
			assert.Contains(t, out.String(), "Sandbox ws/a (to be suspended)")
		})
	}
}

// A running VM of a VMM its node has replaced is named before it is suspended,
// even by an mica that knows no release's VMMs.
func TestSuspendNode_WarnsOfAVMWhoseVMMTheNodeReplaced(t *testing.T) {
	for _, status := range []string{"True", "False"} {
		cs, dyn := world(t, false)
		sb := getSandbox(t, dyn, "a")
		sb.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "mica.garam.sh/VMMReplaced", "status": status, "message": "it runs in firecracker 1.17.0"}}}
		_, err := dyn.Resource(sandboxResource).Namespace("ws").Update(context.Background(), sb, metav1.UpdateOptions{})
		require.NoError(t, err)
		go keepVM(t, cs, dyn, "a")
		var out bytes.Buffer
		s := Suspend{Kube: cs, Dynamic: dyn, Out: &out, Poll: time.Millisecond, Shipped: ShippedBy("")}
		require.NoError(t, s.SuspendNode(context.Background(), "n1", 5*time.Second))
		warning := "warning: Sandbox ws/a is not restored once suspended: it runs in firecracker 1.17.0"
		if status == "False" {
			assert.NotContains(t, out.String(), warning)
			continue
		}
		require.Contains(t, out.String(), warning)
		assert.Less(t, strings.Index(out.String(), warning), strings.Index(out.String(), "suspending Sandbox ws/a"))
	}
}

// A node that still restores an earlier version's VMs warns where the target
// does not, though the target restores the VMM it runs now.
func TestVMMWarnings_NamesAnEarlierVersionTheTargetDoesNotRestore(t *testing.T) {
	n := Node{Name: "n1", Saved: []SavedVM{{What: "Sandbox ws/a (suspended)", Handler: "mica-light"}},
		VMMs: NodeVMMs{Handlers: map[string]release.VMM{"mica-light": {Name: "firecracker", Version: "1.18.0", Restores: []string{"1.17.0"}}}}}
	to := func(versions ...string) Shipped {
		return Shipped{Release: "v0.3.0", VMMs: map[string][]string{"firecracker": versions}}
	}
	assert.Empty(t, vmmWarnings(n, to("1.19.0", "1.18.0", "1.17.0")), "the control: the target restores both")
	warnings := vmmWarnings(n, to("1.19.0", "1.18.0"))
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "restores VMs firecracker 1.17.0 saved and v0.3.0 does not")
	assert.Contains(t, warnings[0], "Sandbox ws/a (suspended)")
}
