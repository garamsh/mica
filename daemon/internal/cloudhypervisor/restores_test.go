package cloudhypervisor_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/cloudhypervisor"
	"github.com/garamsh/mica/daemon/internal/vmmconfig"
)

// A restore of a snapshot an earlier VMM saved runs that VMM's binary and takes
// only that version from the process it started (ADR 0234).
func TestRestore_RunsAndChecksTheVMMOfTheSnapshotsVersion(t *testing.T) {
	n := newNode(t)
	binary := filepath.Join(filepath.Dir(n.cfg.Binary), "cloud-hypervisor-earlier")
	require.NoError(t, os.WriteFile(binary, []byte("an earlier binary"), 0o644))
	cfg := n.cfg
	cfg.Restores = []vmmconfig.Executable{{Version: "54.0", Binary: binary, SHA256: sum([]byte("an earlier binary"))}}
	d, err := cloudhypervisor.New(cfg)
	require.NoError(t, err)

	spec := n.restoreSpec("tap-m2")
	spec.VMMVersion = "54.0"
	p, err := d.DescribeRestore(context.Background(), "m2", spec, snapshotFiles())
	require.NoError(t, err)
	assert.Equal(t, binary, p.Executable)
	assert.Equal(t, sum([]byte("an earlier binary")), p.ExecutableSHA256)

	answering := cloudhypervisor.Version
	f := &fakeAPI{answer: func(r request) (int, string) {
		switch r.Path {
		case "/vmm.ping":
			return http.StatusOK, `{"version":"v` + answering + `","pid":7}`
		case "/vm.info":
			return http.StatusOK, `{"config":{},"state":"Paused"}`
		}
		return http.StatusNoContent, ""
	}}
	f.listen(t, n.apiSocket())
	require.ErrorContains(t, d.Restore(context.Background(), "m2", spec), "not 54.0", "the Driver's own version is not the snapshot's")
	answering = "54.0"
	require.NoError(t, d.Restore(context.Background(), "m2", spec))
}
