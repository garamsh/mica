package workspaceapi

import (
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ConditionModelProviderReady is a ModelProvider's condition: True when the node agents can bind
// it, False with ReasonKeyMissing or ReasonRejected when they cannot.
const ConditionModelProviderReady = "Ready"

// The reasons of a ModelProvider's Ready condition. Its message names what is wrong and never
// holds a value or a part of one.
const (
	// ReasonAccepted is a provider whose spec the gateway takes and whose Secret holds a value it
	// takes.
	ReasonAccepted = "Accepted"
	// ReasonKeyMissing is a provider whose Secret, or the key of it the provider names, is not in
	// the gateway's namespace, or holds a value the gateway does not take.
	ReasonKeyMissing = "KeyMissing"
	// ReasonRejected is a provider the gateway cannot use: its spec, or the value of its key, is one
	// the gateway does not take.
	ReasonRejected = "Rejected"
)

// RoutePlaceholder is what a workspace sends in place of the key of the ModelProvider name, in
// x-api-key or Authorization at the gateway's LLM listener. It is no secret. No provider's
// placeholder holds another's, as the gateway requires of a workspace's placeholders.
func RoutePlaceholder(name string) string { return "{sandbox-route:" + name + "}" }

// ModelProvider is a model API the cluster's administrator registers: its host, the models a
// request may name, and the Secret of the gateway's namespace that holds its key, never the key
// itself. It is cluster-scoped; an EgressPolicy names it in its routes, and the node agents bind it
// for the workspaces whose policy names it and write its status. The key is put in only at the
// gateway's LLM listener.
type ModelProvider struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`

	Spec   ModelProviderSpec   `json:"spec"`
	Status ModelProviderStatus `json:"status,omitzero"`
}

// ModelProviderSpec is a model API and where its key comes from.
type ModelProviderSpec struct {
	// Provider is the API the host speaks, "anthropic" or "openai".
	Provider string `json:"provider"`
	// Host is the DNS name of the API, followed by ":<port>" for a port other than 443.
	Host string `json:"host"`
	// BasePath is the path on the host below which the model API is, such as "/api": the gateway
	// sends a workspace's /v1/messages to <basePath>/v1/messages. Empty, the host's root.
	BasePath string `json:"basePath,omitempty"`
	// SecretRef is the key of a Secret of the gateway's namespace that holds the API's key.
	SecretRef ModelProviderSecretRef `json:"secretRef"`
	// AllowedModels are the models a request may name.
	AllowedModels []string `json:"allowedModels"`
	// KeyHeader is the header the key goes in, "x-api-key" or, as a bearer token,
	// "authorization"; empty, the provider's own.
	KeyHeader string `json:"keyHeader,omitempty"`
	// RemoteTools is "allow" or "deny"; empty, "allow". With "deny" the gateway refuses a request
	// that asks the model API to run, fetch or store something itself (sluice ADR 0018).
	RemoteTools string `json:"remoteTools,omitempty"`
}

// ModelProviderSecretRef names a Secret of the gateway's namespace, which the node agents are told,
// and the key of its data that holds the API's key. It names no namespace.
type ModelProviderSecretRef struct {
	Name string `json:"name"`
	Key  string `json:"key"`
}

// ModelProviderStatus is whether the node agents can bind a provider.
type ModelProviderStatus struct {
	// Conditions holds ConditionModelProviderReady.
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// ModelProviderList is a list of ModelProvider.
type ModelProviderList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata"`

	Items []ModelProvider `json:"items"`
}

// DeepCopyInto copies p into out.
func (p *ModelProvider) DeepCopyInto(out *ModelProvider) {
	*out = *p
	p.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	out.Spec.AllowedModels = slices.Clone(p.Spec.AllowedModels)
	if p.Status.Conditions != nil {
		out.Status.Conditions = make([]metav1.Condition, len(p.Status.Conditions))
		for i := range p.Status.Conditions {
			p.Status.Conditions[i].DeepCopyInto(&out.Status.Conditions[i])
		}
	}
}

// DeepCopy is a copy of p.
func (p *ModelProvider) DeepCopy() *ModelProvider {
	if p == nil {
		return nil
	}
	out := new(ModelProvider)
	p.DeepCopyInto(out)
	return out
}

// DeepCopyObject is a copy of p as a runtime.Object.
func (p *ModelProvider) DeepCopyObject() runtime.Object { return p.DeepCopy() }

// DeepCopyInto copies l into out.
func (l *ModelProviderList) DeepCopyInto(out *ModelProviderList) {
	*out = *l
	l.ListMeta.DeepCopyInto(&out.ListMeta)
	if l.Items != nil {
		out.Items = make([]ModelProvider, len(l.Items))
		for i := range l.Items {
			l.Items[i].DeepCopyInto(&out.Items[i])
		}
	}
}

// DeepCopy is a copy of l.
func (l *ModelProviderList) DeepCopy() *ModelProviderList {
	if l == nil {
		return nil
	}
	out := new(ModelProviderList)
	l.DeepCopyInto(out)
	return out
}

// DeepCopyObject is a copy of l as a runtime.Object.
func (l *ModelProviderList) DeepCopyObject() runtime.Object { return l.DeepCopy() }
