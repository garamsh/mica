package app_test

import (
	"testing"
	"time"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2/runtimeapitest"
)

// The daemon, built through its composition site on the memory Driver and served on its socket,
// passes the runtime API's conformance test over gRPC alone. Its memory Guest runs the programs the
// suite's exec scenario names, by name. e2e/ runs the same suite on Firecracker and Cloud
// Hypervisor.
func TestConformance_TheDaemonPassesTheRuntimeAPISuite(t *testing.T) {
	n := start(t, testConfig(t))
	n.app.Substitutes.Images.Provide(digest)
	n.app.Substitutes.Guest.RunsPrograms()
	n.app.Substitutes.Images.SetFacts(digest, 64<<20, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	runtimeapitest.Run(t, runtimeapitest.Config{Conn: n.rawConn(t), ImageDigest: digest})
}
