package plugin_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
	"time"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/memory"

	libplugin "github.com/garamsh/mvmd/lib/plugin"
	"github.com/garamsh/mvmd/lib/trust"
	"github.com/garamsh/mvmd/lib/workspaceapi"
	"github.com/garamsh/mvmd/mvmctl/internal/plugin"
)

func config() libplugin.Config {
	return libplugin.Config{
		Name: "node", Version: "1.6.3",
		Base:      libplugin.Base{OSID: "debian", OSVersionID: "12", Architecture: "amd64", Image: "r/base@sha256:0000000000000000000000000000000000000000000000000000000000000000"},
		Env:       map[string]string{"NVM_DIR": "/usr/local/share/nvm"},
		Feature:   libplugin.Feature{ID: "node", Version: "1.6.3", Ref: "ghcr.io/devcontainers/features/node:1"},
		Installed: []libplugin.Feature{{ID: "node", Version: "1.6.3", Ref: "ghcr.io/devcontainers/features/node:1"}},
	}
}

func layout(t *testing.T) (string, ocispec.Descriptor) {
	t.Helper()
	dir := t.TempDir()
	usr, etc := filepath.Join(dir, "usr.erofs"), filepath.Join(dir, "etc.erofs")
	require.NoError(t, os.WriteFile(usr, []byte("usr image"), 0o600))
	require.NoError(t, os.WriteFile(etc, []byte("etc image"), 0o600))
	desc, err := plugin.AddToLayout(t.Context(), filepath.Join(dir, "layout"), config(),
		[]plugin.Layer{{MediaType: libplugin.MediaTypeUsrLayer, Path: usr}, {MediaType: libplugin.MediaTypeEtcLayer, Path: etc}})
	require.NoError(t, err)
	return filepath.Join(dir, "layout"), desc
}

func TestAddToLayout_WritesThePluginManifestTaggedByBase(t *testing.T) {
	dir, desc := layout(t)
	require.FileExists(t, filepath.Join(dir, "index.json"))
	raw, err := os.ReadFile(filepath.Join(dir, "blobs", "sha256", desc.Digest.Encoded()))
	require.NoError(t, err)
	var m ocispec.Manifest
	require.NoError(t, json.Unmarshal(raw, &m))
	assert.Equal(t, libplugin.ArtifactType, m.ArtifactType)
	assert.Equal(t, libplugin.MediaTypeConfig, m.Config.MediaType)
	require.Len(t, m.Layers, 2)
	assert.Equal(t, libplugin.MediaTypeUsrLayer, m.Layers[0].MediaType)
	assert.Equal(t, libplugin.MediaTypeEtcLayer, m.Layers[1].MediaType)
	assert.Equal(t, "1.6.3-debian-12-amd64", m.Annotations[ocispec.AnnotationRefName])
	cfg, err := os.ReadFile(filepath.Join(dir, "blobs", "sha256", m.Config.Digest.Encoded()))
	require.NoError(t, err)
	var c libplugin.Config
	require.NoError(t, json.Unmarshal(cfg, &c))
	assert.Equal(t, config(), c)
}

func privateKey(t *testing.T) ([]byte, []byte) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(k)
	require.NoError(t, err)
	pub, err := x509.MarshalPKIXPublicKey(k.Public())
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pub})
}

func TestPush_CopiesEachTagAndSignsItForLibTrust(t *testing.T) {
	dir, desc := layout(t)
	priv, pub := privateKey(t)
	key, err := plugin.LoadKey(priv)
	require.NoError(t, err)
	target := memory.New()
	pushed, err := plugin.Push(t.Context(), dir, target, key)
	require.NoError(t, err)
	require.Len(t, pushed, 1)
	assert.Equal(t, plugin.Pushed{Tag: "1.6.3-debian-12-amd64", Digest: desc.Digest.String(), Signature: pushed[0].Signature}, pushed[0])
	got, err := target.Resolve(t.Context(), "1.6.3-debian-12-amd64")
	require.NoError(t, err)
	assert.Equal(t, desc.Digest, got.Digest)

	referrers, err := target.Predecessors(t.Context(), desc)
	require.NoError(t, err)
	require.Len(t, referrers, 1)
	sigDesc := referrers[0]
	assert.Equal(t, pushed[0].Signature, sigDesc.Digest.String())
	var sm ocispec.Manifest
	raw, err := content.FetchAll(t.Context(), target, sigDesc)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &sm))
	require.NotNil(t, sm.Subject)
	assert.Equal(t, desc.Digest, sm.Subject.Digest)
	assert.Equal(t, trust.MediaTypeSigstoreBundle, sm.ArtifactType)
	bundle, err := content.FetchAll(t.Context(), target, sm.Layers[0])
	require.NoError(t, err)

	policy, err := trust.NewPolicy(workspaceapi.TrustPolicySpec{Cosign: workspaceapi.CosignTrust{PublicKeys: []string{string(pub)}}, RequireSignature: true})
	require.NoError(t, err)
	subject, err := trust.ParseDigest(desc.Digest.String())
	require.NoError(t, err)
	v := policy.Verify(subject, []trust.Signature{{MediaType: trust.MediaTypeSigstoreBundle, Content: bundle}}, time.Now())
	assert.Equal(t, trust.Verified, v.Outcome, "%v", v.Reason)
	assert.True(t, v.Allowed)
}

func TestPush_WithoutAKeyPushesNoSignature(t *testing.T) {
	dir, _ := layout(t)
	pushed, err := plugin.Push(t.Context(), dir, memory.New(), nil)
	require.NoError(t, err)
	assert.Empty(t, pushed[0].Signature)
}
