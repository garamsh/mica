package orchd_test

import (
	"crypto/ecdh"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/identity"
	"github.com/garamsh/mvmd/lib/machineapi"
	"github.com/garamsh/mvmd/lib/orchapi"
)

// publicKeyPEM is a new X25519 key's public half as openssl pkey -pubout writes it.
func publicKeyPEM(t *testing.T) string {
	t.Helper()
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKIXPublicKey(k.PublicKey())
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

func TestOrch_PublishesTheGatewayKeysTheOperatorAddsAndKeepsOneASecretIsSealedTo(t *testing.T) {
	o := startMachineOrch(t)
	ctx := t.Context()
	alice := o.c.CA.Issue(t, "alice", identity.RoleOperator)
	op := o.c.Client(t, 0, &alice)
	bob := o.c.CA.Issue(t, "bob", identity.RoleReader)
	reader := o.c.Client(t, 0, &bob)

	keys, err := o.garam.GatewayKeys(ctx)
	require.NoError(t, err)
	assert.Empty(t, keys, "no key until the operator adds one")
	_, err = reader.AddGatewayKey(ctx, orchapi.GatewayKeySpec{PEM: publicKeyPEM(t)})
	assert.Equal(t, http.StatusForbidden, status(err), "a reader adds no key")
	_, err = op.AddGatewayKey(ctx, orchapi.GatewayKeySpec{PEM: "not a key"})
	assert.Equal(t, http.StatusUnprocessableEntity, status(err), "a PEM that holds no X25519 public key")

	key, err := op.AddGatewayKey(ctx, orchapi.GatewayKeySpec{PEM: publicKeyPEM(t)})
	require.NoError(t, err)
	listed, err := reader.GatewayKeys(ctx)
	require.NoError(t, err)
	assert.Equal(t, []machineapi.GatewayKey{key}, listed, "a reader lists the keys")
	keys, err = o.garam.GatewayKeys(ctx)
	require.NoError(t, err)
	assert.Equal(t, []machineapi.GatewayKey{key}, keys, "a caller is given the key to seal to")

	req, err := machineapi.SealSecret(key, "garam", "github", machineapi.SecretRequest{Hosts: []string{"api.github.com"}}, []byte("ghp_SEALED_4b1a"), nil)
	require.NoError(t, err)
	_, _, err = o.garam.PutSecret(ctx, "github", req)
	require.NoError(t, err)

	err = op.DeleteGatewayKey(ctx, key.ID)
	assert.Equal(t, http.StatusConflict, status(err), "a secret is sealed to the key")
	var e *orchapi.Error
	require.True(t, errors.As(err, &e))
	assert.Equal(t, orchapi.CodeGatewayKeyInUse, e.Code)
	assert.Equal(t, http.StatusForbidden, status(reader.DeleteGatewayKey(ctx, key.ID)), "a reader deletes no key")

	require.NoError(t, o.garam.DeleteSecret(ctx, "github"))
	require.NoError(t, op.DeleteGatewayKey(ctx, key.ID))
	assert.Equal(t, http.StatusNotFound, status(op.DeleteGatewayKey(ctx, key.ID)), "a key orch no longer holds")
	_, _, err = o.garam.PutSecret(ctx, "github", req)
	refused(t, err, http.StatusUnprocessableEntity, machineapi.CodeInvalid, "a secret sealed to a deleted key")
}
