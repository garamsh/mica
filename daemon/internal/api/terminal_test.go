package api_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

	"github.com/garamsh/mica/daemon/internal/api"
	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// An exec's terminal reaches the service as its size, and one with none
// reaches it as none.
func TestExec_PassesTheTerminal(t *testing.T) {
	m := &execer{record: machine.ExecRecord{ID: "e", Status: machine.ExecStarted}}
	srv := api.New(m, emptyCatalog(), nil, nil, machine.DriverInfo{}, nil, nil)

	_, err := srv.Exec(context.Background(), &v1alpha2.ExecRequest{ExecId: "e", RequestId: "r", MachineId: "m", Command: []string{"sh"}, Terminal: &v1alpha2.TerminalSize{Rows: 24, Columns: 80}})
	require.NoError(t, err)
	assert.Equal(t, &machine.TerminalSize{Rows: 24, Columns: 80}, m.spec.Terminal)

	_, err = srv.Exec(context.Background(), &v1alpha2.ExecRequest{ExecId: "e", RequestId: "r", MachineId: "m", Command: []string{"sh"}})
	require.NoError(t, err)
	assert.Nil(t, m.spec.Terminal)
}

// terminalResizer is a machine.Service that keeps what ResizeTerminal was given and
// answers with refuse.
type terminalResizer struct {
	machine.Service
	exec   machine.ExecID
	size   machine.TerminalSize
	refuse error
}

func (r *terminalResizer) ResizeTerminal(_ context.Context, _ machine.MachineID, exec machine.ExecID, size machine.TerminalSize) error {
	r.exec, r.size = exec, size
	return r.refuse
}

// A resize reaches the service with its exec and size, and the service's
// refusal of a Machine whose agent serves no terminal is FAILED_PRECONDITION.
func TestResizeTerminal_PassesTheSizeAndTheRefusal(t *testing.T) {
	r := &terminalResizer{}
	srv := api.New(r, emptyCatalog(), nil, nil, machine.DriverInfo{}, nil, nil)
	req := &v1alpha2.ResizeTerminalRequest{MachineId: "m", ExecId: "t", Size: &v1alpha2.TerminalSize{Rows: 50, Columns: 132}}

	_, err := srv.ResizeTerminal(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, machine.ExecID("t"), r.exec)
	assert.Equal(t, machine.TerminalSize{Rows: 50, Columns: 132}, r.size)

	r.refuse = machine.NewError(machine.ErrPreconditionFailed, "the agent serves no terminal")
	_, err = srv.ResizeTerminal(context.Background(), req)
	assert.Equal(t, codes.FailedPrecondition, grpcstatus.Code(err))
}

// A Machine reports what its Guest Agent said of itself, and one whose agent
// said nothing reports no agent.
func TestListMachines_ReportsTheGuestAgentOrNone(t *testing.T) {
	m := &lister{all: []machine.Machine{
		{ID: "new", Agent: &machine.GuestAgent{Version: "0.1.0", Features: []string{machine.FeatureTerminal}}},
		{ID: "never"},
	}}

	resp, err := api.New(m, emptyCatalog(), nil, nil, machine.DriverInfo{}, nil, nil).ListMachines(context.Background(), &v1alpha2.ListMachinesRequest{})

	require.NoError(t, err)
	require.Len(t, resp.Machines, 2)
	assert.Equal(t, "0.1.0", resp.Machines[0].GetGuestAgent().GetVersion())
	assert.Equal(t, []string{"terminal/v1"}, resp.Machines[0].GetGuestAgent().GetFeatures())
	assert.Nil(t, resp.Machines[1].GetGuestAgent())
}
