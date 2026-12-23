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

// RouteCaller is the caller every EgressRoute's secret has in the gateway's table, which the
// gateway's records name it by as route/<name>.
const RouteCaller = "route"

// ErrSecretNotFound is a Secret the API server does not hold.
var ErrSecretNotFound = errors.New("secret not found")

// Secret is a Secret's data, as the API server answers it, and the version it was read at.
type Secret struct {
	ResourceVersion string
	Data            map[string][]byte
}

// EgressRouteStore reads the cluster's EgressRoutes and the Secrets their credentials are in, and
// writes a route's status.
type EgressRouteStore interface {
	EgressRoutes(ctx context.Context) ([]workspaceapi.EgressRoute, error)
	// Secret reads a Secret, or answers ErrSecretNotFound.
	Secret(ctx context.Context, namespace, name string) (Secret, error)
	// SetEgressRouteStatus replaces the route's status, against its resource version.
	SetEgressRouteStatus(ctx context.Context, r *workspaceapi.EgressRoute) error
}

// routeSealed is a route's value as it was last sealed, kept so that a value is sealed again
// only when its Secret, the fields the seal binds or the gateway's key change: a new seal of the
// same value is another string, so the table would change on every pass.
type routeSealed struct {
	version string
	info    string
	keyID   string
	sealed  string
}

// routeOutcome is what checking a route gave: its secret for the gateway's table when it is
// ready, and the Ready condition its status takes. ok false is a route this pass could not
// judge, whose status is left as it is.
type routeOutcome struct {
	secret    egressapi.Secret
	ready     bool
	condition metav1.Condition
	ok        bool
}

