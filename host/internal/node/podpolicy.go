package node

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/garamsh/mvmd/lib/nodeapi"
	"github.com/garamsh/mvmd/lib/podpolicy"
)

// Pod is what the node agent reads of a Pod from the API server.
type Pod struct {
	UID         string
	Annotations map[string]string
	Owners      []metav1.OwnerReference
	Spec        corev1.PodSpec
	Status      corev1.PodStatus
}

// ErrPodNotFound is a Pod the API server does not hold.
var ErrPodNotFound = errors.New("pod not found")

// PodReader reads a Pod from the cluster's API server as the node agent's
// own ServiceAccount; a Pod it does not hold is ErrPodNotFound.
type PodReader interface {
	Pod(ctx context.Context, namespace, name string) (Pod, error)
}

// maxCheckedPods bounds the checks kept; past it they are dropped and the
// Pods read again.
const maxCheckedPods = 4096

// podPolicy refuses a call that runs in a Sandbox's guest while the
// Sandbox's Pod refers to a secret (lib/podpolicy, ADR 0118 item 9): a check
// once more behind the image webhook's, which a Pod admitted before the
// webhook, or past it, has not met. A Pod's env, envFrom and volumes do not
// change after it is created, so each Pod is read once, by uid.
type podPolicy struct {
	pods PodReader

	mu sync.Mutex
	// checked holds, by Pod uid, the refusals its spec drew.
	checked map[string][]podpolicy.Refusal
}

func newPodPolicy(pods PodReader) *podPolicy {
	return &podPolicy{pods: pods, checked: map[string][]podpolicy.Refusal{}}
}

// check answers the problem a call into the guest of sandbox, whose Pod has
// uid on this node, is refused with, and its detail; an empty name allows
// it. A Pod that cannot be read refuses the call.
func (p *podPolicy) check(ctx context.Context, sandbox nodeapi.Sandbox, uid string) (nodeapi.ProblemName, string) {
	p.mu.Lock()
	refusals, ok := p.checked[uid]
	p.mu.Unlock()
	if !ok {
		if p.pods == nil {
			return nodeapi.ProblemPodPolicyUnavailable, "the node agent reaches no API server to read the Pod"
		}
		pod, err := p.pods.Pod(ctx, sandbox.Namespace, sandbox.Name)
		switch {
		case errors.Is(err, ErrPodNotFound):
			return nodeapi.ProblemSandboxNotFound, fmt.Sprintf("the API server holds no Pod %s/%s", sandbox.Namespace, sandbox.Name)
		case err != nil:
			return nodeapi.ProblemPodPolicyUnavailable, "the Pod could not be read: " + err.Error()
		case pod.UID != uid:
			return nodeapi.ProblemSandboxNotFound, fmt.Sprintf("the Pod %s/%s this node runs is no longer the API server's", sandbox.Namespace, sandbox.Name)
		}
		refusals = podpolicy.CheckSecrets(pod.Spec)
		p.mu.Lock()
		if len(p.checked) >= maxCheckedPods {
			clear(p.checked)
		}
		p.checked[uid] = refusals
		p.mu.Unlock()
	}
	if len(refusals) == 0 {
		return "", ""
	}
	fields := make([]string, len(refusals))
	for i, r := range refusals {
		fields[i] = r.FieldPath + " (" + r.Reason + ")"
	}
	return nodeapi.ProblemSecretReference, "the Pod refers to a secret at " + strings.Join(fields, ", ")
}
