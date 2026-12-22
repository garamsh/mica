package api_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

	"github.com/garamsh/mica/daemon/internal/machine/memory"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// Create Machine takes a host directory; a node that allows none refuses it as
// FAILED_PRECONDITION and one that does reports the resolved path and owner
// (ADR 0110).
func TestCreateMachine_HostDirectory(t *testing.T) {
	ctx := context.Background()
	srv, _ := limitedServer(memory.NewSnapshotStore(), 4)
	req := createRequest("shared", 1, 0)
	req.HostDirectory = &v1alpha2.HostDirectory{Path: "/srv/share/a", MountPath: "/work"}
	_, err := srv.CreateMachine(ctx, req)
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, grpcstatus.Code(err))
}
