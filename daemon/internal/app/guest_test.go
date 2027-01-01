package app_test

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/machine/memory"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// running starts a node with a Running Machine "m".
func running(t *testing.T) *node {
	t.Helper()
	ctx := context.Background()
	n := start(t, testConfig(t))
	n.app.Substitutes.Images.Provide(digest)
	renew(t, n, 1)
	_, err := n.client.CreateMachine(ctx, create("m"))
	require.NoError(t, err)
	_, err = n.client.StartMachine(ctx, &v1alpha2.StartMachineRequest{MachineId: "m"})
	require.NoError(t, err)
	return n
}

// listAll reads a ListFiles stream to its end.
func listAll(ctx context.Context, c v1alpha2.RuntimeServiceClient, req *v1alpha2.ListFilesRequest) ([]*v1alpha2.FileEntry, error) {
	stream, err := c.ListFiles(ctx, req)
	if err != nil {
		return nil, err
	}
	var got []*v1alpha2.FileEntry
	for {
		m, err := stream.Recv()
		if err == io.EOF {
			return got, nil
		}
		if err != nil {
			return nil, err
		}
		got = append(got, m.GetEntries()...)
	}
}

// searchAll reads a SearchFiles stream to its end.
func searchAll(ctx context.Context, c v1alpha2.RuntimeServiceClient, req *v1alpha2.SearchFilesRequest) ([]string, error) {
	stream, err := c.SearchFiles(ctx, req)
	if err != nil {
		return nil, err
	}
	var got []string
	for {
		m, err := stream.Recv()
		if err == io.EOF {
			return got, nil
		}
		if err != nil {
			return nil, err
		}
		got = append(got, m.GetMatches()...)
	}
}

// A listing and a search larger than the 4 MiB a client takes in one message
// arrive whole, in order, because they are streamed: as one message the listing
// is refused by the client, which no setting of the daemon lifts.
func TestGuestAPI_AListingLargerThanAMessageStreams(t *testing.T) {
	ctx := context.Background()
	n := running(t)
	const files = 30000 // at about 220 bytes an entry, over 6 MiB
	var want []string
	for i := range files {
		p := fmt.Sprintf("/big/%s%05d", strings.Repeat("n", 200), i)
		n.app.Substitutes.Guest.PutFile("m", p, "")
		want = append(want, p)
	}

	listed, err := listAll(ctx, n.client, &v1alpha2.ListFilesRequest{MachineId: "m", Path: "/big"})
	require.NoError(t, err)
	var paths []string
	for _, e := range listed {
		paths = append(paths, e.GetPath())
	}
	assert.Equal(t, want, paths, "every entry, sorted by path")

	found, err := searchAll(ctx, n.client, &v1alpha2.SearchFilesRequest{MachineId: "m", Path: "/big/", Pattern: "n*"})
	require.NoError(t, err)
	assert.Equal(t, want, found, "every match, sorted by path")
}

func execRequest() *v1alpha2.ExecRequest {
	return &v1alpha2.ExecRequest{ExecId: "x", RequestId: "r", MachineId: "m", Command: []string{"echo", "hi"}}
}

