package app_test

import (
	"bytes"
	"context"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/daemon/internal/app"
	"github.com/garamsh/mvmd/daemon/internal/image"
	imagememory "github.com/garamsh/mvmd/daemon/internal/image/memory"
	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// The credentials a Pull image call brings are the pull's alone: a registry that asks for them
// refuses the call without them and with them under another registry's name, and nothing the node
// logs or keeps holds one afterwards.
func TestPullImage_RegistryCredentialsReachThePullAndAreKeptNowhere(t *testing.T) {
	const secret = "org-pull-secret-4be2"
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	cfg := testConfig(t)
	var ref image.Reference
	n := startWith(t, cfg, func(a *app.App) {
		ref = a.Substitutes.Registry.Add("registry.example/org/private", imagememory.Image{
			Platform: image.Platform{OS: "linux", Architecture: runtime.GOARCH},
			Config:   image.Config{Entrypoint: []string{"/bin/app"}},
			Layers:   []imagememory.Layer{{MediaType: "application/vnd.oci.image.layer.v1.tar", Content: []byte("a private layer")}},
		})
		a.Substitutes.Registry.RequireCredential("registry.example", image.RegistryCredential{Username: "org", Password: secret})
	})
	ctx := context.Background()
	pull := func(creds map[string]*v1alpha2.RegistryCredential) error {
		_, err := n.client.PullImage(ctx, &v1alpha2.PullImageRequest{
			Image:               &v1alpha2.ImageRef{Repository: ref.Repository, Digest: string(ref.Digest)},
			RegistryCredentials: creds,
		})
		return err
	}

	err := pull(nil)
	require.Error(t, err, "without credentials the registry refuses")
	assert.Contains(t, err.Error(), "basic credential not found")
	require.Error(t, pull(map[string]*v1alpha2.RegistryCredential{"other.example": {Username: "org", Password: secret}}),
		"credentials for another registry are not used")
	err = pull(map[string]*v1alpha2.RegistryCredential{"registry.example": {Username: "org", Password: "wrong"}})
	require.Error(t, err, "a wrong password is refused")
	assert.NotContains(t, err.Error(), "wrong", "a refusal does not repeat a password")
	require.NoError(t, pull(map[string]*v1alpha2.RegistryCredential{"registry.example": {Username: "org", Password: secret}}),
		"with the registry's credentials the pull succeeds")
	err = pull(nil)
	require.Error(t, err, "the image is on the node, and a pull without credentials is still refused: the registry is asked")
	assert.Contains(t, err.Error(), "basic credential not found")
	require.NoError(t, pull(map[string]*v1alpha2.RegistryCredential{"registry.example": {Username: "org", Password: secret}}),
		"the credentials it came with need no check")

	n.shutdown(t)
	slog.Info("control")
	assert.Contains(t, logs.String(), "control", "control: the capture records a line")
	assert.NotContains(t, logs.String(), secret, "no log line holds a credential")
	var files int
	require.NoError(t, filepath.WalkDir(filepath.Dir(cfg.StateDir), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		files++
		content, err := os.ReadFile(path)
		if err == nil {
			assert.NotContains(t, string(content), secret, "%s holds a credential", path)
		}
		return nil
	}))
	assert.Positive(t, files, "control: the state directory holds files")
}
