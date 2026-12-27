package app_test

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/app"
	"github.com/garamsh/mica/daemon/internal/image"
	imagememory "github.com/garamsh/mica/daemon/internal/image/memory"
	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2/runtimeapitest"
)

// The daemon, built through its composition site on the memory Driver and served on its socket,
// passes the runtime API's conformance test over gRPC alone. Its memory Guest runs the programs the
// suite's exec scenario names, by name; its memory Driver's consoles echo; its memory Registry
// holds the images the pull scenarios pull, an OCI one, a Docker v2 schema 2 one and a schema 1
// manifest, which its Cache and Images then hold as one store; its host_directory section names a
// root on this host, below which the host directory scenario's directory is resolved as a real
// node resolves it; its layers section names a directory of two EROFS files and one that does not
// hash to its name, whose filesystem UUIDs its memory Guest finds; and the boot set scenario's files are bytes the memory Driver boots as it
// boots any. e2e/ runs the same suite on Firecracker and Cloud Hypervisor.
func TestConformance_TheDaemonPassesTheRuntimeAPISuite(t *testing.T) {
	cfg := testConfig(t)
	root, share := hostDirectory(t)
	cfg.HostDirectory = &app.HostDirectoryConfig{Root: root, Virtiofsd: "/usr/libexec/virtiofsd"}
	layerDir, layers, corrupt := layerDirectory(t)
	cfg.Layers = &app.LayersConfig{Directory: layerDir}
	cfg.SharedMemory = &app.SharedMemoryConfig{Directory: "/run/mica/shared", MaxBytes: 1 << 30}
	platform := image.Platform{OS: "linux", Architecture: runtime.GOARCH}
	var pull, docker, schema1 image.Reference
	n := startWith(t, cfg, func(a *app.App) {
		pull = a.Substitutes.Registry.Add("registry.example/conformance", imagememory.Image{
			Platform: platform,
			Config:   image.Config{Entrypoint: []string{"/bin/app"}},
			Layers:   []imagememory.Layer{{MediaType: "application/vnd.oci.image.layer.v1.tar", Content: []byte("the layer the conformance test pulls")}},
		})
		docker = a.Substitutes.Registry.Add("registry.example/conformance-docker", imagememory.Image{
			Platform: platform, Docker: true,
			Config: image.Config{Entrypoint: []string{"/bin/app"}},
			Layers: []imagememory.Layer{{MediaType: "application/vnd.docker.image.rootfs.diff.tar", Content: []byte("the layer of a Docker image")}},
		})
		schema1 = a.Substitutes.Registry.AddSchema1("registry.example/conformance-schema1", platform)
	})
	// A pull publishes to the Cache and the catalog lists the Images: the image a pull publishes is
	// provided there with its facts, and one removed there leaves the Cache, as one node's store.
	sub := n.app.Substitutes
	sub.Cache.OnPublish(func(info machine.ImageInfo) {
		sub.Images.Provide(info.Digest)
		sub.Images.SetFacts(info.Digest, info.SizeBytes, info.CreatedAt)
	})
	sub.Images.OnRemove(func(d machine.ImageDigest) {
		if err := sub.Cache.Remove(context.Background(), d); err != nil {
			t.Errorf("remove %s from the Cache: %v", d, err)
		}
	})
	n.app.Substitutes.Images.Provide(digest)
	n.app.Substitutes.Guest.RunsPrograms()
	for _, l := range layers {
		n.app.Substitutes.Guest.Layer(machine.DiskID("layer/"+l.GetDigest()), l.GetFilesystemUuid())
	}
	n.app.Substitutes.Driver.EchoConsoles()
	n.app.Substitutes.Images.SetFacts(digest, 64<<20, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	runtimeapitest.Run(t, runtimeapitest.Config{
		Conn: n.rawConn(t), ImageDigest: digest,
		ImageEnv:         map[string]string{"IMAGE": digest},
		PullImage:        &v1alpha2.ImageRef{Repository: pull.Repository, Digest: string(pull.Digest)},
		PullDockerImage:  &v1alpha2.ImageRef{Repository: docker.Repository, Digest: string(docker.Digest)},
		PullSchema1Image: &v1alpha2.ImageRef{Repository: schema1.Repository, Digest: string(schema1.Digest)},
		HostDirectory:    share,
		BootSet:          &runtimeapitest.BootSetFiles{Kernel: []byte("the conformance kernel"), Initrd: []byte("the conformance initrd")},
		ConsoleEchoes:    true,
		Pods:             true,
		ClaimDirectory:   "/claims/data",
		Layers:           layers,
		CorruptLayer:     corrupt,
	})
}

// hostDirectory makes a host directory root and a directory below it that a node allows a Machine:
// no link in either path, neither writable by its group or others, and the directory owned by a
// user other than root, which a test run as root gives it.
func hostDirectory(t *testing.T) (root, share string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(shortDir(t))
	require.NoError(t, err)
	require.NoError(t, os.Chmod(root, 0o755))
	share = filepath.Join(root, "conformance")
	require.NoError(t, os.Mkdir(share, 0o755))
	if os.Getuid() == 0 {
		require.NoError(t, os.Chown(share, 1000, 1000))
	}
	return root, share
}

// layerDirectory makes a layer directory of two layers, each an EROFS superblock of its own
// filesystem UUID, and a file named by a digest its content does not hash to, all readable by all
// and writable by their owner alone.
func layerDirectory(t *testing.T) (dir string, layers []*v1alpha2.Layer, corrupt string) {
	t.Helper()
	dir = shortDir(t)
	for i, uuid := range []string{"0b8f6a4e-3c1d-4f2a-9e7b-5d6c8a1f2e3d", "7c2e9d1a-5b4f-4e8c-a3d6-2f1b0e9c8d7a"} {
		content := erofs(t, uuid, 8192*(i+1))
		sum := sha256.Sum256(content)
		require.NoError(t, os.WriteFile(filepath.Join(dir, hex.EncodeToString(sum[:])), content, 0o644))
		layers = append(layers, &v1alpha2.Layer{Digest: "sha256:" + hex.EncodeToString(sum[:]), SizeBytes: uint64(len(content)), FilesystemUuid: uuid})
	}
	sum := sha256.Sum256([]byte("another content"))
	require.NoError(t, os.WriteFile(filepath.Join(dir, hex.EncodeToString(sum[:])), erofs(t, "11111111-2222-4333-8444-555555555555", 4096), 0o644))
	return dir, layers, "sha256:" + hex.EncodeToString(sum[:])
}

// erofs is size bytes whose EROFS superblock, 1024 bytes in, has the magic and the filesystem UUID.
func erofs(t *testing.T, uuid string, size int) []byte {
	t.Helper()
	b := make([]byte, size)
	binary.LittleEndian.PutUint32(b[1024:], 0xE0F5E1E2)
	raw, err := hex.DecodeString(strings.ReplaceAll(uuid, "-", ""))
	require.NoError(t, err)
	copy(b[1024+48:], raw)
	return b
}