// Exec and its output through the wired graph: started once per request ID,
// read by offset, the record at the end carrying the exit code, and a read
// before the held window refused with the earliest offset.
func TestGuestAPI_ExecAndItsOutput(t *testing.T) {
	ctx := context.Background()
	n := running(t)
	g := n.app.Substitutes.Guest
	c := n.client

	resp, err := c.Exec(ctx, execRequest())
	require.NoError(t, err)
	assert.Equal(t, v1alpha2.ExecStatus_EXEC_STATUS_STARTED, resp.GetRecord().GetStatus())
	_, err = c.Exec(ctx, execRequest())
	require.NoError(t, err, "the same request ID")
	assert.Equal(t, 1, g.Calls("exec"), "the command ran once")
	other := execRequest()
	other.RequestId = "other"
	_, err = c.Exec(ctx, other)
	requireKind(t, err, conflict)

	g.Emit("x", machine.OutputStdout, "hello ")
	g.Emit("x", machine.OutputStderr, "world")
	g.Finish("x", 7)

	s, err := c.ReadExecOutput(ctx, &v1alpha2.ReadExecOutputRequest{MachineId: "m", ExecId: "x"})
	require.NoError(t, err)
	first, err := s.Recv()
	require.NoError(t, err)
	assert.Equal(t, "hello ", string(first.GetChunk().GetData()))
	assert.Equal(t, v1alpha2.OutputStream_OUTPUT_STREAM_STDOUT, first.GetChunk().GetStream())
	second, err := s.Recv()
	require.NoError(t, err)
	assert.Equal(t, uint64(6), second.GetChunk().GetOffset())
	end, err := s.Recv()
	require.NoError(t, err)
	assert.Equal(t, int32(7), end.GetRecord().GetExitCode())
	assert.Equal(t, v1alpha2.ExecStatus_EXEC_STATUS_EXITED, end.GetRecord().GetStatus())
	_, err = s.Recv()
	assert.Equal(t, io.EOF, err)

	t.Run("an offset no longer held", func(t *testing.T) {
		g.Retain(8)
		g.Emit("x", machine.OutputStdout, "tail1234")
		bad, err := c.ReadExecOutput(ctx, &v1alpha2.ReadExecOutputRequest{MachineId: "m", ExecId: "x", AfterOffset: 0})
		require.NoError(t, err)
		_, err = bad.Recv()
		requireKind(t, err, precondition)
		earliest, ok := v1alpha2.EarliestOffset(err)
		require.True(t, ok, "the earliest offset held is data a client resumes from")
		assert.Equal(t, uint64(11), earliest)

		// Control: a read from that offset succeeds.
		inside, err := c.ReadExecOutput(ctx, &v1alpha2.ReadExecOutputRequest{MachineId: "m", ExecId: "x", AfterOffset: earliest})
		require.NoError(t, err)
		chunk, err := inside.Recv()
		require.NoError(t, err)
		assert.Equal(t, "tail1234", string(chunk.GetChunk().GetData()))
	})
}

// readAll reads one ReadExecOutput stream to its end and returns the bytes.
func readAll(t *testing.T, c v1alpha2.RuntimeServiceClient, req *v1alpha2.ReadExecOutputRequest) (data string, next uint64) {
	t.Helper()
	s, err := c.ReadExecOutput(context.Background(), req)
	require.NoError(t, err)
	for {
		part, err := s.Recv()
		if err == io.EOF {
			return data, next
		}
		require.NoError(t, err)
		if chunk := part.GetChunk(); chunk != nil {
			data += string(chunk.GetData())
			next = chunk.GetOffset() + uint64(len(chunk.GetData()))
		}
	}
}

// tail_bytes on the entrypoint through the wired graph: the stream starts that
// many bytes before the end of the output held, a later read after the last
// offset follows the new output, and a tail larger than the output held
// starts at the oldest byte held.
func TestGuestAPI_ReadExecOutputStartsAtTheTail(t *testing.T) {
	n := running(t)
	g, c := n.app.Substitutes.Guest, n.client
	_, err := g.Exec(context.Background(), "m", "entrypoint", machine.ExecSpec{})
	require.NoError(t, err)
	g.Emit("entrypoint", machine.OutputStdout, "line one\n")
	g.Emit("entrypoint", machine.OutputStdout, "line two\n")

	data, next := readAll(t, c, &v1alpha2.ReadExecOutputRequest{MachineId: "m", ExecId: "entrypoint", TailBytes: 6})
	assert.Equal(t, "e two\n", data, "the last six bytes of the output")
	assert.Equal(t, uint64(18), next)

	g.Emit("entrypoint", machine.OutputStdout, "line three\n")
	data, _ = readAll(t, c, &v1alpha2.ReadExecOutputRequest{MachineId: "m", ExecId: "entrypoint", AfterOffset: next})
	assert.Equal(t, "line three\n", data, "the read after the tail's last offset follows the new output")

	t.Run("larger than what is held", func(t *testing.T) {
		g.Retain(16)
		g.Emit("entrypoint", machine.OutputStdout, "four\n")
		data, _ := readAll(t, c, &v1alpha2.ReadExecOutputRequest{MachineId: "m", ExecId: "entrypoint", TailBytes: 1 << 20})
		assert.Equal(t, "line three\nfour\n", data, "from the oldest byte held")
	})
}

// tail_bytes on an exec that is not the entrypoint reaches the guest too; the
// control is the same read without it, which returns the whole output.
func TestGuestAPI_ReadExecOutputStartsAtTheTailOfAnotherExec(t *testing.T) {
	ctx := context.Background()
	n := running(t)
	g, c := n.app.Substitutes.Guest, n.client
	_, err := c.Exec(ctx, execRequest())
	require.NoError(t, err)
	g.Emit("x", machine.OutputStdout, "0123456789")

	whole, _ := readAll(t, c, &v1alpha2.ReadExecOutputRequest{MachineId: "m", ExecId: "x"})
	assert.Equal(t, "0123456789", whole, "the control: without a tail the whole output")
	data, next := readAll(t, c, &v1alpha2.ReadExecOutputRequest{MachineId: "m", ExecId: "x", TailBytes: 4})
	assert.Equal(t, "6789", data)
	assert.Equal(t, uint64(10), next)
}

