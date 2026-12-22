package bench

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"

	"github.com/garamsh/mica/lib/nodeapi"
)

// SandboxResource is the kubernetes-sigs/agent-sandbox Sandbox a workspace is (ADR 0118 item 1).
var SandboxResource = schema.GroupVersionResource{Group: "agents.x-k8s.io", Version: "v1beta1", Resource: "sandboxes"}

// What the node agent writes on a Sandbox and reads from its Pod (workspace.md §Built).
const (
	// annotationNodeEndpoint is the Sandbox annotation holding the node API's address.
	annotationNodeEndpoint = "sandbox.garam.sh/node-endpoint"
	// annotationWakePorts is the Pod annotation naming the nodePort:guestPort pairs the node
	// agent wakes a VM through.
	annotationWakePorts = "sandbox.garam.sh/wake-ports"
	// conditionSleep is the Sandbox condition of a sleeping VM, its reason the depth.
	conditionSleep = "sandbox.garam.sh/Sleep"
	// reasonNodeSnapshot is conditionSleep's reason for a VM asleep on the node's disk.
	reasonNodeSnapshot = "NodeSnapshot"
	// annotationSuspendSnapshot names the snapshot a Suspended Sandbox's VM was kept in.
	annotationSuspendSnapshot = "sandbox.garam.sh/suspend-snapshot"
)

// containerName is the benchmark Pod's one container, the VM the node agent runs.
const containerName = "bench"

// benchLabel marks every Sandbox mica-bench makes, so an operator finds one a killed run left.
var benchLabel = map[string]any{"app.kubernetes.io/name": "mica-bench"}

// Sandbox is the Backend that runs the scenarios on Sandboxes: each is made and deleted through
// the API server, and put to sleep, woken and asked an exec through the node API at the endpoint
// the node agent writes on it. A Machine's name is the Sandbox's, and its Pod's, in the namespace
// the Sandbox was given.
type Sandbox struct {
	sandboxes    dynamic.NamespaceableResourceInterface
	pods         corev1client.PodsGetter
	node         *NodeAPI
	namespace    string
	runtimeClass string
	held         map[string]*heldSandbox
}

// heldSandbox is what the backend keeps of a Sandbox it made: the node API endpoint once read, the
// node port it is woken through and the memory request its Pod was made with.
type heldSandbox struct {
	endpoint string
	nodePort int
	memory   resource.Quantity
}

// NewSandbox returns the Backend that makes Sandboxes of runtimeClass in namespace through dyn and
// reads their Pods through pods, and calls their node API through node.
func NewSandbox(dyn dynamic.Interface, pods corev1client.PodsGetter, node *NodeAPI, namespace, runtimeClass string) *Sandbox {
	return &Sandbox{
		sandboxes:    dyn.Resource(SandboxResource),
		pods:         pods,
		node:         node,
		namespace:    namespace,
		runtimeClass: runtimeClass,
		held:         map[string]*heldSandbox{},
	}
}

// ParseWakePort reads a wake port, nodePort:guestPort as sandbox.garam.sh/wake-ports names one, and
// answers its node port.
func ParseWakePort(s string) (int, error) {
	nodePort, guestPort, ok := strings.Cut(s, ":")
	n, nErr := strconv.Atoi(nodePort)
	g, gErr := strconv.Atoi(guestPort)
	if !ok || nErr != nil || gErr != nil || n < 1 || n > 65535 || g < 1 || g > 65535 {
		return 0, fmt.Errorf("wake port %q is not nodePort:guestPort", s)
	}
	return n, nil
}

// Create makes the Sandbox name: one container of spec's image, requesting and limited to its
// CPUs and memory, on the backend's RuntimeClass, with no ServiceAccount token, and with spec's
// wake port as its Pod's sandbox.garam.sh/wake-ports when it has one.
func (b *Sandbox) Create(ctx context.Context, name string, spec Spec) error {
	h := &heldSandbox{memory: *resource.NewQuantity(int64(spec.MemoryBytes), resource.BinarySI)}
	podMeta := map[string]any{}
	if spec.WakePort != "" {
		nodePort, err := ParseWakePort(spec.WakePort)
		if err != nil {
			return err
		}
		h.nodePort = nodePort
		podMeta["annotations"] = map[string]any{annotationWakePorts: spec.WakePort}
	}
	resources := corev1.ResourceList{
		corev1.ResourceCPU:    *resource.NewQuantity(int64(spec.CPU), resource.DecimalSI),
		corev1.ResourceMemory: h.memory,
	}
	noToken := false
	podSpec, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&corev1.PodSpec{
		RuntimeClassName:             &b.runtimeClass,
		AutomountServiceAccountToken: &noToken,
		Containers: []corev1.Container{{
			Name:      containerName,
			Image:     spec.Image,
			Resources: corev1.ResourceRequirements{Requests: resources, Limits: resources},
		}},
	})
	if err != nil {
		return err
	}
	sandbox := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": SandboxResource.GroupVersion().String(),
		"kind":       "Sandbox",
		"metadata":   map[string]any{"name": name, "namespace": b.namespace, "labels": benchLabel},
		"spec":       map[string]any{"podTemplate": map[string]any{"metadata": podMeta, "spec": podSpec}},
	}}
	if _, err := b.sandboxes.Namespace(b.namespace).Create(ctx, sandbox, metav1.CreateOptions{}); err != nil {
		return err
	}
	b.held[name] = h
	return nil
}

