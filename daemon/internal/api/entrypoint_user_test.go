package api_test

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/garamsh/mvmd/daemon/internal/api"
	"github.com/garamsh/mvmd/daemon/internal/machine"
	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// A Machine whose guest answered the entrypoint's user reports it as its uid
// and gid, and one with no answer reports neither, not a zero that reads as root.
func TestListMachines_ReportsTheEntrypointsUserOrNone(t *testing.T) {
	m := &lister{all: []machine.Machine{
		{ID: "app", Entrypoint: &machine.IDs{UID: 1000, GID: 2000}},
		{ID: "root", Entrypoint: &machine.IDs{}},
		{ID: "never"},
	}}

	resp, err := api.New(m, emptyCatalog(), nil, nil, machine.DriverInfo{}, nil, nil).ListMachines(context.Background(), &v1alpha2.ListMachinesRequest{})

	require.NoError(t, err)
	require.Len(t, resp.Machines, 3)
	app, root, never := resp.Machines[0], resp.Machines[1], resp.Machines[2]
	require.NotNil(t, app.EntrypointUid)
	require.NotNil(t, app.EntrypointGid)
	assert.Equal(t, [2]uint32{1000, 2000}, [2]uint32{app.GetEntrypointUid(), app.GetEntrypointGid()})
	require.NotNil(t, root.EntrypointUid, "root is reported, as 0")
	require.NotNil(t, root.EntrypointGid, "root is reported, as 0")
	assert.Nil(t, never.EntrypointUid)
	assert.Nil(t, never.EntrypointGid)
}

// writer is a machine.Service that keeps the owner WriteFile and PatchFile were given.
type writer struct {
	machine.Service
	owners []*machine.IDs
}

func (w *writer) WriteFile(_ context.Context, _ machine.MachineID, _ string, owner *machine.IDs, content io.Reader) error {
	w.owners = append(w.owners, owner)
	_, err := io.Copy(io.Discard, content)
	return err
}

func (w *writer) PatchFile(_ context.Context, _ machine.MachineID, _, _, _ string, owner *machine.IDs, _ []byte) error {
	w.owners = append(w.owners, owner)
	return nil
}

// writeStream is a WriteFile call's stream that carries the messages it holds.
type writeStream struct {
	grpc.ServerStream
	messages []*v1alpha2.WriteFileRequest
}

func (s *writeStream) Context() context.Context { return context.Background() }

func (s *writeStream) Recv() (*v1alpha2.WriteFileRequest, error) {
	if len(s.messages) == 0 {
		return nil, io.EOF
	}
	next := s.messages[0]
	s.messages = s.messages[1:]
	return next, nil
}

func (s *writeStream) SendAndClose(*v1alpha2.WriteFileResponse) error { return nil }

// The owner a write and a patch name reaches the service as sent, and one that
// names none reaches it as none.
func TestWriteFileAndPatchFile_PassTheOwner(t *testing.T) {
	ctx := context.Background()
	w := &writer{}
	srv := api.New(w, emptyCatalog(), nil, nil, machine.DriverInfo{}, nil, nil)
	owner := &v1alpha2.FileOwner{Uid: 1000, Gid: 2000}
	write := func(owner *v1alpha2.FileOwner) error {
		return srv.WriteFile(&writeStream{messages: []*v1alpha2.WriteFileRequest{
			{Part: &v1alpha2.WriteFileRequest_Start{Start: &v1alpha2.WriteFileStart{MachineId: "m", Path: "/f", Owner: owner}}},
			{Part: &v1alpha2.WriteFileRequest_Chunk{Chunk: []byte("new")}},
		}})
	}
	patch := func(owner *v1alpha2.FileOwner) error {
		_, err := srv.PatchFile(ctx, &v1alpha2.PatchFileRequest{MachineId: "m", Path: "/f", Owner: owner})
		return err
	}

	require.NoError(t, write(owner))
	require.NoError(t, patch(owner))
	require.NoError(t, write(nil))
	require.NoError(t, patch(nil))

	want := &machine.IDs{UID: 1000, GID: 2000}
	assert.Equal(t, []*machine.IDs{want, want, nil, nil}, w.owners)
}