// tail_bytes with a non-zero after_offset is refused as invalid and reaches no
// guest; the control is tail_bytes alone, which is accepted.
func TestGuestAPI_TailBytesWithAnOffsetIsRefused(t *testing.T) {
	n := running(t)
	g, c := n.app.Substitutes.Guest, n.client
	_, err := g.Exec(context.Background(), "m", "entrypoint", machine.ExecSpec{})
	require.NoError(t, err)
	g.Emit("entrypoint", machine.OutputStdout, "0123456789")

	data, _ := readAll(t, c, &v1alpha2.ReadExecOutputRequest{MachineId: "m", ExecId: "entrypoint", TailBytes: 4})
	assert.Equal(t, "6789", data, "the control: tail_bytes alone is accepted")
	reads := g.Calls("read-exec-output")
	require.Equal(t, 1, reads)

	bad, err := c.ReadExecOutput(context.Background(), &v1alpha2.ReadExecOutputRequest{MachineId: "m", ExecId: "entrypoint", AfterOffset: 2, TailBytes: 4})
	require.NoError(t, err)
	_, err = bad.Recv()
	requireKind(t, err, rejected)
	assert.Equal(t, reads, g.Calls("read-exec-output"), "the refused read reached no guest")
}

// The files through the wired graph, with the Machine Running; the same calls
// are refused once it is stopped.
func TestGuestAPI_Files(t *testing.T) {
	ctx := context.Background()
	n := running(t)
	g := n.app.Substitutes.Guest
	c := n.client
	g.PutFile("m", "/etc/motd", "old")

	w, err := c.WriteFile(ctx)
	require.NoError(t, err)
	require.NoError(t, w.Send(&v1alpha2.WriteFileRequest{Part: &v1alpha2.WriteFileRequest_Start{Start: &v1alpha2.WriteFileStart{MachineId: "m", Path: "/etc/motd"}}}))
	require.NoError(t, w.Send(&v1alpha2.WriteFileRequest{Part: &v1alpha2.WriteFileRequest_Chunk{Chunk: []byte("new ")}}))
	require.NoError(t, w.Send(&v1alpha2.WriteFileRequest{Part: &v1alpha2.WriteFileRequest_Chunk{Chunk: []byte("content")}}))
	_, err = w.CloseAndRecv()
	require.NoError(t, err)
	got, _ := g.File("m", "/etc/motd")
	assert.Equal(t, "new content", got)

	r, err := c.ReadFile(ctx, &v1alpha2.ReadFileRequest{MachineId: "m", Path: "/etc/motd"})
	require.NoError(t, err)
	var read []byte
	for {
		m, err := r.Recv()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		read = append(read, m.GetChunk()...)
	}
	assert.Equal(t, "new content", string(read))

	_, err = c.PatchFile(ctx, &v1alpha2.PatchFileRequest{MachineId: "m", Path: "/etc/motd",
		BaseDigest: memory.Digest([]byte("new content")), ExpectedDigest: memory.Digest([]byte("patched")), Patch: memory.Rewrite("new content", "patched")})
	require.NoError(t, err)
	_, err = c.PatchFile(ctx, &v1alpha2.PatchFileRequest{MachineId: "m", Path: "/etc/motd",
		BaseDigest: "sha256:0", ExpectedDigest: "sha256:1", Patch: []byte("x")})
	requireKind(t, err, precondition)

	found, err := searchAll(ctx, c, &v1alpha2.SearchFilesRequest{MachineId: "m", Path: "/etc/", Pattern: "mot*"})
	require.NoError(t, err)
	assert.Equal(t, []string{"/etc/motd"}, found)

	g.PutFile("m", "/etc/conf.d/net", "")
	listed, err := listAll(ctx, c, &v1alpha2.ListFilesRequest{MachineId: "m", Path: "/etc"})
	require.NoError(t, err)
	assert.Equal(t, []*v1alpha2.FileEntry{
		{Path: "/etc/conf.d", Kind: v1alpha2.EntryKind_ENTRY_KIND_DIRECTORY},
		{Path: "/etc/motd", Kind: v1alpha2.EntryKind_ENTRY_KIND_FILE, Size: uint64(len("patched"))},
	}, listed, "a directory and a file with its size, none of what is below the directory")
	_, err = listAll(ctx, c, &v1alpha2.ListFilesRequest{MachineId: "m", Path: "/missing"})
	requireKind(t, err, notFound)
	_, err = listAll(ctx, c, &v1alpha2.ListFilesRequest{MachineId: "m", Path: "/etc/motd"})
	requireKind(t, err, rejected)

	t.Run("a Machine that is not Running refuses them", func(t *testing.T) {
		_, err := c.StopMachine(ctx, &v1alpha2.StopMachineRequest{MachineId: "m", GracePeriod: durationpb.New(0)})
		require.NoError(t, err)
		_, err = searchAll(ctx, c, &v1alpha2.SearchFilesRequest{MachineId: "m", Path: "/", Pattern: "x"})
		requireKind(t, err, precondition)
		_, err = listAll(ctx, c, &v1alpha2.ListFilesRequest{MachineId: "m", Path: "/"})
		requireKind(t, err, precondition)
		_, err = c.Exec(ctx, execRequest())
		requireKind(t, err, precondition)
	})
}

