package workspaceapi

import (
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// TrustPolicyName is the name of a cluster's one TrustPolicy; the CRD refuses any other.
const TrustPolicyName = "default"

// TrustPolicy is the cluster's trusted signers of plugins and images, and whether a signature is
// required (ADR 0122 item 13). It is cluster-scoped and belongs to the cluster's operator, who
// writes it; the node agent and the image webhook read it. Without one, nothing is trusted and
// nothing is required.
type TrustPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`

	Spec TrustPolicySpec `json:"spec"`
}

// TrustPolicySpec is what a TrustPolicy trusts and requires.
type TrustPolicySpec struct {
	// RequireSignature refuses a plugin or image no trusted signer signed. Off by default (ADR
	// 0118 item 15).
	RequireSignature bool `json:"requireSignature,omitempty"`
	// Cosign is the trusted cosign signers.
	Cosign CosignTrust `json:"cosign,omitzero"`
	// Notation is the trusted Notation signers.
	Notation NotationTrust `json:"notation,omitzero"`
}

// CosignTrust is the cosign keys and keyless identities trusted for a Sigstore bundle.
type CosignTrust struct {
	// PublicKeys are PEM public keys, each trusted alone.
	PublicKeys []string `json:"publicKeys,omitempty"`
	// Identities are the keyless signers trusted: a Fulcio certificate's issuer and subject.
	Identities []CosignIdentity `json:"identities,omitempty"`
	// TrustedRoot is a Sigstore trusted root in JSON, which keyless identities are checked
	// against; empty means the public-good Sigstore root.
	TrustedRoot string `json:"trustedRoot,omitempty"`
}

// CosignIdentity is one keyless signer: an issuer and a subject, each exactly or by a regular
// expression.
type CosignIdentity struct {
	Issuer        string `json:"issuer,omitempty"`
	IssuerRegExp  string `json:"issuerRegExp,omitempty"`
	Subject       string `json:"subject,omitempty"`
	SubjectRegExp string `json:"subjectRegExp,omitempty"`
}

// NotationTrust is the Notation trust store and trusted identities, as a Notation trust policy
// names them for the notary.x509 signing scheme.
type NotationTrust struct {
	// Certificates are PEM certificates, the trust store a signature's chain must reach.
	Certificates []string `json:"certificates,omitempty"`
	// Identities are "*" or "x509.subject: <distinguished name>"; a signing certificate's subject
	// must hold every attribute of one.
	Identities []string `json:"identities,omitempty"`
}

// TrustPolicyList is a list of TrustPolicy.
type TrustPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata"`

	Items []TrustPolicy `json:"items"`
}

// DeepCopyInto copies p into out.
func (p *TrustPolicy) DeepCopyInto(out *TrustPolicy) {
	*out = *p
	out.TypeMeta = p.TypeMeta
	p.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	p.Spec.DeepCopyInto(&out.Spec)
}

// DeepCopy is a copy of p.
func (p *TrustPolicy) DeepCopy() *TrustPolicy {
	if p == nil {
		return nil
	}
	out := new(TrustPolicy)
	p.DeepCopyInto(out)
	return out
}

// DeepCopyObject is a copy of p as a runtime.Object.
func (p *TrustPolicy) DeepCopyObject() runtime.Object { return p.DeepCopy() }

// DeepCopyInto copies s into out.
func (s *TrustPolicySpec) DeepCopyInto(out *TrustPolicySpec) {
	*out = *s
	out.Cosign.PublicKeys = slices.Clone(s.Cosign.PublicKeys)
	out.Cosign.Identities = slices.Clone(s.Cosign.Identities)
	out.Notation.Certificates = slices.Clone(s.Notation.Certificates)
	out.Notation.Identities = slices.Clone(s.Notation.Identities)
}

// DeepCopyInto copies l into out.
func (l *TrustPolicyList) DeepCopyInto(out *TrustPolicyList) {
	*out = *l
	l.ListMeta.DeepCopyInto(&out.ListMeta)
	if l.Items != nil {
		out.Items = make([]TrustPolicy, len(l.Items))
		for i := range l.Items {
			l.Items[i].DeepCopyInto(&out.Items[i])
		}
	}
}

// DeepCopy is a copy of l.
func (l *TrustPolicyList) DeepCopy() *TrustPolicyList {
	if l == nil {
		return nil
	}
	out := new(TrustPolicyList)
	l.DeepCopyInto(out)
	return out
}

// DeepCopyObject is a copy of l as a runtime.Object.
func (l *TrustPolicyList) DeepCopyObject() runtime.Object { return l.DeepCopy() }
