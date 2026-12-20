package ociregistry_test

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/daemon/internal/image"
	"github.com/garamsh/mvmd/daemon/internal/ociregistry"
)

const pullSecret = "pull-secret-9c1d"

func TestPullCredentials_ARegistryThatAsksIsGivenTheOnesTheCallBrought(t *testing.T) {
	f := newFakeRegistry(t)
	d, _ := f.imageOf(`{}`, []byte("x"))
	f.withAuth(basicAuth, "org", pullSecret)
	ref := f.reference(d)
	manifest := func(ctx context.Context, r *ociregistry.Registry) error {
		_, err := r.Manifest(ctx, ref, amd64)
		return err
	}
	brought := func(host string, c image.RegistryCredential) context.Context {
		return image.WithRegistryCredentials(context.Background(), image.RegistryCredentials{host: c})
	}
	right := image.RegistryCredential{Username: "org", Password: pullSecret}

	t.Run("without credentials the pull fails", func(t *testing.T) {
		require.Error(t, manifest(context.Background(), f.registry(nil)))
	})
	t.Run("with them it succeeds", func(t *testing.T) {
		require.NoError(t, manifest(brought(f.host(), right), f.registry(nil)))
	})
	t.Run("a wrong password fails and is not in the error", func(t *testing.T) {
		err := manifest(brought(f.host(), image.RegistryCredential{Username: "org", Password: "wrong-" + pullSecret}), f.registry(nil))
		require.Error(t, err)
		assert.NotContains(t, err.Error(), pullSecret)
	})
	t.Run("the host is matched whole: another host, another port or a prefix gets none", func(t *testing.T) {
		for _, key := range []string{"other.example", f.host() + "0", "127.0.0.1", "localhost:" + portOf(f.host())} {
			require.Error(t, manifest(brought(key, right), f.registry(nil)), key)
		}
		before, carried := len(f.seen()), f.authorizedRequests()
		require.Error(t, manifest(brought("other.example", right), f.registry(nil)))
		assert.NotEmpty(t, f.seen()[before:], "control: the registry was reached")
		assert.Equal(t, carried, f.authorizedRequests(), "no request carried a credential")
	})
	t.Run("the host's case does not matter", func(t *testing.T) {
		require.NoError(t, manifest(brought(upper(f.host()), right), f.registry(nil)))
	})
	t.Run("it replaces the node's own credential for that registry, which stays for the others", func(t *testing.T) {
		node := func(string) ociregistry.Credential {
			return ociregistry.Credential{Username: "org", Password: "node-password"}
		}
		require.Error(t, manifest(context.Background(), f.registry(node)), "control: the node's credential is refused here")
		require.NoError(t, manifest(brought(f.host(), right), f.registry(node)))

		g := newFakeRegistry(t)
		gd, _ := g.imageOf(`{}`, []byte("y"))
		g.withAuth(basicAuth, "org", "node-password")
		_, err := g.registry(node).Manifest(brought("other.example", right), g.reference(gd), amd64)
		require.NoError(t, err, "a credential brought for another registry leaves the node's own in use")
	})
}

func TestPullCredentials_AreInNoLogLine(t *testing.T) {
	f := newFakeRegistry(t)
	d, _ := f.imageOf(`{}`, []byte("x"))
	f.withAuth(basicAuth, "org", pullSecret)

	var out bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	creds := image.RegistryCredentials{f.host(): {Username: "org", Password: pullSecret}}
	ctx := image.WithRegistryCredentials(context.Background(), creds)
	_, err := f.registry(nil).Manifest(ctx, f.reference(d), amd64)
	require.NoError(t, err)
	slog.Info("pull", "credentials", creds)
	assert.Contains(t, out.String(), "pull", "control: the log was written")
	assert.NotContains(t, out.String(), pullSecret)
}

// A token made from one pull's credentials is that pull's alone: a later call that brings none
// does not present it, and a pull's own calls share one.
func TestPullCredentials_ATokenMadeFromThemIsNotPresentedForAnotherPull(t *testing.T) {
	f := newFakeRegistry(t)
	d, _ := f.imageOf(`{}`, []byte("x"))
	f.withAuth(bearerAuth, "org", pullSecret)
	ref := f.reference(d)
	r := f.registry(nil)
	brought := func() context.Context {
		return image.WithRegistryCredentials(context.Background(), image.RegistryCredentials{f.host(): {Username: "org", Password: pullSecret}})
	}

	ctx := brought()
	_, err := r.Manifest(ctx, ref, amd64)
	require.NoError(t, err)
	_, err = r.Manifest(ctx, ref, amd64)
	require.NoError(t, err)
	assert.Equal(t, 1, f.tokensIssued(), "a pull's calls share the token its credentials made")

	_, err = r.Manifest(context.Background(), ref, amd64)
	require.Error(t, err, "a pull with no credentials does not read with a token another pull's made")
	assert.Equal(t, 1, f.tokensIssued())

	_, err = r.Manifest(brought(), ref, amd64)
	require.NoError(t, err)
	assert.Equal(t, 2, f.tokensIssued(), "another pull with the credentials gets a token of its own")
}

func TestPullCredentials_CheckAsksForTheManifestWithThem(t *testing.T) {
	f := newFakeRegistry(t)
	d, _ := f.imageOf(`{}`, []byte("x"))
	f.withAuth(basicAuth, "org", pullSecret)
	ref := f.reference(d)
	r := f.registry(nil)

	require.Error(t, r.Check(context.Background(), ref))
	ctx := image.WithRegistryCredentials(context.Background(), image.RegistryCredentials{f.host(): {Username: "org", Password: pullSecret}})
	require.NoError(t, r.Check(ctx, ref))
	missing := ref
	missing.Digest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	require.Error(t, r.Check(ctx, missing), "a digest the registry does not hold fails")
}
