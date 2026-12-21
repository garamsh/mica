package nodeauth

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func leasePath(namespace, name string) string {
	return "/apis/coordination.k8s.io/v1/namespaces/" + url.PathEscape(namespace) + "/leases/" + url.PathEscape(name)
}

// RenewLease sets the Lease of the name in the node agent's namespace to be
// held by holder for duration from now, creating it when it does not exist.
// The update carries the resourceVersion read, so a write another holder made
// between the two is refused rather than overwritten.
func (a *APIServer) RenewLease(ctx context.Context, name, holder string, duration time.Duration) error {
	now := metav1.NewMicroTime(time.Now())
	seconds := int32(duration.Round(time.Second) / time.Second)
	spec := coordinationv1.LeaseSpec{HolderIdentity: &holder, LeaseDurationSeconds: &seconds, RenewTime: &now}
	var lease coordinationv1.Lease
	err := a.call(ctx, http.MethodGet, leasePath(a.namespace, name), "", nil, &lease)
	var se *statusError
	if errors.As(err, &se) && se.code == http.StatusNotFound {
		spec.AcquireTime = &now
		create := coordinationv1.Lease{
			TypeMeta:   metav1.TypeMeta{APIVersion: "coordination.k8s.io/v1", Kind: "Lease"},
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: a.namespace},
			Spec:       spec,
		}
		var out struct{}
		return a.call(ctx, http.MethodPost, "/apis/coordination.k8s.io/v1/namespaces/"+url.PathEscape(a.namespace)+"/leases", "application/json", create, &out)
	}
	if err != nil {
		return err
	}
	spec.LeaseTransitions = lease.Spec.LeaseTransitions
	if lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != holder {
		spec.AcquireTime = &now
		transitions := int32(1)
		if spec.LeaseTransitions != nil {
			transitions += *spec.LeaseTransitions
		}
		spec.LeaseTransitions = &transitions
	} else {
		spec.AcquireTime = lease.Spec.AcquireTime
	}
	lease.TypeMeta = metav1.TypeMeta{APIVersion: "coordination.k8s.io/v1", Kind: "Lease"}
	lease.Spec = spec
	var out struct{}
	return a.call(ctx, http.MethodPut, leasePath(a.namespace, name), "application/json", lease, &out)
}
