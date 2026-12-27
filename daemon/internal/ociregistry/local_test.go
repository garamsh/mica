package ociregistry_test

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/image"
	"github.com/garamsh/mica/daemon/internal/ociregistry"
)

var layerContent = []byte("the layer as the registry holds it")

// localFixture is a registry that serves layerContent, a layer directory, and
// the methods the registry was asked for the blob with.
func localFixture(t *testing.T) (*fakeRegistry, image.Descriptor, string, func() []string) {
	t.Helper()
	origin := newFakeRegistry(t)
	layer := origin.addBlob(layerContent)
	var mu sync.Mutex
	var methods []string
	origin.serveBlob(layer.Digest, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.Method)
		mu.Unlock()
		w.Header().Set("Content-Length", fmt.Sprint(len(layerContent)))
		w.Write(layerContent)
	})
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "blobs", "sha256"), 0o700))
	return origin, layer, dir, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), methods...)
	}
}

func blobPath(dir string, layer image.Descriptor) string {
	return filepath.Join(dir, "blobs", "sha256", strings.TrimPrefix(layer.Digest, "sha256:"))
}

func withDirectory(f *fakeRegistry, dir string) *ociregistry.Registry {
	return ociregistry.New(ociregistry.Options{HTTPClient: f.srv.Client(), LayerDirectory: dir, LayerDirectoryRegistries: []string{f.host()}})
}

func TestLayerDirectory_ALayerItHoldsIsNotFetched(t *testing.T) {
	origin, layer, dir, methods := localFixture(t)
	require.NoError(t, os.WriteFile(blobPath(dir, layer), layerContent, 0o400))

	got, err := readThrough(context.Background(), withDirectory(origin, dir), origin.reference(layer.Digest), layer)

	require.NoError(t, err)
	assert.Equal(t, layerContent, got)
	assert.Equal(t, []string{http.MethodHead}, methods(), "the registry is asked whether it holds the blob, and for none of it")
}

func TestLayerDirectory_ALayerItDoesNotHoldIsFetched(t *testing.T) {
	for name, put := range map[string]func(path string){
		"no file":                func(string) {},
		"a file of another size": func(path string) { require.NoError(t, os.WriteFile(path, []byte("short"), 0o400)) },
		"a symbolic link": func(path string) {
			target := filepath.Join(t.TempDir(), "elsewhere")
			require.NoError(t, os.WriteFile(target, layerContent, 0o400))
			require.NoError(t, os.Symlink(target, path))
		},
	} {
		t.Run(name, func(t *testing.T) {
			origin, layer, dir, methods := localFixture(t)
			put(blobPath(dir, layer))

			got, err := readThrough(context.Background(), withDirectory(origin, dir), origin.reference(layer.Digest), layer)

			require.NoError(t, err)
			assert.Equal(t, layerContent, got)
			assert.Equal(t, []string{http.MethodGet}, methods())
		})
	}
}

func TestLayerDirectory_AChangedLayerIsRefusedAndThenFetched(t *testing.T) {
	origin, layer, dir, _ := localFixture(t)
	changed := []byte(strings.Repeat("x", len(layerContent)))
	require.NoError(t, os.WriteFile(blobPath(dir, layer), changed, 0o400))
	r := withDirectory(origin, dir)

	_, err := readThrough(context.Background(), r, origin.reference(layer.Digest), layer)
	require.ErrorIs(t, err, image.ErrNotFromRegistry)

	got, err := readThrough(image.FromRegistryAlone(context.Background()), r, origin.reference(layer.Digest), layer)
	require.NoError(t, err)
	assert.Equal(t, layerContent, got)
}

func TestLayerDirectory_ALayerTheRegistryWillNotServeIsNotRead(t *testing.T) {
	origin, layer, dir, _ := localFixture(t)
	require.NoError(t, os.WriteFile(blobPath(dir, layer), layerContent, 0o400))
	origin.withAuth(basicAuth, "org", pullSecret)

	body, err := withDirectory(origin, dir).Layer(context.Background(), origin.reference(layer.Digest), layer)

	require.Error(t, err)
	assert.Nil(t, body)
}

// Whether a repository holds a blob is its registry's word, so only a listed
// registry's images are given the node's layers.
func TestLayerDirectory_IsNotReadForARegistryThatIsNotListed(t *testing.T) {
	for name, listed := range map[string][]string{"no list": nil, "another registry": {"registry.example"}} {
		t.Run(name, func(t *testing.T) {
			origin, layer, dir, methods := localFixture(t)
			require.NoError(t, os.WriteFile(blobPath(dir, layer), layerContent, 0o400))
			r := ociregistry.New(ociregistry.Options{HTTPClient: origin.srv.Client(), LayerDirectory: dir, LayerDirectoryRegistries: listed})

			got, err := readThrough(context.Background(), r, origin.reference(layer.Digest), layer)

			require.NoError(t, err)
			assert.Equal(t, layerContent, got)
			assert.Equal(t, []string{http.MethodGet}, methods())
		})
	}
}

// A FIFO in a blob's place is not waited on.
func TestLayerDirectory_AFIFOIsNotRead(t *testing.T) {
	origin, layer, dir, methods := localFixture(t)
	require.NoError(t, syscall.Mkfifo(blobPath(dir, layer), 0o600))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	got, err := readThrough(ctx, withDirectory(origin, dir), origin.reference(layer.Digest), layer)

	require.NoError(t, err)
	assert.Equal(t, layerContent, got)
	assert.Equal(t, []string{http.MethodGet}, methods())
}

func TestLayerDirectory_AReadThatFailsIsMarkedForAFetch(t *testing.T) {
	bad := errors.New("input/output error")

	_, err := ociregistry.FromNode(io.NopCloser(iotest.ErrReader(bad))).Read(make([]byte, 1))

	assert.ErrorIs(t, err, image.ErrNotFromRegistry)
	assert.ErrorIs(t, err, bad)
	_, err = ociregistry.FromNode(io.NopCloser(strings.NewReader(""))).Read(make([]byte, 1))
	assert.Equal(t, io.EOF, err)
}

// The directory and the registries the configuration names are the ones used.
func TestNewFromSources_ReadsTheConfiguredLayerDirectory(t *testing.T) {
	origin, layer, dir, methods := localFixture(t)
	require.NoError(t, os.WriteFile(blobPath(dir, layer), layerContent, 0o400))
	ca := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: origin.srv.Certificate().Raw}), 0o600))
	r, err := ociregistry.NewFromSources(ociregistry.Sources{CAFile: ca, LayerDirectory: dir, LayerDirectoryRegistries: []string{origin.host()}})
	require.NoError(t, err)

	got, err := readThrough(context.Background(), r, origin.reference(layer.Digest), layer)

	require.NoError(t, err)
	assert.Equal(t, layerContent, got)
	assert.Equal(t, []string{http.MethodHead}, methods())
}
