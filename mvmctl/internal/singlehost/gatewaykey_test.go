package singlehost_test

import (
	"crypto/ecdh"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/sealed"
	"github.com/garamsh/mvmd/mvmctl/internal/singlehost"
)

// x25519PEM is a new X25519 private key in PKCS #8 PEM, as openssl genpkey writes it.
func x25519PEM(t *testing.T) (string, *ecdh.PrivateKey) {
	t.Helper()
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(k)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), k
}

func TestSetup_MakesTheGatewayKeyAndGivesTheCallerItsPublicHalf(t *testing.T) {
	h := newHost(t)
	out, log, err := h.setup()
	require.NoError(t, err, log)

	key, err := sealed.ParsePrivateKey([]byte(h.read(singlehost.GatewayKey)))
	require.NoError(t, err, "the gateway key is an X25519 private key in PKCS #8 PEM, as mvm-egress reads one")
	info, err := os.Stat(h.path(singlehost.GatewayKey))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	assert.Contains(t, h.ran("install"), []string{"-d", "-o", "root", "-g", "mvm-egress", "-m", "0750", h.path(singlehost.GatewayKeysDir)},
		"the key directory is root's, so mvm-egress reads it and swaps none of its entries")
	assert.Contains(t, h.ran("chown"), []string{"mvm-egress:mvm-egress", h.path(singlehost.GatewayKey)}, "the key is mvm-egress's, as it takes one")
	assert.Equal(t, "# Written by mvmctl setup single-host (ADR 0089), which replaces this file each time it runs.\n"+
		"MVM_EGRESS_ARGS=--keys=/etc/mvmd/egress-keys\n", h.read(singlehost.EgressEnv))

	pub, err := sealed.ParsePublicKey([]byte(h.read(out.Caller.GatewayKey)))
	require.NoError(t, err, "the caller's file is the public half, PEM as openssl pkey -pubout writes it")
	assert.Equal(t, key.PublicKey().Bytes(), pub)
	assert.Equal(t, filepath.Join(singlehost.CallersDir, "garam", "gateway-key.pem"), out.Caller.GatewayKey)
	assert.Contains(t, log, "made the gateway key /etc/mvmd/egress-keys/single-host.pem, ID "+sealed.KeyID(pub))

	private := strings.TrimSpace(strings.Split(h.read(singlehost.GatewayKey), "\n")[1])
	assert.NotContains(t, log, private, "the private key is in no log line")
	entries, err := os.ReadDir(h.path(filepath.Join(singlehost.CallersDir, "garam")))
	require.NoError(t, err)
	for _, e := range entries {
		assert.NotContains(t, h.read(filepath.Join(singlehost.CallersDir, "garam", e.Name())), private, "nor in the caller's %s", e.Name())
	}
}

func TestSetup_KeepsAGatewayKeyThatIsThere(t *testing.T) {
	h := newHost(t)
	kept, key := x25519PEM(t)
	h.write(singlehost.GatewayKey, kept, 0o644)

	out, log, err := h.setup()
	require.NoError(t, err, log)
	assert.Equal(t, kept, h.read(singlehost.GatewayKey), "the key is kept")
	info, err := os.Stat(h.path(singlehost.GatewayKey))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "and given the mode mvm-egress takes a key file with")
	pub, err := sealed.ParsePublicKey([]byte(h.read(out.Caller.GatewayKey)))
	require.NoError(t, err)
	assert.Equal(t, key.PublicKey().Bytes(), pub, "the caller is given the kept key's public half")
	assert.Contains(t, log, "kept the gateway key /etc/mvmd/egress-keys/single-host.pem, ID "+sealed.KeyID(pub))
}

func TestSetup_RefusesAGatewayKeyFileThatIsNoX25519Key(t *testing.T) {
	for name, place := range map[string]func(h *host){
		"no key": func(h *host) { h.write(singlehost.GatewayKey, "the operator's notes\n", 0o600) },
		"a link": func(h *host) {
			kept, _ := x25519PEM(t)
			h.write("/root/elsewhere.pem", kept, 0o600)
			require.NoError(t, os.Symlink(h.path("/root/elsewhere.pem"), h.path(singlehost.GatewayKey)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			require.NoError(t, os.MkdirAll(h.path(singlehost.GatewayKeysDir), 0o750))
			place(h)
			before, err := os.Readlink(h.path(singlehost.GatewayKey))
			if err != nil {
				before = h.read(singlehost.GatewayKey)
			}

			_, _, err = h.setup()
			require.ErrorContains(t, err, "/etc/mvmd/egress-keys/single-host.pem")
			require.ErrorContains(t, err, "move it away and run this again")
			after, lerr := os.Readlink(h.path(singlehost.GatewayKey))
			if lerr != nil {
				after = h.read(singlehost.GatewayKey)
			}
			assert.Equal(t, before, after, "the file is left as it was")
			assert.Empty(t, h.calls, "nothing is made or started before the key is setup's")
			assert.False(t, h.exists(singlehost.Dir), "root's person file is not made")
		})
	}
}
