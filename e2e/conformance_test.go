//go:build e2e_real

package e2e_test

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2/runtimeapitest"
)

// virtiofsd is where the host's virtiofsd is, which a Cloud Hypervisor node's host_directory
// section names.
const virtiofsd = "/usr/libexec/virtiofsd"

// The built daemon, on the Driver the run selects, passes the runtime API's conformance test,
// sent over its socket through a connection that checks nothing on the client's side, so what the
// scenarios send to be refused reaches the daemon. The image's /bin/entry (testdata/entry) is the
// programs the exec scenarios run, and its config sets one variable. A Cloud Hypervisor node has a
// host_directory section whose root holds the directory the host directory scenario shares; a
// Firecracker node has none, and the scenario checks the refusal. Each shares memory with its
// guests, where its VMM is of a version that is given any. `make test-e2e` runs it once per Driver.
func TestE2E_RuntimeAPIConformance(t *testing.T) {
	var share string
	options := []nodeOption{func(n *node, config map[string]any) {
		config["shared_memory"] = map[string]any{"directory": filepath.Join(n.work, "shared-memory"), "max_bytes": 256 << 20}
	}}
	if driver.driver == "cloud-hypervisor" {
		require.FileExists(t, virtiofsd, "a Cloud Hypervisor node shares a host directory through the host's virtiofsd")
		options = append(options, func(n *node, config map[string]any) {
			root := filepath.Join(n.work, "share-root")
			require.NoError(t, os.Mkdir(root, 0o755))
			share = filepath.Join(root, "conformance")
			require.NoError(t, os.Mkdir(share, 0o755))
			require.NoError(t, os.Chown(share, 1000, 1000))
			config["host_directory"] = map[string]any{"root": root, "virtiofsd": virtiofsd}
		})
	}
	n := startNodeWith(t, options...)
	program, err := entryProgram()
	require.NoError(t, err)
	image := n.registry.publishImage("conformance", imageConfig{Entrypoint: []string{"/bin/entry"}, Env: []string{"CONF_IMAGE=from-image"}},
		layer(dir("bin"), executable("bin/entry", string(program)), dir("tmp")))
	pullCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	_, err = n.client.PullImage(pullCtx, &v1alpha2.PullImageRequest{Image: &v1alpha2.ImageRef{Repository: image.Repository, Digest: image.Digest}})
	require.NoError(t, err, "pull the conformance image")
	conn, err := grpc.NewClient("passthrough:///"+n.socket,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", addr)
		}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	// An image the node has not pulled, published to the fixture registry, for the pull scenario;
	// the node's pinned kernel and the OS-form initrd whose init runs until the Machine stops, for
	// the boot set scenario. The guest's console is not asked to echo.
	pull := n.registry.publish("conformance-pull", []string{"/bin/hello"}, layer(dir("srv")))
	docker := n.registry.publishImage("conformance-docker", imageConfig{Entrypoint: []string{"/bin/hello"}, Docker: true}, layer(dir("opt")))
	schema1 := n.registry.publishSchema1("conformance-schema1", layer(dir("var")))
	kernel, err := os.ReadFile(os.Getenv(envKernel))
	require.NoError(t, err)
	runtimeapitest.Run(t, runtimeapitest.Config{
		Conn: conn, ImageDigest: image.Digest, ExecPrefix: []string{"/bin/entry"},
		ImageEnv:         map[string]string{"CONF_IMAGE": "from-image"},
		PullImage:        &v1alpha2.ImageRef{Repository: pull.Repository, Digest: pull.Digest},
		PullDockerImage:  &v1alpha2.ImageRef{Repository: docker.Repository, Digest: docker.Digest},
		PullSchema1Image: &v1alpha2.ImageRef{Repository: schema1.Repository, Digest: schema1.Digest},
		HostDirectory:    share,
		BootSet:          &runtimeapitest.BootSetFiles{Kernel: kernel, Initrd: osFormInitrd(t)},
	})
	t.Run("Claims", func(t *testing.T) {
		claim := newClaim(t, n, "conformance", 96<<20)
		runtimeapitest.Claims(t, runtimeapitest.Config{
			Conn: conn, ImageDigest: image.Digest, ExecPrefix: []string{"/bin/entry"},
			Pods: true, ClaimDirectory: claim.publish(t, "conformance"),
		})
	})
}
