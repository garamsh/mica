package ociimage_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/tooling/packages/internal/ociimage"
)

var created = time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)

func tree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "manifest.yaml"), []byte("version: v1alpha1\n"), 0o644))
	bin := filepath.Join(root, "rootfs", "usr", "local", "bin")
	require.NoError(t, os.MkdirAll(bin, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(bin, "containerd-shim-mvmd-v2"), []byte("\x7fELF"), 0o755))
	return root
}

// readTar answers each regular file of a tar by name, and the headers in order.
func readTar(t *testing.T, data []byte) (map[string][]byte, []*tar.Header) {
	t.Helper()
	files := map[string][]byte{}
	var headers []*tar.Header
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return files, headers
		}
		require.NoError(t, err)
		headers = append(headers, hdr)
		if hdr.Typeflag == tar.TypeReg {
			b, err := io.ReadAll(tr)
			require.NoError(t, err)
			files[hdr.Name] = b
		}
	}
}

func blob(t *testing.T, files map[string][]byte, d ociimage.Descriptor) []byte {
	t.Helper()
	b, ok := files["blobs/sha256/"+d.Digest[len("sha256:"):]]
	require.True(t, ok, "blob %s", d.Digest)
	sum := sha256.Sum256(b)
	require.Equal(t, d.Digest, "sha256:"+hex.EncodeToString(sum[:]))
	require.Equal(t, d.Size, int64(len(b)))
	return b
}

func TestWrite_LayoutNamesEachBlobByItsDigest(t *testing.T) {
	var out bytes.Buffer
	desc, err := ociimage.Write(&out, ociimage.Image{Root: tree(t), Ref: "v0.1.0", Created: created, OS: "linux", Architecture: "amd64"})
	require.NoError(t, err)
	files, _ := readTar(t, out.Bytes())
	assert.JSONEq(t, `{"imageLayoutVersion":"1.0.0"}`, string(files["oci-layout"]))

	var idx struct {
		Manifests []ociimage.Descriptor `json:"manifests"`
	}
	require.NoError(t, json.Unmarshal(files["index.json"], &idx))
	require.Len(t, idx.Manifests, 1)
	assert.Equal(t, "v0.1.0", idx.Manifests[0].Annotations[ociimage.RefNameAnnotation])
	assert.Equal(t, desc.Digest, idx.Manifests[0].Digest)

	var man struct {
		Config ociimage.Descriptor   `json:"config"`
		Layers []ociimage.Descriptor `json:"layers"`
	}
	require.NoError(t, json.Unmarshal(blob(t, files, idx.Manifests[0]), &man))
	assert.Equal(t, ociimage.MediaTypeConfig, man.Config.MediaType)
	require.Len(t, man.Layers, 1)
	assert.Equal(t, ociimage.MediaTypeLayer, man.Layers[0].MediaType)

	var cfg struct {
		OS, Architecture string
		RootFS           struct {
			DiffIDs []string `json:"diff_ids"`
		} `json:"rootfs"`
	}
	require.NoError(t, json.Unmarshal(blob(t, files, man.Config), &cfg))
	assert.Equal(t, "linux", cfg.OS)
	assert.Equal(t, "amd64", cfg.Architecture)

	zr, err := gzip.NewReader(bytes.NewReader(blob(t, files, man.Layers[0])))
	require.NoError(t, err)
	layerTar, err := io.ReadAll(zr)
	require.NoError(t, err)
	sum := sha256.Sum256(layerTar)
	assert.Equal(t, []string{"sha256:" + hex.EncodeToString(sum[:])}, cfg.RootFS.DiffIDs)

	layerFiles, headers := readTar(t, layerTar)
	var names []string
	for _, h := range headers {
		names = append(names, h.Name)
		assert.Zero(t, h.Uid)
		assert.Zero(t, h.Gid)
		assert.True(t, h.ModTime.Equal(created), "%s is dated %v", h.Name, h.ModTime)
	}
	assert.Equal(t, []string{
		"manifest.yaml", "rootfs/", "rootfs/usr/", "rootfs/usr/local/", "rootfs/usr/local/bin/",
		"rootfs/usr/local/bin/containerd-shim-mvmd-v2",
	}, names)
	assert.Equal(t, int64(0o755), headers[len(headers)-1].Mode)
	assert.Equal(t, []byte("\x7fELF"), layerFiles["rootfs/usr/local/bin/containerd-shim-mvmd-v2"])
}

func TestWrite_SameTreeSameBytes(t *testing.T) {
	root := tree(t)
	var a, b bytes.Buffer
	img := ociimage.Image{Root: root, Ref: "v0.1.0", Created: created, OS: "linux", Architecture: "amd64"}
	_, err := ociimage.Write(&a, img)
	require.NoError(t, err)
	// The files' own times differ between the two writes; the image does not.
	later := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(filepath.Join(root, "manifest.yaml"), later, later))
	_, err = ociimage.Write(&b, img)
	require.NoError(t, err)
	assert.Equal(t, a.Bytes(), b.Bytes())
}

func TestWrite_RefusesASpecialFile(t *testing.T) {
	root := tree(t)
	img := ociimage.Image{Root: root, Ref: "v0.1.0", Created: created, OS: "linux", Architecture: "amd64"}
	// Control: the tree as made is accepted.
	_, err := ociimage.Write(io.Discard, img)
	require.NoError(t, err)

	require.NoError(t, syscall.Mkfifo(filepath.Join(root, "fifo"), 0o600))
	_, err = ociimage.Write(io.Discard, img)
	assert.ErrorContains(t, err, "neither a directory, a regular file nor a symbolic link")
}
