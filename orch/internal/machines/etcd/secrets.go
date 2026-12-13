package etcd

import (
	"context"
	"encoding/json"
	"slices"

	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/garamsh/mvmd/lib/machineapi"
	"github.com/garamsh/mvmd/orch/internal/machines"
)

// SecretPrefix is where each caller's secrets are kept, by caller and name, with their values
// sealed to a gateway key (ADR 0081 item 6, ADR 0104).
const SecretPrefix = "/naru/orch/secrets/"

func secretKey(caller, name string) string { return SecretPrefix + caller + "/" + name }

func (s *Store) Secret(ctx context.Context, caller, name string) (machines.Secret, error) {
	resp, err := s.kv.Get(ctx, secretKey(caller, name))
	if err != nil {
		return machines.Secret{}, err
	}
	if len(resp.Kvs) == 0 {
		return machines.Secret{}, machines.ErrNotFound
	}
	var sc machines.Secret
	return sc, json.Unmarshal(resp.Kvs[0].Value, &sc)
}

func (s *Store) Secrets(ctx context.Context, caller string) ([]machines.Secret, error) {
	resp, err := s.kv.Get(ctx, SecretPrefix+caller+"/", clientv3.WithPrefix())
	if err != nil {
		return nil, err
	}
	return decode[machines.Secret](resp)
}

func (s *Store) GatewaySecrets(ctx context.Context) ([]machines.Secret, int64, error) {
	resp, err := s.kv.Get(ctx, SecretPrefix, clientv3.WithPrefix())
	if err != nil {
		return nil, 0, err
	}
	all, err := decode[machines.Secret](resp)
	return all, resp.Header.Revision, err
}

func (s *Store) PutSecret(ctx context.Context, sc machines.Secret, check func(stored *machines.Secret) error) (bool, error) {
	key, value, gw := secretKey(sc.Caller, sc.Name), encode(sc), gatewayKeyKey(sc.KeyID)
	for {
		read, err := s.kv.Txn(ctx).Then(clientv3.OpGet(key), clientv3.OpGet(gw)).Commit()
		if err != nil {
			return false, err
		}
		held, keys := read.Responses[0].GetResponseRange().Kvs, read.Responses[1].GetResponseRange().Kvs
		if len(keys) == 0 {
			return false, machines.ErrGatewayKeyNotFound
		}
		var stored *machines.Secret
		guard := clientv3.Compare(clientv3.CreateRevision(key), "=", 0)
		if len(held) > 0 {
			stored = new(machines.Secret)
			if err := json.Unmarshal(held[0].Value, stored); err != nil {
				return false, err
			}
			guard = clientv3.Compare(clientv3.ModRevision(key), "=", held[0].ModRevision)
		}
		if err := check(stored); err != nil {
			return false, err
		}
		resp, err := s.kv.Txn(ctx).
			If(guard, clientv3.Compare(clientv3.ModRevision(gw), "=", keys[0].ModRevision)).
			Then(clientv3.OpPut(key, value)).
			Commit()
		if err != nil {
			return false, err
		}
		if resp.Succeeded {
			return stored == nil, nil
		}
	}
}

func (s *Store) DeleteSecret(ctx context.Context, caller, name string) error {
	resp, err := s.kv.Delete(ctx, secretKey(caller, name))
	if err != nil {
		return err
	}
	if resp.Deleted == 0 {
		return machines.ErrNotFound
	}
	return nil
}

// GatewayKeyPrefix is where the gateway keys a secret's value is sealed to are kept, by ID
// (ADR 0104 item 2).
const GatewayKeyPrefix = "/naru/orch/gateway-keys/"

func gatewayKeyKey(id string) string { return GatewayKeyPrefix + id }

func (s *Store) GatewayKeys(ctx context.Context) ([]machineapi.GatewayKey, error) {
	resp, err := s.kv.Get(ctx, GatewayKeyPrefix, clientv3.WithPrefix())
	if err != nil {
		return nil, err
	}
	return decode[machineapi.GatewayKey](resp)
}

func (s *Store) PutGatewayKey(ctx context.Context, k machineapi.GatewayKey) (bool, error) {
	key := gatewayKeyKey(k.ID)
	resp, err := s.kv.Txn(ctx).
		If(clientv3.Compare(clientv3.CreateRevision(key), "=", 0)).
		Then(clientv3.OpPut(key, encode(k))).
		Commit()
	if err != nil {
		return false, err
	}
	return resp.Succeeded, nil
}

func (s *Store) DeleteGatewayKey(ctx context.Context, id string) error {
	key := gatewayKeyKey(id)
	for {
		read, err := s.kv.Txn(ctx).
			Then(clientv3.OpGet(key, clientv3.WithCountOnly()), clientv3.OpGet(SecretPrefix, clientv3.WithPrefix())).
			Commit()
		if err != nil {
			return err
		}
		if read.Responses[0].GetResponseRange().Count == 0 {
			return machines.ErrNotFound
		}
		secrets, err := decode[machines.Secret]((*clientv3.GetResponse)(read.Responses[1].GetResponseRange()))
		if err != nil {
			return err
		}
		if slices.ContainsFunc(secrets, func(sc machines.Secret) bool { return sc.KeyID == id }) {
			return machines.ErrGatewayKeyInUse
		}
		resp, err := s.kv.Txn(ctx).
			If(clientv3.Compare(clientv3.ModRevision(SecretPrefix), "<", read.Header.Revision+1).WithPrefix()).
			Then(clientv3.OpDelete(key)).
			Commit()
		if err != nil {
			return err
		}
		if resp.Succeeded {
			if resp.Responses[0].GetResponseDeleteRange().Deleted == 0 {
				return machines.ErrNotFound
			}
			return nil
		}
	}
}
