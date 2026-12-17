package app_test

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/garamsh/mvmd/daemon/internal/app"
	"github.com/garamsh/mvmd/daemon/internal/image"
	imagememory "github.com/garamsh/mvmd/daemon/internal/image/memory"
	"github.com/garamsh/mvmd/daemon/internal/machine"
	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2/runtimeapitest"
)

// The daemon, built through its composition site on the memory Driver and served on its socket,
// passes the runtime API's conformance test over gRPC alone. Its memory Guest runs the programs the
// suite's exec scenario names, by name; its memory Driver's consoles echo; its memory Registry
// holds the image the pull scenario pulls, which its Cache and Images then hold as one store; and the boot set scenario's files are bytes the memory
// Driver boots as it boots any. e2e/ runs the same suite on Firecracker and Cloud Hypervisor.
func TestConformance_TheDaemonPassesTheRuntimeAPISuite(t *testing.T) {
	var pull image.Reference
	n := startWith(t, testConfig(t), func(a *app.App) {
		pull = a.Substitutes.Registry.Add("registry.example/conformance", imagememory.Image{
			Platform: image.Platform{OS: "linux", Architecture: runtime.GOARCH},
			Config:   image.Config{Entrypoint: []string{"/bin/app"}},
			Layers:   []imagememory.Layer{{MediaType: "application/vnd.oci.image.layer.v1.tar", Content: []byte("the layer the conformance test pulls")}},
		})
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
	n.app.Substitutes.Driver.EchoConsoles()
	n.app.Substitutes.Images.SetFacts(digest, 64<<20, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	runtimeapitest.Run(t, runtimeapitest.Config{
		Conn: n.rawConn(t), ImageDigest: digest,
		PullImage:     &v1alpha2.ImageRef{Repository: pull.Repository, Digest: string(pull.Digest)},
		BootSet:       &runtimeapitest.BootSetFiles{Kernel: []byte("the conformance kernel"), Initrd: []byte("the conformance initrd")},
		ConsoleEchoes: true,
	})
}