// readyRoutes checks every EgressRoute, writes the status of each whose condition changed, and
// answers the secrets of those that are ready, by route name, each sealed to the gateway's key.
// The values are held only while they are sealed.
func (e *Egress) readyRoutes(ctx context.Context) (map[string]egressapi.Secret, error) {
	routes, err := e.routes.EgressRoutes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list EgressRoutes: %w", err)
	}
	key, keyErr := e.gatewayKey(ctx)
	ready := map[string]egressapi.Secret{}
	for i := range routes {
		r := &routes[i]
		out := e.checkRoute(ctx, r, key)
		if out.ok {
			e.setRouteStatus(ctx, r, out.condition)
		}
		if out.ready {
			ready[r.Name] = out.secret
		}
	}
	for name := range e.sealedRoutes {
		if _, ok := ready[name]; !ok {
			delete(e.sealedRoutes, name)
		}
	}
	switch {
	case keyErr != nil && len(ready) > 0 && !e.keyless:
		e.log.Warn("the egress gateway answers no key to seal the EgressRoutes' credentials to: their requests are refused", "error", keyErr)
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

// checkRoute judges r: Rejected for a spec the gateway does not take, KeyMissing for a Secret or
// key that is absent or holds a value the gateway does not take, and Accepted with its secret
// otherwise, sealed to key when key is set and with no value when it is not.
func (e *Egress) checkRoute(ctx context.Context, r *workspaceapi.EgressRoute, key egressapi.Key) routeOutcome {
	cond := func(reason, message string) metav1.Condition {
		status := metav1.ConditionFalse
		if reason == workspaceapi.ReasonAccepted {
			status = metav1.ConditionTrue
		}
		return metav1.Condition{Type: workspaceapi.ConditionRouteReady, Status: status, ObservedGeneration: r.Generation, Reason: reason, Message: message}
	}
	s, err := routeSecret(r)
	if err != nil {
		return routeOutcome{condition: cond(workspaceapi.ReasonRejected, err.Error()), ok: true}
	}
	if s.Provider == egressapi.ProviderBroker {
		return routeOutcome{secret: s, ready: true, condition: cond(workspaceapi.ReasonAccepted, "the route is bound for the workspaces whose EgressPolicy names it and whose Sandbox has a principal"), ok: true}
	}
	ref := r.Spec.SecretRef
	secret, err := e.routes.Secret(ctx, e.opts.SecretNamespace, ref.Name)
	if errors.Is(err, ErrSecretNotFound) {
		return routeOutcome{condition: cond(workspaceapi.ReasonKeyMissing, fmt.Sprintf("the Secret %s is not in the gateway's namespace %s", ref.Name, e.opts.SecretNamespace)), ok: true}
	}
	if err != nil {
		e.log.Warn("the Secret of an EgressRoute is not read: the route is not bound", "route", r.Name, "error", err)
		return routeOutcome{}
	}
	defer func() {
		for _, v := range secret.Data {
			clear(v)
		}
	}()
	value, held := secret.Data[ref.Key]
	if !held {
		return routeOutcome{condition: cond(workspaceapi.ReasonKeyMissing, fmt.Sprintf("the Secret %s holds no key %s", ref.Name, ref.Key)), ok: true}
	}
	if err := egressapi.CheckValue(s.Provider, value); err != nil {
		return routeOutcome{condition: cond(workspaceapi.ReasonKeyMissing, fmt.Sprintf("the key %s of the Secret %s holds a value the gateway does not take: %v", ref.Key, ref.Name, err)), ok: true}
	}
	accepted := routeOutcome{secret: s, ready: true, condition: cond(workspaceapi.ReasonAccepted, "the route is bound for the workspaces whose EgressPolicy names it"), ok: true}
	if key.ID == "" {
		return accepted
	}
	info, err := s.Fields().Info(sealed.ValueLabel)
	if err != nil {
		return routeOutcome{condition: cond(workspaceapi.ReasonRejected, err.Error()), ok: true}
	}
	last := e.sealedRoutes[r.Name]
	if last.version != secret.ResourceVersion || last.info != string(info) || last.keyID != key.ID {
		v, err := sealed.Seal(key.PublicKey, info, value)
		if err != nil {
			e.log.Warn("the credential of an EgressRoute is not sealed: the route is not bound", "route", r.Name, "error", err)
			return routeOutcome{}
		}
		last = routeSealed{version: secret.ResourceVersion, info: string(info), keyID: key.ID, sealed: v}
		e.sealedRoutes[r.Name] = last
	}
	accepted.secret.Sealed, accepted.secret.KeyID = last.sealed, last.keyID
	return accepted
}

// routeSecret answers r as a secret of the gateway's table, with no value, or why the gateway
// does not take it. A route with a connection is a broker secret, which never has one.
func routeSecret(r *workspaceapi.EgressRoute) (egressapi.Secret, error) {
	spec := r.Spec
	switch {
	case (spec.SecretRef == nil) == (spec.Connection == ""):
		return egressapi.Secret{}, errors.New("the route names both a secretRef and a connection, or neither")
	case spec.Connection != "" && spec.LLM != nil:
		return egressapi.Secret{}, errors.New("an llm route takes its key from a secretRef, not a connection")
	case spec.Connection == "" && (spec.SecretRef.Name == "" || spec.SecretRef.Key == ""):
		return egressapi.Secret{}, errors.New("the secretRef names no Secret or no key")
	}
	s := egressapi.Secret{SecretRef: egressapi.SecretRef{Caller: RouteCaller, Name: r.Name}, Hosts: slices.Clone(spec.Hosts), PathPrefix: spec.PathPrefix}
	if spec.Connection != "" {
		s.Provider, s.Connection = egressapi.ProviderBroker, spec.Connection
	}
	if l := spec.LLM; l != nil {
		s.Provider = egressapi.ProviderLLM
		s.LLM = &egressapi.LLM{Provider: l.Provider, AllowedModels: slices.Clone(l.AllowedModels), BasePath: l.BasePath, KeyHeader: l.KeyHeader, RemoteTools: l.RemoteTools}
		if l.Limits != nil {
			s.LLM.Limits = egressapi.LLMLimits{RequestsPerMinute: l.Limits.RequestsPerMinute, TokensPerDay: l.Limits.TokensPerDay}
		}
	}
	if _, err := (egressapi.Table{Secrets: []egressapi.Secret{s}}).Check(); err != nil {
		return egressapi.Secret{}, err
	}
	return s, nil
}

// setRouteStatus writes r's Ready condition when it differs from the one r holds; a write that
// fails is tried again on the next pass.
func (e *Egress) setRouteStatus(ctx context.Context, r *workspaceapi.EgressRoute, c metav1.Condition) {
	if held := meta.FindStatusCondition(r.Status.Conditions, c.Type); held != nil &&
		held.Status == c.Status && held.Reason == c.Reason && held.Message == c.Message && held.ObservedGeneration == c.ObservedGeneration {
		return
	}
	next := r.DeepCopy()
	meta.SetStatusCondition(&next.Status.Conditions, c)
	if err := e.routes.SetEgressRouteStatus(ctx, next); err != nil {
		e.log.Warn("an EgressRoute's status is not written", "route", r.Name, "error", err)
		return
	}
	e.log.Info("an EgressRoute's status", "route", r.Name, "ready", c.Status, "reason", c.Reason, "message", c.Message)
}
