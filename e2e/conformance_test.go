//go:build e2e_real

package e2e_test

import (
	"context"
	"net"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2/runtimeapitest"
)

// The built daemon, on the Driver the run selects, passes the runtime API's conformance test,
// sent over its socket through a connection that checks nothing on the client's side, so what the
// scenarios send to be refused reaches the daemon. The image's /bin/entry (testdata/entry) is the
// programs the exec scenario runs. `make test-e2e` runs it once per Driver.
func TestE2E_RuntimeAPIConformance(t *testing.T) {
	n := startNode(t)
	image := n.pullBootable(t, "conformance")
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
	kernel, err := os.ReadFile(os.Getenv(envKernel))
	require.NoError(t, err)
	runtimeapitest.Run(t, runtimeapitest.Config{
		Conn: conn, ImageDigest: image.Digest, ExecPrefix: []string{"/bin/entry"},
		PullImage: &v1alpha2.ImageRef{Repository: pull.Repository, Digest: pull.Digest},
		BootSet:   &runtimeapitest.BootSetFiles{Kernel: kernel, Initrd: osFormInitrd(t)},
	})
}