// FirstResponse waits until the Sandbox name answers an exec of true through the node API, the
// poll covering its Pod's start and the node agent's write of its endpoint: an exec refused, or a
// Sandbox with no endpoint yet, is retried until the exec succeeds or waitCap passes.
func (b *Sandbox) FirstResponse(ctx context.Context, name string) error {
	if err := until(ctx, retryWait, waitCap, func() (bool, error) {
		endpoint, err := b.endpoint(ctx, name)
		if err != nil {
			return false, err
		}
		exit, err := b.node.Exec(ctx, endpoint, b.ref(name), nodeapi.ExecRequest{Command: []string{"true"}})
		if err != nil {
			return false, err
		}
		if exit.Code != 0 {
			return false, fmt.Errorf("the exec of true exited %d", exit.Code)
		}
		return true, nil
	}); err != nil {
		return fmt.Errorf("the first exec answer: %w", err)
	}
	return nil
}

// Sleep pauses the Sandbox name's VM in memory through the node API, which answers once it is
// paused.
func (b *Sandbox) Sleep(ctx context.Context, name string) error {
	return b.call(ctx, name, b.node.Pause, nodeapi.StatePaused)
}

// Wake wakes the Sandbox name's VM through the node API, from memory or the node's disk, which
// answers once it runs.
func (b *Sandbox) Wake(ctx context.Context, name string) error {
	return b.call(ctx, name, b.node.Wake, nodeapi.StateRunning)
}

func (b *Sandbox) call(ctx context.Context, name string, call func(context.Context, string, nodeapi.Sandbox) (nodeapi.State, error), want nodeapi.State) error {
	endpoint, err := b.endpoint(ctx, name)
	if err != nil {
		return err
	}
	state, err := call(ctx, endpoint, b.ref(name))
	if err != nil {
		return err
	}
	if state != want {
		return fmt.Errorf("the VM is %s, not %s", state, want)
	}
	return nil
}