// Signal through the wired graph: a running command takes it, a command that
// has ended is a failed precondition, and a number that is not a signal is
// rejected.
func TestGuestAPI_SignalExec(t *testing.T) {
	ctx := context.Background()
	n := running(t)
	g := n.app.Substitutes.Guest
	c := n.client
	_, err := c.Exec(ctx, execRequest())
	require.NoError(t, err)

	_, err = c.SignalExec(ctx, &v1alpha2.SignalExecRequest{MachineId: "m", ExecId: "x", Signal: 15})
	require.NoError(t, err)
	assert.Equal(t, []int32{15}, g.Signals("x"))

	_, err = c.SignalExec(ctx, &v1alpha2.SignalExecRequest{MachineId: "m", ExecId: "x"})
	requireKind(t, err, rejected)
	_, err = c.SignalExec(ctx, &v1alpha2.SignalExecRequest{MachineId: "m", ExecId: "other", Signal: 15})
	requireKind(t, err, notFound)
	assert.Equal(t, []int32{15}, g.Signals("x"), "only the valid call reached the guest")

	g.Finish("x", 0)
	_, err = c.SignalExec(ctx, &v1alpha2.SignalExecRequest{MachineId: "m", ExecId: "x", Signal: 15})
	requireKind(t, err, precondition)

	_, err = c.StopMachine(ctx, &v1alpha2.StopMachineRequest{MachineId: "m", GracePeriod: durationpb.New(0)})
	require.NoError(t, err)
	_, err = c.SignalExec(ctx, &v1alpha2.SignalExecRequest{MachineId: "m", ExecId: "x", Signal: 15})
	requireKind(t, err, precondition)
}

func TestGuestAPI_AnInvalidMessageIsRefused(t *testing.T) {
	ctx := context.Background()
	n := running(t)
	c := n.client

	w, err := c.WriteFile(ctx)
	require.NoError(t, err)
	require.NoError(t, w.Send(&v1alpha2.WriteFileRequest{Part: &v1alpha2.WriteFileRequest_Chunk{Chunk: []byte("no start")}}))
	_, err = w.CloseAndRecv()
	requireKind(t, err, rejected)

	_, err = c.Exec(ctx, &v1alpha2.ExecRequest{ExecId: "x", RequestId: "r", Command: []string{"true"}})
	requireKind(t, err, rejected) // no machine_id
	r, err := c.ReadExecOutput(ctx, &v1alpha2.ReadExecOutputRequest{MachineId: "m"})
	require.NoError(t, err)
	_, err = r.Recv()
	requireKind(t, err, rejected) // no exec_id

	// Control: a valid read is not refused.
	ok, err := c.ReadFile(ctx, &v1alpha2.ReadFileRequest{MachineId: "m", Path: "/missing"})
	require.NoError(t, err)
	_, err = ok.Recv()
	requireKind(t, err, notFound)
}

