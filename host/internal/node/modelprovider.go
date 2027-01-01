package node

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/garamsh/sluice/egressapi"
	"github.com/garamsh/sluice/sealed"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/garamsh/mica/lib/workspaceapi"
)

// RouteCaller is the caller every ModelProvider's secret has in the gateway's table, which the
// gateway's records name it by as route/<name>.
const RouteCaller = "route"

// ErrSecretNotFound is a Secret the API server does not hold.
var ErrSecretNotFound = errors.New("secret not found")

// Secret is a Secret's data, as the API server answers it, and the version it was read at.
type Secret struct {
	ResourceVersion string
	Data            map[string][]byte
}

// ModelProviderStore reads the cluster's ModelProviders and the Secrets their keys are in, and
// writes a provider's status.
type ModelProviderStore interface {
	ModelProviders(ctx context.Context) ([]workspaceapi.ModelProvider, error)
	// Secret reads a Secret, or answers ErrSecretNotFound.
	Secret(ctx context.Context, namespace, name string) (Secret, error)
	// SetModelProviderStatus replaces the provider's status, against its resource version.
	SetModelProviderStatus(ctx context.Context, p *workspaceapi.ModelProvider) error
}

// providerSealed is a provider's key as it was last sealed, kept so that a key is sealed again
// only when its Secret, the fields the seal binds or the gateway's key change: a new seal of the
// same key is another string, so the table would change on every pass.
type providerSealed struct {
	version string
	info    string
	keyID   string
	sealed  string
}

// providerOutcome is what checking a provider gave: its secret for the gateway's table when it is
// ready, and the Ready condition its status takes. ok false is a provider this pass could not
// judge, whose status is left as it is.
type providerOutcome struct {
	secret    egressapi.Secret
	ready     bool
	condition metav1.Condition
	ok        bool
}

// readyProviders checks every ModelProvider, writes the status of each whose condition changed,
// and answers the secrets of those that are ready, by provider name, each sealed to the gateway's
// key. The keys are held only while they are sealed.
func (e *Egress) readyProviders(ctx context.Context) (map[string]egressapi.Secret, error) {
	providers, err := e.providers.ModelProviders(ctx)
	if err != nil {
		return nil, fmt.Errorf("list ModelProviders: %w", err)
	}
	key, keyErr := e.gatewayKey(ctx)
	ready := map[string]egressapi.Secret{}
	for i := range providers {
		p := &providers[i]
		out := e.checkProvider(ctx, p, key)
		if out.ok {
			e.setProviderStatus(ctx, p, out.condition)
		}
		if out.ready {
			ready[p.Name] = out.secret
		}
	}
	for name := range e.sealedProviders {
		if _, ok := ready[name]; !ok {
			delete(e.sealedProviders, name)
		}
	}
	switch {
	case keyErr != nil && len(ready) > 0 && !e.keyless:
		e.log.Warn("the egress gateway answers no key to seal the ModelProviders' keys to: their requests are refused", "error", keyErr)
		e.keyless = true
	case keyErr == nil:
		e.keyless = false
	}
	return ready, nil
}

// gatewayKey answers the public key the gateway answers first, which values are sealed to.
func (e *Egress) gatewayKey(ctx context.Context) (egressapi.Key, error) {
	keys, err := e.gateway.Keys(ctx)
	if err != nil {
		return egressapi.Key{}, err
	}
	if len(keys) == 0 {
		return egressapi.Key{}, errors.New("the gateway holds no key")
	}
	return keys[0], nil
}