// OnDisk waits until the Sandbox name's condition sandbox.garam.sh/Sleep is True with reason
// NodeSnapshot, which the node agent writes once it has moved the paused VM to the node's disk.
func (b *Sandbox) OnDisk(ctx context.Context, name string) error {
	return until(ctx, watchWait, waitCap, func() (bool, error) {
		sandbox, err := b.sandboxes.Namespace(b.namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		conditions, _, err := unstructured.NestedSlice(sandbox.Object, "status", "conditions")
		if err != nil {
			return false, err
		}
		for _, c := range conditions {
			cond, _ := c.(map[string]any)
			if cond["type"] == conditionSleep {
				if cond["status"] == string(metav1.ConditionTrue) && cond["reason"] == reasonNodeSnapshot {
					return true, nil
				}
				return false, fmt.Errorf("%s is %v with reason %v", conditionSleep, cond["status"], cond["reason"])
			}
		}
		return false, fmt.Errorf("the Sandbox has no condition %s", conditionSleep)
	})
}

// MemoryRestored waits until the Sandbox name's Pod requests the memory it was made with again: its
// container's spec asks for it, no resize is pending or in progress, and the container's status,
// where the kubelet reports it, holds it.
func (b *Sandbox) MemoryRestored(ctx context.Context, name string) error {
	h, ok := b.held[name]
	if !ok {
		return fmt.Errorf("the Sandbox %s was not made by this run", name)
	}
	return until(ctx, watchWait, waitCap, func() (bool, error) {
		pod, err := b.pods.Pods(b.namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if err := memoryHeld(pod, h.memory); err != nil {
			return false, err
		}
		return true, nil
	})
}

// memoryHeld answers nil when the Pod's benchmark container requests want and the kubelet holds
// it, and otherwise what the Pod holds.
func memoryHeld(pod *corev1.Pod, want resource.Quantity) error {
	for _, c := range pod.Status.Conditions {
		if (c.Type == corev1.PodResizePending || c.Type == corev1.PodResizeInProgress) && c.Status == corev1.ConditionTrue {
			return fmt.Errorf("the Pod has %s (%s: %s)", c.Type, c.Reason, c.Message)
		}
	}
	for _, c := range pod.Spec.Containers {
		if c.Name != containerName {
			continue
		}
		have := c.Resources.Requests[corev1.ResourceMemory]
		if have.Cmp(want) != 0 {
			return fmt.Errorf("the container requests %s of memory, not %s", have.String(), want.String())
		}
	}
	for _, st := range pod.Status.ContainerStatuses {
		if st.Name != containerName || st.Resources == nil {
			continue
		}
		have := st.Resources.Requests[corev1.ResourceMemory]
		if have.Cmp(want) != 0 {
			return fmt.Errorf("the kubelet holds %s of memory for the container, not %s", have.String(), want.String())
		}
	}
	return nil
}

// FirstByte connects to the node port the Sandbox name was made with, at the host of its node API
// endpoint, where the node agent's wake proxy listens, sends an HTTP/1.1 request for / and returns
// once the first byte of the guest's answer comes back, or waitCap passes.
func (b *Sandbox) FirstByte(ctx context.Context, name string) error {
	h, ok := b.held[name]
	if !ok || h.nodePort == 0 {
		return fmt.Errorf("the Sandbox %s was not made with a wake port", name)
	}
	endpoint, err := b.endpoint(ctx, name)
	if err != nil {
		return err
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("the node endpoint %q: %w", endpoint, err)
	}
	ctx, cancel := context.WithTimeout(ctx, waitCap)
	defer cancel()
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(u.Hostname(), strconv.Itoa(h.nodePort)))
	if err != nil {
		return err
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	if _, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: "+u.Hostname()+"\r\nConnection: close\r\n\r\n"); err != nil {
		return err
	}
	var first [1]byte
	if _, err := io.ReadFull(conn, first[:]); err != nil {
		return fmt.Errorf("no answer from the guest port: %w", err)
	}
	return nil
}

// Listening waits until a FirstByte of the Sandbox name succeeds, retrying one that fails until
// waitCap passes.
func (b *Sandbox) Listening(ctx context.Context, name string) error {
	if h, ok := b.held[name]; !ok || h.nodePort == 0 {
		return fmt.Errorf("the Sandbox %s was not made with a wake port", name)
	}
	if err := until(ctx, retryWait, waitCap, func() (bool, error) {
		err := b.FirstByte(ctx, name)
		return err == nil, err
	}); err != nil {
		return fmt.Errorf("the guest port: %w", err)
	}
	return nil
}

// Suspend sets the Sandbox name's spec.operatingMode to Suspended and waits until its Pod is gone
// and the node agent has named the snapshot it kept the VM in on the Sandbox.
func (b *Sandbox) Suspend(ctx context.Context, name string) error {
	if err := b.operatingMode(ctx, name, "Suspended"); err != nil {
		return err
	}
	return until(ctx, watchWait, waitCap, func() (bool, error) {
		if _, err := b.pods.Pods(b.namespace).Get(ctx, name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			if err != nil {
				return false, err
			}
			return false, errors.New("the Pod has not ended")
		}
		sandbox, err := b.sandboxes.Namespace(b.namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if sandbox.GetAnnotations()[annotationSuspendSnapshot] == "" {
			return false, fmt.Errorf("the Sandbox names no %s", annotationSuspendSnapshot)
		}
		return true, nil
	})
}

// Resume sets the Sandbox name's spec.operatingMode to Running. Its node API endpoint is read
// again, from the annotation the node agent writes once the new Pod runs.
func (b *Sandbox) Resume(ctx context.Context, name string) error {
	if h, ok := b.held[name]; ok {
		h.endpoint = ""
	}
	return b.operatingMode(ctx, name, "Running")
}

func (b *Sandbox) operatingMode(ctx context.Context, name, mode string) error {
	patch := []byte(`{"spec":{"operatingMode":"` + mode + `"}}`)
	_, err := b.sandboxes.Namespace(b.namespace).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{})
	return err
}

// Delete deletes the Sandbox name; one already gone is deleted.
func (b *Sandbox) Delete(ctx context.Context, name string) error {
	delete(b.held, name)
	err := b.sandboxes.Namespace(b.namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// endpoint answers the node API endpoint of the Sandbox name: the annotation the node agent writes
// on it once its Pod runs on a node, read from the API server until it is there, then kept.
func (b *Sandbox) endpoint(ctx context.Context, name string) (string, error) {
	h, ok := b.held[name]
	if ok && h.endpoint != "" {
		return h.endpoint, nil
	}
	sandbox, err := b.sandboxes.Namespace(b.namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	endpoint := sandbox.GetAnnotations()[annotationNodeEndpoint]
	if endpoint == "" {
		return "", errors.New("the Sandbox has no node endpoint yet")
	}
	if ok {
		h.endpoint = endpoint
	}
	return endpoint, nil
}

func (b *Sandbox) ref(name string) nodeapi.Sandbox {
	return nodeapi.Sandbox{Namespace: b.namespace, Name: name}
}