// Write exec input through the wired graph: the bytes reach the command once,
// whatever the number of times the call is repeated, and the command's record
// carries the time limit's kill.
func TestGuestAPI_WriteExecInput(t *testing.T) {
	ctx := context.Background()
	n := running(t)
	g := n.app.Substitutes.Guest
	c := n.client
	req := execRequest()
	req.Stdin, req.TimeoutSeconds = true, 60
	_, err := c.Exec(ctx, req)
	require.NoError(t, err)

	got, err := c.WriteExecInput(ctx, &v1alpha2.WriteExecInputRequest{MachineId: "m", ExecId: "x", Data: []byte("code")})
	require.NoError(t, err)
	assert.Equal(t, uint64(4), got.GetAcceptedOffset())
	got, err = c.WriteExecInput(ctx, &v1alpha2.WriteExecInputRequest{MachineId: "m", ExecId: "x", Data: []byte("code"), Close: true})
	require.NoError(t, err)
	assert.Equal(t, uint64(4), got.GetAcceptedOffset(), "the repeat wrote nothing")
	assert.True(t, got.GetClosed())
	data, closed := g.Input("x")
	assert.Equal(t, "code", string(data))
	assert.True(t, closed)

	_, err = c.WriteExecInput(ctx, &v1alpha2.WriteExecInputRequest{MachineId: "m", ExecId: "other"})
	requireKind(t, err, notFound)
	_, err = c.WriteExecInput(ctx, &v1alpha2.WriteExecInputRequest{MachineId: "m", ExecId: "x", Offset: 9, Data: []byte("z")})
	requireKind(t, err, rejected)

	g.FinishTimedOut("x")
	out, err := c.ReadExecOutput(ctx, &v1alpha2.ReadExecOutputRequest{MachineId: "m", ExecId: "x"})
	require.NoError(t, err)
	var last *v1alpha2.ExecRecord
	for {
		msg, err := out.Recv()
		if err != nil {
			break
		}
		if r := msg.GetRecord(); r != nil {
			last = r
		}
	}
	require.NotNil(t, last)
	assert.True(t, last.GetTimedOut())
	assert.Equal(t, int32(9), last.GetTermSignal())
}

// Through the runtime API: a Machine reports its Guest Agent, a terminal exec
// and its resize reach the guest, a size that is not one is rejected, and a
// Machine whose agent serves no terminal refuses both.
func TestGuestAPI_Terminal(t *testing.T) {
	ctx := context.Background()
	n := running(t)
	g := n.app.Substitutes.Guest
	c := n.client

	m, err := c.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: "m"})
	require.NoError(t, err)
	assert.Equal(t, memory.AgentVersion, m.GetMachine().GetGuestAgent().GetVersion())
	assert.Equal(t, []string{machine.FeatureTerminal, machine.FeatureRemoveFile, machine.FeaturePlugins, machine.FeatureContainers, machine.FeatureClaims, machine.FeatureHoldOutput, machine.FeatureSharedMemory, machine.FeatureProcessGroup, machine.FeatureDrivers, machine.FeatureWholeRead}, m.GetMachine().GetGuestAgent().GetFeatures())

	req := execRequest()
	req.Terminal = &v1alpha2.TerminalSize{Rows: 24, Columns: 80}
	_, err = c.Exec(ctx, req)
	require.NoError(t, err)
	_, err = c.ResizeTerminal(ctx, &v1alpha2.ResizeTerminalRequest{MachineId: "m", ExecId: "x", Size: &v1alpha2.TerminalSize{Rows: 50, Columns: 132}})
	require.NoError(t, err)
	assert.Equal(t, []machine.TerminalSize{{Rows: 24, Columns: 80}, {Rows: 50, Columns: 132}}, g.TerminalSizes("x"))

	// The client refuses a size that is not one before it is sent.
	_, err = c.ResizeTerminal(ctx, &v1alpha2.ResizeTerminalRequest{MachineId: "m", ExecId: "x", Size: &v1alpha2.TerminalSize{Rows: 0, Columns: 132}})
	require.Equal(t, rejected, v1alpha2.KindOf(err), "%v", err)
	_, err = c.ResizeTerminal(ctx, &v1alpha2.ResizeTerminalRequest{MachineId: "m", ExecId: "other", Size: &v1alpha2.TerminalSize{Rows: 1, Columns: 1}})
	requireKind(t, err, notFound)

	// A Machine started on an agent that names no feature.
	g.SetAgent(machine.GuestAgent{Version: "0.0.1"})
	_, err = c.StopMachine(ctx, &v1alpha2.StopMachineRequest{MachineId: "m"})
	require.NoError(t, err)
	_, err = c.StartMachine(ctx, &v1alpha2.StartMachineRequest{MachineId: "m"})
	require.NoError(t, err)
	old := execRequest()
	old.ExecId, old.RequestId, old.Terminal = "y", "ry", &v1alpha2.TerminalSize{Rows: 24, Columns: 80}
	_, err = c.Exec(ctx, old)
	requireKind(t, err, precondition)
	old.Terminal = nil
	_, err = c.Exec(ctx, old)
	require.NoError(t, err, "control: the same agent runs a command on pipes")
}
