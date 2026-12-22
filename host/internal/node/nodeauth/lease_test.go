package nodeauth

import (
	"encoding/json"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
)

// leaseStore is the Leases of the node agent's namespace an API server holds,
// with optimistic concurrency on the resourceVersion.
type leaseStore struct {
	mu      sync.Mutex
	leases  map[string]coordinationv1.Lease
	version int
	writes  []string
}

func (s *leaseStore) mux(t *testing.T) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /apis/coordination.k8s.io/v1/namespaces/mica/leases/{name}", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		l, ok := s.leases[r.PathValue("name")]
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(l)
	})
	mux.HandleFunc("POST /apis/coordination.k8s.io/v1/namespaces/mica/leases", func(w http.ResponseWriter, r *http.Request) {
		var l coordinationv1.Lease
		require.NoError(t, json.NewDecoder(r.Body).Decode(&l))
		s.mu.Lock()
		defer s.mu.Unlock()
		s.version++
		l.ResourceVersion = strconv.Itoa(s.version)
		s.leases[l.Name] = l
		s.writes = append(s.writes, "create")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(l)
	})
	mux.HandleFunc("PUT /apis/coordination.k8s.io/v1/namespaces/mica/leases/{name}", func(w http.ResponseWriter, r *http.Request) {
		var l coordinationv1.Lease
		require.NoError(t, json.NewDecoder(r.Body).Decode(&l))
		s.mu.Lock()
		defer s.mu.Unlock()
		if l.ResourceVersion != s.leases[r.PathValue("name")].ResourceVersion {
			http.Error(w, "conflict", http.StatusConflict)
			return
		}
		s.version++
		l.ResourceVersion = strconv.Itoa(s.version)
		s.leases[r.PathValue("name")] = l
		s.writes = append(s.writes, "update")
		_ = json.NewEncoder(w).Encode(l)
	})
	return mux
}

// The first renewal creates the node's Lease held by the node agent's Pod;
// a later one updates it, keeping its acquire time, and a change of holder
// counts a transition.
func TestRenewLeaseCreatesThenUpdatesTheNodesLease(t *testing.T) {
	store := &leaseStore{leases: map[string]coordinationv1.Lease{}}
	api := newNodeAPI(t, store.mux(t))
	ctx := t.Context()

	require.NoError(t, api.RenewLease(ctx, "node-1", "mica-node-abc", 5*time.Minute))
	first := store.leases["node-1"]
	require.NoError(t, api.RenewLease(ctx, "node-1", "mica-node-abc", 5*time.Minute))
	second := store.leases["node-1"]
	require.NoError(t, api.RenewLease(ctx, "node-1", "mica-node-def", 5*time.Minute))
	third := store.leases["node-1"]

	assert.Equal(t, []string{"create", "update", "update"}, store.writes)
	assert.Equal(t, "mica-node-abc", *second.Spec.HolderIdentity)
	assert.Equal(t, int32(300), *second.Spec.LeaseDurationSeconds)
	assert.True(t, first.Spec.AcquireTime.Equal(second.Spec.AcquireTime), "the same holder keeps its acquire time")
	assert.False(t, second.Spec.RenewTime.Before(first.Spec.RenewTime))
	assert.Equal(t, "mica-node-def", *third.Spec.HolderIdentity)
	assert.Equal(t, int32(1), *third.Spec.LeaseTransitions)
}

// A renewal the API server does not accept is an error, which is what keeps
// the fencing deadline from being renewed.
func TestRenewLeaseFailsWhenTheAPIServerRefuses(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /apis/coordination.k8s.io/v1/namespaces/mica/leases/node-1", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "forbidden", http.StatusForbidden)
	})
	api := newNodeAPI(t, mux)

	require.Error(t, api.RenewLease(t.Context(), "node-1", "mica-node-abc", time.Minute))
}
