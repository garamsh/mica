package shimapi_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/garamsh/mvmd/lib/shimapi"
	"github.com/garamsh/mvmd/lib/shimapi/shimapifake"
	"github.com/garamsh/mvmd/lib/shimapi/v1alpha1"
)

func dialContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestDial_RoundTrip(t *testing.T) {
	conn, err := shimapi.Dial(dialContext(t), shimapifake.Serve(t, shimapifake.New()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	info, err := v1alpha1.NewShimServiceClient(conn).Info(t.Context(), &v1alpha1.InfoRequest{})
	require.NoError(t, err)
	assert.Equal(t, []string{shimapi.Version}, info.GetApiVersions())
}

func TestDial_RefusesNodeAgentWithoutVersion(t *testing.T) {
	_, err := shimapi.Dial(dialContext(t), shimapifake.Serve(t, shimapifake.NewServing("v1alpha2")))
	require.ErrorIs(t, err, shimapi.ErrVersionNotServed)
}

func TestDial_RefusesMissingSocket(t *testing.T) {
	_, err := shimapi.Dial(dialContext(t), t.TempDir()+"/absent.sock")
	require.Error(t, err)
}

func TestDial_RefusesInvalidRequestBeforeSending(t *testing.T) {
	fake := shimapifake.New()
	conn, err := shimapi.Dial(dialContext(t), shimapifake.Serve(t, fake))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = v1alpha1.NewShimServiceClient(conn).Create(t.Context(), &v1alpha1.CreateRequest{
		ContainerId: "c1", SandboxId: "c1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX,
		Bundle: "relative/bundle", RuntimeHandler: "mvmd-light", Spec: []byte("{}"),
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	_, held := fake.Created("c1")
	assert.False(t, held, "the request never reached the node agent")
}
