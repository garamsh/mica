package app_test

import (
	"context"
	"io"
	"io/fs"
	"net"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/app"
	"github.com/garamsh/mica/lib/runtimeapi/handover"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// A client of the runtime API gets a connection to a program of the guest as a descriptor, for the
// ticket the call answered, on a socket with the runtime API's own mode and group.
func TestGuestPort_ItsConnectionAndTheMemoryAreGivenOnTheSecondSocketForATicket(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	cfg.Socket.Mode = "0640"
	cfg.SharedMemory = &app.SharedMemoryConfig{Directory: "/run/mica/shared", MaxBytes: 1 << 30}
	var gid int
	cfg.Socket.Group, gid = otherGroup(t)
	n := start(t, cfg)
	beside := handover.Socket(cfg.Socket.Path)
	info, err := os.Lstat(beside)
	require.NoError(t, err)
	assert.Equal(t, fs.ModeSocket|0o640, info.Mode())
	assert.Equal(t, uint32(gid), info.Sys().(*syscall.Stat_t).Gid)

	n.app.Substitutes.Images.Provide(digest)
	renew(t, n, 1)
	_, err = n.client.CreateMachine(ctx, create("m"))
	require.NoError(t, err)
	_, err = n.client.StartMachine(ctx, &v1alpha2.StartMachineRequest{MachineId: "m"})
	require.NoError(t, err)
	n.app.Substitutes.Driver.ServeGuestSocket("m", 5000, func(c net.Conn) {
		defer c.Close()
		_, _ = io.Copy(c, c)
	})
	resp, err := n.client.ConnectGuestPort(ctx, &v1alpha2.ConnectGuestPortRequest{MachineId: "m", Port: 5000})
	require.NoError(t, err)
	assert.NotEmpty(t, resp.GetRun())
	f, err := handover.Receive(ctx, beside, resp.GetTicket())
	require.NoError(t, err)
	defer f.Close()
	conn, err := net.FileConn(f)
	require.NoError(t, err)
	defer conn.Close()
	_, err = io.WriteString(conn, "a frame")
	require.NoError(t, err)
	require.NoError(t, conn.(*net.UnixConn).CloseWrite())
	back, err := io.ReadAll(conn)
	require.NoError(t, err)
	assert.Equal(t, "a frame", string(back))

	node, err := n.client.GetRuntimeInfo(ctx, &v1alpha2.GetRuntimeInfoRequest{})
	require.NoError(t, err)
	assert.Contains(t, node.GetDrivers()[0].GetCapabilities(), v1alpha2.Capability_CAPABILITY_SHARED_MEMORY)
	_, err = n.client.AttachSharedMemory(ctx, &v1alpha2.AttachSharedMemoryRequest{MachineId: "m", SizeBytes: 1 << 20})
	require.NoError(t, err)
	opened, err := n.client.OpenSharedMemory(ctx, &v1alpha2.OpenSharedMemoryRequest{MachineId: "m"})
	require.NoError(t, err)
	assert.EqualValues(t, 2<<20, opened.GetOffsetBytes())
	assert.Equal(t, resp.GetRun(), opened.GetRun(), "a connection and memory of one run")
	assert.NotEmpty(t, opened.GetMemory())
	memory, err := handover.Receive(ctx, beside, opened.GetTicket())
	require.NoError(t, err)
	defer memory.Close()
	size, err := memory.Stat()
	require.NoError(t, err)
	assert.EqualValues(t, 1<<20, size.Size(), "the substitute's file is as large as was asked")
}
