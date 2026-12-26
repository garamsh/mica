package workspaceapi

import (
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// AnnotationEgressPolicy is the Pod annotation that names the EgressPolicy of the Pod's own
// namespace its workspace leaves by. A Pod without it, or naming one its namespace does not hold,
// reaches no host through the egress gateway.
const AnnotationEgressPolicy = "sandbox.garam.sh/egress-policy"

// AnnotationPrincipal is the Sandbox annotation that holds the principal the caller set when it
// made the Sandbox (ADR 0174 item 2): an opaque string the node agent gives the egress gateway and
// the caller's token broker compares with its own record. micad reads nothing into it.
const AnnotationPrincipal = "sandbox.garam.sh/principal"

// EgressPolicy is what a workspace may reach through the egress gateway (ADR 0118 items 6 and
// 7): the names it allows and the routes it takes, each by name. It names no address and no
// Secret. It is namespaced; a Pod names one of its own namespace with AnnotationEgressPolicy, and
// the node agent of the Pod's node gives its names to the gateway.
type EgressPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`

	Spec EgressPolicySpec `json:"spec"`
}

// EgressPolicySpec is what an EgressPolicy allows.
type EgressPolicySpec struct {
	// Hosts are the destinations the workspace may reach: a lowercase DNS name, led by "*." for
	// the names one or more labels below it, followed by ":<port>" for a port other than 443.
	Hosts []string `json:"hosts,omitempty"`
	// Routes are the names of the ModelProviders the workspace may use.
	Routes []string `json:"routes,omitempty"`
}

// EgressPolicyList is a list of EgressPolicy.
type EgressPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata"`

	Items []EgressPolicy `json:"items"`
}

// DeepCopyInto copies p into out.
func (p *EgressPolicy) DeepCopyInto(out *EgressPolicy) {
	*out = *p
	p.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	out.Spec.Hosts = slices.Clone(p.Spec.Hosts)
	out.Spec.Routes = slices.Clone(p.Spec.Routes)
}

// DeepCopy is a copy of p.
func (p *EgressPolicy) DeepCopy() *EgressPolicy {
	if p == nil {
		return nil
	}
	out := new(EgressPolicy)
	p.DeepCopyInto(out)
	return out
}

// DeepCopyObject is a copy of p as a runtime.Object.
func (p *EgressPolicy) DeepCopyObject() runtime.Object { return p.DeepCopy() }

// DeepCopyInto copies l into out.
func (l *EgressPolicyList) DeepCopyInto(out *EgressPolicyList) {
	*out = *l
	l.ListMeta.DeepCopyInto(&out.ListMeta)
	if l.Items != nil {
		out.Items = make([]EgressPolicy, len(l.Items))
		for i := range l.Items {
			l.Items[i].DeepCopyInto(&out.Items[i])
		}
	}
}

// DeepCopy is a copy of l.
func (l *EgressPolicyList) DeepCopy() *EgressPolicyList {
	if l == nil {
		return nil
	}
	out := new(EgressPolicyList)
	l.DeepCopyInto(out)
	return out
}

// DeepCopyObject is a copy of l as a runtime.Object.
func (l *EgressPolicyList) DeepCopyObject() runtime.Object { return l.DeepCopy() }