// checkProvider judges p: KeyMissing for a Secret or key that is absent, Rejected for a spec or a
// key's value the gateway does not take, and Accepted with its secret otherwise, sealed to key when key is set and with no value when it is not.
func (e *Egress) checkProvider(ctx context.Context, p *workspaceapi.ModelProvider, key egressapi.Key) providerOutcome {
	cond := func(reason, message string) metav1.Condition {
		status := metav1.ConditionFalse
		if reason == workspaceapi.ReasonAccepted {
			status = metav1.ConditionTrue
		}
		return metav1.Condition{Type: workspaceapi.ConditionModelProviderReady, Status: status, ObservedGeneration: p.Generation, Reason: reason, Message: message}
	}
	s, err := providerSecret(p)
	if err != nil {
		return providerOutcome{condition: cond(workspaceapi.ReasonRejected, err.Error()), ok: true}
	}
	ref := p.Spec.SecretRef
	secret, err := e.providers.Secret(ctx, e.opts.SecretNamespace, ref.Name)
	if errors.Is(err, ErrSecretNotFound) {
		return providerOutcome{condition: cond(workspaceapi.ReasonKeyMissing, fmt.Sprintf("the Secret %s is not in the gateway's namespace %s", ref.Name, e.opts.SecretNamespace)), ok: true}
	}
	if err != nil {
		e.log.Warn("the Secret of a ModelProvider is not read: the provider is not bound", "provider", p.Name, "error", err)
		return providerOutcome{}
	}
	defer func() {
		for _, v := range secret.Data {
			clear(v)
		}
	}()
	value, held := secret.Data[ref.Key]
	if !held {
		return providerOutcome{condition: cond(workspaceapi.ReasonKeyMissing, fmt.Sprintf("the Secret %s holds no key %s", ref.Name, ref.Key)), ok: true}
	}
	if err := egressapi.CheckValue(s.Provider, value); err != nil {
		return providerOutcome{condition: cond(workspaceapi.ReasonRejected, fmt.Sprintf("the key %s of the Secret %s holds a value the gateway does not take: %v", ref.Key, ref.Name, err)), ok: true}
	}
	accepted := providerOutcome{secret: s, ready: true, condition: cond(workspaceapi.ReasonAccepted, "the provider is bound for the workspaces whose EgressPolicy names it"), ok: true}
	if key.ID == "" {
		return accepted
	}
	info, err := s.Fields().Info(sealed.ValueLabel)
	if err != nil {
		return providerOutcome{condition: cond(workspaceapi.ReasonRejected, err.Error()), ok: true}
	}
	last := e.sealedProviders[p.Name]
	if last.version != secret.ResourceVersion || last.info != string(info) || last.keyID != key.ID {
		v, err := sealed.Seal(key.PublicKey, info, value)
		if err != nil {
			e.log.Warn("the key of a ModelProvider is not sealed: the provider is not bound", "provider", p.Name, "error", err)
			return providerOutcome{}
		}
		last = providerSealed{version: secret.ResourceVersion, info: string(info), keyID: key.ID, sealed: v}
		e.sealedProviders[p.Name] = last
	}
	accepted.secret.Sealed, accepted.secret.KeyID = last.sealed, last.keyID
	return accepted
}

// providerSecret answers p as a secret of the gateway's table, with no value, or why the gateway
// does not take it.
func providerSecret(p *workspaceapi.ModelProvider) (egressapi.Secret, error) {
	spec := p.Spec
	if spec.SecretRef.Name == "" || spec.SecretRef.Key == "" {
		return egressapi.Secret{}, errors.New("the secretRef names no Secret or no key")
	}
	// The gateway takes an address here; a ModelProvider's host is a name.
	if isAddress(spec.Host) {
		return egressapi.Secret{}, errors.New("the host is an address, and a provider names its host by a DNS name")
	}
	s := egressapi.Secret{
		SecretRef: egressapi.SecretRef{Caller: RouteCaller, Name: p.Name},
		Hosts:     []string{spec.Host},
		Provider:  egressapi.ProviderLLM,
		LLM:       &egressapi.LLM{Provider: spec.Provider, AllowedModels: slices.Clone(spec.AllowedModels), BasePath: spec.BasePath, KeyHeader: spec.KeyHeader, RemoteTools: spec.RemoteTools},
	}
	if _, err := (egressapi.Table{Secrets: []egressapi.Secret{s}}).Check(); err != nil {
		return egressapi.Secret{}, err
	}
	return s, nil
}

// setProviderStatus writes p's Ready condition when it differs from the one p holds; a write that
// fails is tried again on the next pass.
func (e *Egress) setProviderStatus(ctx context.Context, p *workspaceapi.ModelProvider, c metav1.Condition) {
	if held := meta.FindStatusCondition(p.Status.Conditions, c.Type); held != nil &&
		held.Status == c.Status && held.Reason == c.Reason && held.Message == c.Message && held.ObservedGeneration == c.ObservedGeneration {
		return
	}
	next := p.DeepCopy()
	meta.SetStatusCondition(&next.Status.Conditions, c)
	if err := e.providers.SetModelProviderStatus(ctx, next); err != nil {
		e.log.Warn("a ModelProvider's status is not written", "provider", p.Name, "error", err)
		return
	}
	e.log.Info("a ModelProvider's status", "provider", p.Name, "ready", c.Status, "reason", c.Reason, "message", c.Message)
}
