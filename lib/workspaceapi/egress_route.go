package workspaceapi

import (
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ConditionRouteReady is an EgressRoute's condition: True when the node agents can bind it, False
// with ReasonKeyMissing or ReasonRejected when they cannot.
const ConditionRouteReady = "Ready"

// The reasons of an EgressRoute's Ready condition. Its message names what is wrong and never holds
// a value or a part of one.
const (
	// ReasonAccepted is a route whose spec the gateway takes and whose Secret holds a value it takes.
	ReasonAccepted = "Accepted"
	// ReasonKeyMissing is a route whose Secret, or the key of it the route names, is not in the
	// gateway's namespace, or holds a value the gateway does not take.
	ReasonKeyMissing = "KeyMissing"
	// ReasonRejected is a route whose spec the gateway does not take.
	ReasonRejected = "Rejected"
)

// RoutePlaceholder is what a workspace sends in place of the credential of the route name: in
// x-api-key or Authorization at the gateway's LLM listener for a route with an LLM, and anywhere
// in a header to the route's hosts for another. It is no secret. No route's placeholder holds
// another's, as the gateway requires of a workspace's placeholders.
func RoutePlaceholder(name string) string { return "{sandbox-route:" + name + "}" }

// EgressRoute is a model or API route the cluster's administrator registers (ADR 0175): the hosts
// and path prefix a credential is put in for, the models an LLM route allows, and where the
// credential comes from, a Secret of the gateway's namespace or an app connection (ADR 0174 item
// 6), never the credential itself. It is cluster-scoped; an EgressPolicy names it by name, and the
// node agents bind it for the workspaces whose policy names it and write its status.
type EgressRoute struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`

	Spec   EgressRouteSpec   `json:"spec"`
	Status EgressRouteStatus `json:"status,omitzero"`
}

// EgressRouteSpec is where a route's credential goes and where it comes from. Exactly one of
// SecretRef and Connection is set.
type EgressRouteSpec struct {
	// Hosts are the destinations the credential is put in for, in the gateway's grammar; an LLM
	// route names one, with no "*.".
	Hosts []string `json:"hosts"`
	// PathPrefix narrows the credential to the requests on Hosts whose path it holds; empty, every
	// path. An LLM route names none.
	PathPrefix string `json:"pathPrefix,omitempty"`
	// LLM makes the route a model API's, put in only at the gateway's LLM listener (ADR 0111).
	LLM *EgressRouteLLM `json:"llm,omitempty"`
	// SecretRef is the key of a Secret of the gateway's namespace that holds the credential.
	SecretRef *EgressRouteSecretRef `json:"secretRef,omitempty"`
	// Connection is the name of an app connection the caller's token broker issues tokens for
	// (ADR 0174 item 6).
	Connection string `json:"connection,omitempty"`
}

// EgressRouteLLM is an LLM route's model API, "anthropic" or "openai", the models a request may
// name, and the limits on one workspace's use of it, for a gateway that speaks it under a path of
// its own or takes its key in another header than the provider's, and whether a request may ask
// the model API to reach elsewhere itself.
type EgressRouteLLM struct {
	Provider      string                `json:"provider"`
	AllowedModels []string              `json:"allowedModels"`
	Limits        *EgressRouteLLMLimits `json:"limits,omitempty"`
	// BasePath is the path on the host below which the model API is, such as "/api": the gateway
	// sends a workspace's /v1/messages to <basePath>/v1/messages. Empty, the host's root.
	BasePath string `json:"basePath,omitempty"`
	// KeyHeader is the header the key goes in, "x-api-key" or, as a bearer token,
	// "authorization"; empty, the provider's own.
	KeyHeader string `json:"keyHeader,omitempty"`
	// RemoteTools is "allow" or "deny"; empty, "allow". With "deny" the gateway refuses a request
	// that asks the model API to run, fetch or store something itself (sluice ADR 0018).
	RemoteTools string `json:"remoteTools,omitempty"`
}

// EgressRouteLLMLimits are the most requests a minute and tokens a day (UTC) one workspace takes
// through an LLM route; 0 or absent is no limit.
type EgressRouteLLMLimits struct {
	RequestsPerMinute int64 `json:"requestsPerMinute,omitempty"`
	TokensPerDay      int64 `json:"tokensPerDay,omitempty"`
}

// EgressRouteSecretRef names a Secret of the gateway's namespace, which the node agents are told,
// and the key of its data that holds the credential. It names no namespace.
type EgressRouteSecretRef struct {
	Name string `json:"name"`
	Key  string `json:"key"`
}

// EgressRouteStatus is whether the node agents can bind a route.
type EgressRouteStatus struct {
	// Conditions holds ConditionRouteReady.
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// EgressRouteList is a list of EgressRoute.
type EgressRouteList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata"`

	Items []EgressRoute `json:"items"`
}

// DeepCopyInto copies r into out.
func (r *EgressRoute) DeepCopyInto(out *EgressRoute) {
	*out = *r
	r.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	out.Spec.Hosts = slices.Clone(r.Spec.Hosts)
	if r.Spec.LLM != nil {
		llm := *r.Spec.LLM
		llm.AllowedModels = slices.Clone(r.Spec.LLM.AllowedModels)
		if r.Spec.LLM.Limits != nil {
			limits := *r.Spec.LLM.Limits
			llm.Limits = &limits
		}
		out.Spec.LLM = &llm
	}
	if r.Spec.SecretRef != nil {
		ref := *r.Spec.SecretRef
		out.Spec.SecretRef = &ref
	}
	if r.Status.Conditions != nil {
		out.Status.Conditions = make([]metav1.Condition, len(r.Status.Conditions))
		for i := range r.Status.Conditions {
			r.Status.Conditions[i].DeepCopyInto(&out.Status.Conditions[i])
		}
	}
}

// DeepCopy is a copy of r.
func (r *EgressRoute) DeepCopy() *EgressRoute {
	if r == nil {
		return nil
	}
	out := new(EgressRoute)
	r.DeepCopyInto(out)
	return out
}

// DeepCopyObject is a copy of r as a runtime.Object.
func (r *EgressRoute) DeepCopyObject() runtime.Object { return r.DeepCopy() }

// DeepCopyInto copies l into out.
func (l *EgressRouteList) DeepCopyInto(out *EgressRouteList) {
	*out = *l
	l.ListMeta.DeepCopyInto(&out.ListMeta)
	if l.Items != nil {
		out.Items = make([]EgressRoute, len(l.Items))
		for i := range l.Items {
			l.Items[i].DeepCopyInto(&out.Items[i])
		}
	}
}

// DeepCopy is a copy of l.
func (l *EgressRouteList) DeepCopy() *EgressRouteList {
	if l == nil {
		return nil
	}
	out := new(EgressRouteList)
	l.DeepCopyInto(out)
	return out
}

// DeepCopyObject is a copy of l as a runtime.Object.
func (l *EgressRouteList) DeepCopyObject() runtime.Object { return l.DeepCopy() }
