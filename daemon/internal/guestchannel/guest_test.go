package guestchannel_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/protoadapt"
	"google.golang.org/protobuf/types/known/timestamppb"

	guestv1alpha1 "github.com/garamsh/mica/daemon/internal/guestapi/v1alpha1"
	"github.com/garamsh/mica/daemon/internal/guestchannel"
	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/machine/memory"
)

var errBoom = errors.New("injected failure")

// booted is the error of a Boot, whose user these tests do not read.
func booted(_ machine.GuestBooted, err error) error { return err }

// state is what one Machine's fake Guest Agent holds and was sent. Its
// connections are numbered from one, in the order the adapter opened them.
type state struct {
	mu      sync.Mutex
	conns   []net.Conn
	servers []*grpc.Server

	// dropOnConnect closes connection n before the agent answers on it.
	dropOnConnect func(n int) bool
	// fail is the status a method answers with, by method name.
	fail map[string]error
	// containerCalls are the container calls the agent took, as "method name".
	containerCalls []string
	// claimCalls are the calls on the claim volumes the agent took.
	claimCalls []string
	created    *guestv1alpha1.CreateContainerRequest

	// apiVersions are the contract versions Hello reports, "v1alpha1" alone
	// when it is unset.
	apiVersions []string
	// features are what Hello answers it serves in common with the client, as
	// they are: an agent older than every feature answers none.
	features []string
	hello    *guestv1alpha1.HelloRequest

	boot         *guestv1alpha1.BootRequest
	entrypoint   *guestv1alpha1.Ids // the user Boot answers it resolved, none when nil
	catchUp      *guestv1alpha1.CatchUpRequest
	terminates   int
	disks        []string                         // "find:<id>" and "release:<id>", in the order they arrived
	sharedMemory []string                         // the shared memory calls, in order
	finds        []*guestv1alpha1.FindDiskRequest // each FindDisk request as it arrived
	plugins      []*guestv1alpha1.ApplyPluginsRequest
	running      []*guestv1alpha1.RunningService
	onlined      []uint32 // the vCPU counts OnlineVcpus asked for, in order
	exec         *guestv1alpha1.ExecRequest
	execStatus   guestv1alpha1.ExecStatus
	endedAt      *timestamppb.Timestamp // the time the exec's records carry
	outStream    guestv1alpha1.OutputStream
	outAfter     []uint64
	outTail      []uint64
	patchOut     guestv1alpha1.PatchOutcome
	patch        *guestv1alpha1.PatchFileRequest
	removes      []string // the path of each RemoveFile, in the order they arrived
	paths        []string
	entries      []*guestv1alpha1.FileEntry
	signals      []*guestv1alpha1.SignalRequest
	inputs       []*guestv1alpha1.WriteExecInputRequest
	resizes      []*guestv1alpha1.ResizeTerminalRequest

	// output is the exec's bytes, sent in chunks of 100 bytes, and the
	// connection numbered 1 stops after holdAfter chunks until it is closed.
	output    []byte
	holdAfter int

	// file is the file's content, sent in chunks of fileChunk(n) bytes on
	// connection n; connection 1 stops after holdAfter chunks.
	file      []byte
	fileChunk func(n int) int

	// listRun is how many entries a ListFiles message holds on connection n,
	// two when it is unset; connection 1 of a ListFiles or SearchFiles stops
	// after holdAfter messages.
	listRun func(n int) int

	// written is what WriteFile received, and the digest it came with.
	written []byte
	digest  string
	// writeStart is the start message of the last WriteFile.
	writeStart *guestv1alpha1.WriteFileStart
	// writeGate holds a WriteFile of connection 1 after its first chunk.
	holdWrite bool
}

func (s *state) failure(method string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fail[method]
}

func (s *state) closeConn(n int) {
	s.mu.Lock()
	c := s.conns[n-1]
	s.mu.Unlock()
	_ = c.Close()
}

func (s *state) connections() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

// serve is what a guest does with a stream of its port: it serves the Guest
// Agent's contract on it.
func (s *state) serve(c net.Conn) {
	s.mu.Lock()
	s.conns = append(s.conns, c)
	n := len(s.conns)
	drop := s.dropOnConnect != nil && s.dropOnConnect(n)
	s.mu.Unlock()
	if drop {
		_ = c.Close()
		return
	}
	srv := grpc.NewServer()
	guestv1alpha1.RegisterGuestServiceServer(srv, &agent{state: s, n: n})
	s.mu.Lock()
	s.servers = append(s.servers, srv)
	s.mu.Unlock()
	_ = srv.Serve(&oneConn{conn: c, done: make(chan struct{})})
}

// oneConn is a listener that yields one connection.
type oneConn struct {
	conn net.Conn
	once sync.Once
	done chan struct{}
}

func (l *oneConn) Accept() (net.Conn, error) {
	var c net.Conn
	l.once.Do(func() { c = l.conn })
	if c != nil {
		return c, nil
	}
	<-l.done
	return nil, net.ErrClosed
}

func (l *oneConn) Close() error {
	select {
	case <-l.done:
	default:
		close(l.done)
	}
	return nil
}

func (l *oneConn) Addr() net.Addr { return pipeAddr{} }

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }

type agent struct {
	guestv1alpha1.UnimplementedGuestServiceServer
	*state
	n int
}

func (a *agent) Health(context.Context, *guestv1alpha1.HealthRequest) (*guestv1alpha1.HealthResponse, error) {
	return &guestv1alpha1.HealthResponse{}, a.failure("Health")
}

func (a *agent) Hello(_ context.Context, r *guestv1alpha1.HelloRequest) (*guestv1alpha1.HelloResponse, error) {
	a.mu.Lock()
	a.hello = r
	versions, features := a.apiVersions, a.features
	a.mu.Unlock()
	if versions == nil {
		versions = []string{"v1alpha1"}
	}
	return &guestv1alpha1.HelloResponse{AgentVersion: "9.9.9", ApiVersions: versions, Features: features}, a.failure("Hello")
}

func (a *agent) Boot(_ context.Context, r *guestv1alpha1.BootRequest) (*guestv1alpha1.BootResponse, error) {
	a.mu.Lock()
	a.boot = r
	entrypoint := a.entrypoint
	a.mu.Unlock()
	if err := a.failure("Boot"); err != nil {
		return nil, err
	}
	return &guestv1alpha1.BootResponse{EntrypointUser: entrypoint}, nil
}

func (a *agent) CatchUp(_ context.Context, r *guestv1alpha1.CatchUpRequest) (*guestv1alpha1.CatchUpResponse, error) {
	a.mu.Lock()
	a.catchUp = r
	a.mu.Unlock()
	if err := a.failure("CatchUp"); err != nil {
		return nil, err
	}
	return &guestv1alpha1.CatchUpResponse{}, nil
}

func (a *agent) Terminate(context.Context, *guestv1alpha1.TerminateRequest) (*guestv1alpha1.TerminateResponse, error) {
	a.mu.Lock()
	a.terminates++
	a.mu.Unlock()
	if err := a.failure("Terminate"); err != nil {
		return nil, err
	}
	return &guestv1alpha1.TerminateResponse{}, nil
}

func (a *agent) FindDisk(_ context.Context, r *guestv1alpha1.FindDiskRequest) (*guestv1alpha1.FindDiskResponse, error) {
	a.mu.Lock()
	a.disks = append(a.disks, "find:"+r.GetDiskId())
	a.finds = append(a.finds, r)
	a.mu.Unlock()
	if err := a.failure("FindDisk"); err != nil {
		return nil, err
	}
	return &guestv1alpha1.FindDiskResponse{Device: "/dev/vdb"}, nil
}

func (a *agent) ApplyPlugins(_ context.Context, r *guestv1alpha1.ApplyPluginsRequest) (*guestv1alpha1.ApplyPluginsResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.plugins = append(a.plugins, r)
	return &guestv1alpha1.ApplyPluginsResponse{Services: a.running}, nil
}

func (a *agent) GrowDisk(_ context.Context, r *guestv1alpha1.GrowDiskRequest) (*guestv1alpha1.GrowDiskResponse, error) {
	a.mu.Lock()
	a.disks = append(a.disks, "grow:"+r.GetDiskId())
	a.mu.Unlock()
	if err := a.failure("GrowDisk"); err != nil {
		return nil, err
	}
	return &guestv1alpha1.GrowDiskResponse{SizeBytes: 8 << 20}, nil
}

func (a *agent) OnlineVcpus(_ context.Context, r *guestv1alpha1.OnlineVcpusRequest) (*guestv1alpha1.OnlineVcpusResponse, error) {
	a.mu.Lock()
	a.onlined = append(a.onlined, r.GetVcpus())
	a.mu.Unlock()
	if err := a.failure("OnlineVcpus"); err != nil {
		return nil, err
	}
	return &guestv1alpha1.OnlineVcpusResponse{Vcpus: r.GetVcpus(), MemoryBytes: 512 << 20}, nil
}

func (a *agent) ReleaseDisk(_ context.Context, r *guestv1alpha1.ReleaseDiskRequest) (*guestv1alpha1.ReleaseDiskResponse, error) {
	a.mu.Lock()
	a.disks = append(a.disks, "release:"+r.GetDiskId())
	a.mu.Unlock()
	if err := a.failure("ReleaseDisk"); err != nil {
		return nil, err
	}
	return &guestv1alpha1.ReleaseDiskResponse{}, nil
}

func (a *agent) FindSharedMemory(context.Context, *guestv1alpha1.FindSharedMemoryRequest) (*guestv1alpha1.FindSharedMemoryResponse, error) {
	a.mu.Lock()
	a.sharedMemory = append(a.sharedMemory, "find")
	a.mu.Unlock()
	if err := a.failure("FindSharedMemory"); err != nil {
		return nil, err
	}
	return &guestv1alpha1.FindSharedMemoryResponse{Device: "dax0.0"}, nil
}

func (a *agent) ReleaseSharedMemory(context.Context, *guestv1alpha1.ReleaseSharedMemoryRequest) (*guestv1alpha1.ReleaseSharedMemoryResponse, error) {
	a.mu.Lock()
	a.sharedMemory = append(a.sharedMemory, "release")
	a.mu.Unlock()
	if err := a.failure("ReleaseSharedMemory"); err != nil {
		return nil, err
	}
	return &guestv1alpha1.ReleaseSharedMemoryResponse{}, nil
}

func (a *agent) Exec(_ context.Context, r *guestv1alpha1.ExecRequest) (*guestv1alpha1.ExecResponse, error) {
	a.mu.Lock()
	a.exec = r
	st, endedAt := a.execStatus, a.endedAt
	a.mu.Unlock()
	if err := a.failure("Exec"); err != nil {
		return nil, err
	}
	return &guestv1alpha1.ExecResponse{Record: &guestv1alpha1.ExecRecord{ExecId: r.GetExecId(), Status: st, Reason: "why", ExitCode: 3, TermSignal: 9, EndedAt: endedAt, TimedOut: true}}, nil
}

func (a *agent) ReadExecOutput(r *guestv1alpha1.ReadExecOutputRequest, srv grpc.ServerStreamingServer[guestv1alpha1.ReadExecOutputResponse]) error {
	a.mu.Lock()
	a.outAfter = append(a.outAfter, r.GetAfterOffset())
	a.outTail = append(a.outTail, r.GetTailBytes())
	output, hold, stream, endedAt := a.output, a.holdAfter, a.outStream, a.endedAt
	a.mu.Unlock()
	if err := a.failure("ReadExecOutput"); err != nil {
		return err
	}
	sent := 0
	start := r.GetAfterOffset()
	if tail := r.GetTailBytes(); tail > 0 {
		start = uint64(len(output)) - min(tail, uint64(len(output)))
	}
	for off := start; off < uint64(len(output)); off += 100 {
		if a.n == 1 && hold > 0 && sent == hold {
			<-srv.Context().Done()
			return srv.Context().Err()
		}
		end := min(off+100, uint64(len(output)))
		if err := srv.Send(&guestv1alpha1.ReadExecOutputResponse{Part: &guestv1alpha1.ReadExecOutputResponse_Chunk{
			Chunk: &guestv1alpha1.OutputChunk{Stream: stream, Offset: off, Data: output[off:end]},
		}}); err != nil {
			return err
		}
		sent++
	}
	return srv.Send(&guestv1alpha1.ReadExecOutputResponse{Part: &guestv1alpha1.ReadExecOutputResponse_Record{
		Record: &guestv1alpha1.ExecRecord{ExecId: r.GetExecId(), Status: guestv1alpha1.ExecStatus_EXEC_STATUS_EXITED, ExitCode: 7, EndedAt: endedAt},
	}})
}

func (a *agent) ReadFile(_ *guestv1alpha1.ReadFileRequest, srv grpc.ServerStreamingServer[guestv1alpha1.ReadFileResponse]) error {
	a.mu.Lock()
	file, hold, size := a.file, a.holdAfter, 100
	if a.fileChunk != nil {
		size = a.fileChunk(a.n)
	}
	a.mu.Unlock()
	if err := a.failure("ReadFile"); err != nil {
		return err
	}
	sent := 0
	for off := 0; off < len(file); off += size {
		if a.n == 1 && hold > 0 && sent == hold {
			<-srv.Context().Done()
			return srv.Context().Err()
		}
		if err := srv.Send(&guestv1alpha1.ReadFileResponse{Chunk: file[off:min(off+size, len(file))]}); err != nil {
			return err
		}
		sent++
	}
	return nil
}

func (a *agent) WriteFile(srv grpc.ClientStreamingServer[guestv1alpha1.WriteFileRequest, guestv1alpha1.WriteFileResponse]) error {
	var got []byte
	var digest string
	for {
		m, err := srv.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if c := m.GetChunk(); c != nil {
			got = append(got, c...)
			if a.n == 1 && a.holdWrite {
				<-srv.Context().Done()
				return srv.Context().Err()
			}
		}
		if st := m.GetStart(); st != nil {
			a.mu.Lock()
			a.writeStart = st
			a.mu.Unlock()
		}
		if e := m.GetEnd(); e != nil {
			digest = e.GetDigest()
		}
	}
	if err := a.failure("WriteFile"); err != nil {
		return err
	}
	a.mu.Lock()
	a.written, a.digest = got, digest
	a.mu.Unlock()
	return srv.SendAndClose(&guestv1alpha1.WriteFileResponse{})
}

func (a *agent) PatchFile(_ context.Context, r *guestv1alpha1.PatchFileRequest) (*guestv1alpha1.PatchFileResponse, error) {
	a.mu.Lock()
	a.patch = r
	out := a.patchOut
	a.mu.Unlock()
	if err := a.failure("PatchFile"); err != nil {
		return nil, err
	}
	return &guestv1alpha1.PatchFileResponse{Outcome: out}, nil
}

func (a *agent) RemoveFile(_ context.Context, r *guestv1alpha1.RemoveFileRequest) (*guestv1alpha1.RemoveFileResponse, error) {
	a.mu.Lock()
	a.removes = append(a.removes, r.GetPath())
	a.mu.Unlock()
	if err := a.failure("RemoveFile"); err != nil {
		return nil, err
	}
	return &guestv1alpha1.RemoveFileResponse{}, nil
}

func (a *agent) SearchFiles(_ *guestv1alpha1.SearchFilesRequest, srv grpc.ServerStreamingServer[guestv1alpha1.SearchFilesResponse]) error {
	a.mu.Lock()
	paths, hold := a.paths, a.holdAfter
	a.mu.Unlock()
	if err := a.failure("SearchFiles"); err != nil {
		return err
	}
	for i, p := range paths {
		if a.n == 1 && hold > 0 && i == hold {
			<-srv.Context().Done()
			return srv.Context().Err()
		}
		if err := srv.Send(&guestv1alpha1.SearchFilesResponse{Matches: []*guestv1alpha1.FileEntry{{Path: p}}}); err != nil {
			return err
		}
	}
	return nil
}

// ListFiles sends the entries two to a message, so a listing that stopped at
// the first message would lose some.
func (a *agent) ListFiles(_ *guestv1alpha1.ListFilesRequest, srv grpc.ServerStreamingServer[guestv1alpha1.ListFilesResponse]) error {
	a.mu.Lock()
	entries, hold, size := a.entries, a.holdAfter, 2
	if a.listRun != nil {
		size = a.listRun(a.n)
	}
	a.mu.Unlock()
	if err := a.failure("ListFiles"); err != nil {
		return err
	}
	for sent := 0; len(entries) > 0; sent++ {
		if a.n == 1 && hold > 0 && sent == hold {
			<-srv.Context().Done()
			return srv.Context().Err()
		}
		n := min(size, len(entries))
		if err := srv.Send(&guestv1alpha1.ListFilesResponse{Entries: entries[:n]}); err != nil {
			return err
		}
		entries = entries[n:]
	}
	return nil
}

func (a *agent) WriteExecInput(_ context.Context, r *guestv1alpha1.WriteExecInputRequest) (*guestv1alpha1.WriteExecInputResponse, error) {
	a.mu.Lock()
	a.inputs = append(a.inputs, r)
	a.mu.Unlock()
	if err := a.failure("WriteExecInput"); err != nil {
		return nil, err
	}
	return &guestv1alpha1.WriteExecInputResponse{AcceptedOffset: r.GetOffset() + uint64(len(r.GetData())), Closed: r.GetClose()}, nil
}

func (a *agent) ResizeTerminal(_ context.Context, r *guestv1alpha1.ResizeTerminalRequest) (*guestv1alpha1.ResizeTerminalResponse, error) {
	a.mu.Lock()
	a.resizes = append(a.resizes, r)
	a.mu.Unlock()
	if err := a.failure("ResizeTerminal"); err != nil {
		return nil, err
	}
	return &guestv1alpha1.ResizeTerminalResponse{}, nil
}

func (a *agent) Signal(_ context.Context, r *guestv1alpha1.SignalRequest) (*guestv1alpha1.SignalResponse, error) {
	a.mu.Lock()
	a.signals = append(a.signals, r)
	a.mu.Unlock()
	if err := a.failure("Signal"); err != nil {
		return nil, err
	}
	return &guestv1alpha1.SignalResponse{}, nil
}

// harness is a Driver whose Machines have a fake Guest Agent each, and the
// adapter over it.
type harness struct {
	driver *memory.Driver
	guest  *guestchannel.Guest
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	d := memory.NewDriver(machine.DriverInfo{Name: "inmem", Version: "1"})
	return &harness{driver: d, guest: guestchannel.NewGuest(d)}
}

// agentOf gives the Machine a fake agent on the Guest Agent's port.
func (h *harness) agentOf(t *testing.T, id machine.MachineID) *state {
	t.Helper()
	st := &state{fail: map[string]error{}, execStatus: guestv1alpha1.ExecStatus_EXEC_STATUS_STARTED}
	h.driver.ServeGuest(id, machine.GuestAgentPort, st.serve)
	t.Cleanup(func() {
		st.mu.Lock()
		defer st.mu.Unlock()
		for _, s := range st.servers {
			s.Stop()
		}
	})
	return st
}

// distinct returns n bytes in which no run repeats at a shift under n, so a
// stream that repeats or skips a run does not read the same.
func distinct(n int) string {
	b := make([]byte, n)
	x := uint32(1)
	for i := range b {
		x = x*1664525 + 1013904223
		b[i] = byte(x >> 24)
	}
	return string(b)
}

func within[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatal("timed out")
		panic("unreachable")
	}
}

var (
	addr4 = netip.MustParseAddr("10.0.0.5")
	addr6 = netip.MustParseAddr("fd00::5")
	gw4   = netip.MustParseAddr("10.0.255.254")
	gw6   = netip.MustParseAddr("fe80::1")
	res4  = netip.MustParseAddr("10.0.255.253")
	res6  = netip.MustParseAddr("fd00::53")
)

// Boot carries the whole boot description, the Machine's network with it, and
// goes to the Machine it names.
func TestBoot_SendsTheWholeDescriptionToTheMachineNamed(t *testing.T) {
	h := newHarness(t)
	a, b := h.agentOf(t, "a"), h.agentOf(t, "b")
	boot := machine.GuestBoot{
		ImageUUID:    "11111111-1111-1111-1111-111111111111",
		RootDiskUUID: "22222222-2222-2222-2222-222222222222",
		Run:          machine.ExecSpec{Command: []string{"/bin/app", "--x"}, Env: map[string]string{"K": "V"}, WorkingDir: "/srv"},
		Network:      machine.GuestNetwork{Addresses: []netip.Addr{addr4, addr6}, Gateways: []netip.Addr{gw4, gw6}, Resolvers: []netip.Addr{res4, res6}},
	}

	require.NoError(t, booted(h.guest.Boot(context.Background(), "a", boot)))

	req := a.boot
	require.NotNil(t, req)
	assert.Equal(t, boot.ImageUUID, req.GetImageUuid())
	assert.Equal(t, boot.RootDiskUUID, req.GetRootDiskUuid())
	assert.Equal(t, boot.Run.Command, req.GetRun().GetArgv())
	assert.Equal(t, boot.Run.Env, req.GetRun().GetEnv())
	assert.Equal(t, "/srv", req.GetRun().GetWorkingDir())
	assert.Equal(t, "10.0.0.5/32", req.GetNetwork().GetIpv4().GetAddress(), "the address with its prefix length")
	assert.Equal(t, "10.0.255.254", req.GetNetwork().GetIpv4().GetGateway())
	assert.Equal(t, "fd00::5/128", req.GetNetwork().GetIpv6().GetAddress())
	assert.Equal(t, "fe80::1", req.GetNetwork().GetIpv6().GetGateway())
	assert.Equal(t, []string{"10.0.255.253", "fd00::53"}, req.GetNetwork().GetResolvers())
	assert.Nil(t, b.boot, "the other Machine was not told")

	// Control: a node that serves one family tells the guest of that one.
	boot.Network = machine.GuestNetwork{Addresses: []netip.Addr{addr4}, Gateways: []netip.Addr{gw4}, Resolvers: []netip.Addr{res4}}
	require.NoError(t, booted(h.guest.Boot(context.Background(), "b", boot)))
	assert.Equal(t, "10.0.0.5/32", b.boot.GetNetwork().GetIpv4().GetAddress())
	assert.Nil(t, b.boot.GetNetwork().GetIpv6(), "a family not served gets nothing")
}

// A host directory is sent as the device tag and the mount path; a Machine with
// none sends none (ADR 0110).
func TestBoot_SendsTheHostDirectoryOnlyWhenTheMachineHasOne(t *testing.T) {
	h := newHarness(t)
	with, without := h.agentOf(t, "with"), h.agentOf(t, "without")
	boot := machine.GuestBoot{HostDirectory: &machine.HostDirectory{Path: "/srv/a", MountPath: "/work", UID: 1001, GID: 1001}}

	require.NoError(t, booted(h.guest.Boot(context.Background(), "with", boot)))
	assert.Equal(t, "host", with.boot.GetHostDirectory().GetTag())
	assert.Equal(t, "/work", with.boot.GetHostDirectory().GetMountPath())
	assert.NotContains(t, with.boot.GetHostDirectory().String(), "/srv/a", "the host path stays on the host")

	require.NoError(t, booted(h.guest.Boot(context.Background(), "without", machine.GuestBoot{})))
	assert.Nil(t, without.boot.GetHostDirectory())
}

// Boot sends the description only to an agent that serves the version the
// daemon speaks, and says which versions the refused agent served.
func TestBoot_RefusesAnAgentThatDoesNotServeTheDaemonsVersion(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	serving, other := h.agentOf(t, "serving"), h.agentOf(t, "other")
	other.apiVersions = []string{"v1beta1"}

	require.NoError(t, booted(h.guest.Boot(ctx, "serving", machine.GuestBoot{})))
	assert.NotNil(t, serving.boot, "the control: an agent serving v1alpha1 is sent the description")

	err := booted(h.guest.Boot(ctx, "other", machine.GuestBoot{}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "v1alpha1", "the version the daemon speaks")
	assert.Contains(t, err.Error(), "v1beta1", "the version the agent serves")
	assert.NotErrorIs(t, err, machine.ErrGuestUnreachable, "the agent answered")
	assert.Nil(t, other.boot, "nothing was sent to the refused agent")
}

// An agent that serves several versions, the daemon's among them, boots.
func TestBoot_AcceptsAnAgentServingSeveralVersions(t *testing.T) {
	h := newHarness(t)
	a := h.agentOf(t, "m")
	a.apiVersions = []string{"v1alpha0", "v1alpha1", "v1beta1"}

	require.NoError(t, booted(h.guest.Boot(context.Background(), "m", machine.GuestBoot{})))
	assert.NotNil(t, a.boot)

	// Control: the same list without the daemon's version is refused.
	b := h.agentOf(t, "n")
	b.apiVersions = []string{"v1alpha0", "v1beta1"}
	require.Error(t, booted(h.guest.Boot(context.Background(), "n", machine.GuestBoot{})))
	assert.Nil(t, b.boot)
}

// CatchUp carries the restore, the entropy, the host's time and the whole
// network: an empty one would remove the Machine's addresses.
func TestCatchUp_SendsTheWholeRequest(t *testing.T) {
	h := newHarness(t)
	a := h.agentOf(t, "a")
	when := time.Unix(1_700_000_000, 123)
	err := h.guest.CatchUp(context.Background(), "a", machine.CatchUp{
		RestoreID: "r-1",
		Entropy:   []byte("0123456789abcdef0123456789abcdef"),
		HostTime:  when,
		Network:   machine.GuestNetwork{Addresses: []netip.Addr{addr4, addr6}, Gateways: []netip.Addr{gw4, gw6}, Resolvers: []netip.Addr{res4}},
	})
	require.NoError(t, err)

	req := a.catchUp
	require.NotNil(t, req)
	assert.Equal(t, "r-1", req.GetRestoreId())
	assert.Equal(t, []byte("0123456789abcdef0123456789abcdef"), req.GetEntropy())
	assert.Equal(t, when.UnixNano(), req.GetHostUnixNanos())
	assert.Equal(t, "10.0.0.5/32", req.GetNetwork().GetIpv4().GetAddress())
	assert.Equal(t, "10.0.255.254", req.GetNetwork().GetIpv4().GetGateway())
	assert.Equal(t, "fd00::5/128", req.GetNetwork().GetIpv6().GetAddress())
	assert.Equal(t, "fe80::1", req.GetNetwork().GetIpv6().GetGateway())
	assert.Equal(t, []string{"10.0.255.253"}, req.GetNetwork().GetResolvers())
}

// Each status the agent sends is its own record status; a status the daemon
// does not know is an error and not a guess.
func TestExec_MapsEachStatus(t *testing.T) {
	tests := []struct {
		sent guestv1alpha1.ExecStatus
		want machine.ExecStatus
		bad  bool
	}{
		{guestv1alpha1.ExecStatus_EXEC_STATUS_NOT_STARTED, machine.ExecNotStarted, false},
		{guestv1alpha1.ExecStatus_EXEC_STATUS_STARTED, machine.ExecStarted, false},
		{guestv1alpha1.ExecStatus_EXEC_STATUS_EXITED, machine.ExecExited, false},
		{guestv1alpha1.ExecStatus_EXEC_STATUS_CUT_SHORT, machine.ExecCutShort, false},
		{guestv1alpha1.ExecStatus_EXEC_STATUS_UNSPECIFIED, 0, true},
		{guestv1alpha1.ExecStatus(99), 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.sent.String(), func(t *testing.T) {
			h := newHarness(t)
			a := h.agentOf(t, "m")
			a.execStatus = tt.sent
			rec, err := h.guest.Exec(context.Background(), "m", "x", machine.ExecSpec{Command: []string{"ls", "-l"}, Env: map[string]string{"A": "b"}, WorkingDir: "/w", User: "app:staff", AdditionalGIDs: []uint32{0, 2000}, Stdin: true, TimeoutSeconds: 30, HoldOutput: true, ProcessGroup: true})
			if tt.bad {
				require.Error(t, err)
				assert.NotErrorIs(t, err, machine.ErrGuestUnreachable)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, machine.ExecRecord{ID: "x", Status: tt.want, Reason: "why", ExitCode: 3, TermSignal: 9, TimedOut: true}, rec)
			assert.Equal(t, "x", a.exec.GetExecId())
			assert.True(t, a.exec.GetStdin())
			assert.True(t, a.exec.GetHoldOutput())
			assert.True(t, a.exec.GetProcessGroup())
			assert.Equal(t, uint32(30), a.exec.GetTimeoutSeconds())
			assert.Equal(t, []string{"ls", "-l"}, a.exec.GetArgv())
			assert.Equal(t, map[string]string{"A": "b"}, a.exec.GetEnv())
			assert.Equal(t, "/w", a.exec.GetWorkingDir())
			assert.Equal(t, "app:staff", a.exec.GetUser())
			assert.Equal(t, []uint32{0, 2000}, a.exec.GetAdditionalGids())
		})
	}
}

// The time the agent stamped on a record reaches the daemon's record as the
// agent sent it, in a start's answer and in the final record of an output read;
// a record with no time maps to none.
func TestExec_CarriesTheTimeTheAgentStamped(t *testing.T) {
	stamped := time.Date(2026, 11, 11, 12, 34, 56, 123456789, time.UTC)
	for _, tt := range []struct {
		name string
		sent *timestamppb.Timestamp
		want time.Time
	}{
		{"a time", timestamppb.New(stamped), stamped},
		{"no time", nil, time.Time{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			a := h.agentOf(t, "m")
			a.execStatus = guestv1alpha1.ExecStatus_EXEC_STATUS_EXITED
			a.endedAt = tt.sent

			started, err := h.guest.Exec(context.Background(), "m", "x", machine.ExecSpec{Command: []string{"ls"}})
			require.NoError(t, err)
			read, err := h.guest.ReadExecOutput(context.Background(), "m", "x", machine.OutputRead{}, func(machine.OutputChunk) error { return nil })
			require.NoError(t, err)

			assert.True(t, tt.want.Equal(started.EndedAt), "the start's answer: %v", started.EndedAt)
			assert.True(t, tt.want.Equal(read.EndedAt), "the output read's record: %v", read.EndedAt)
		})
	}
}

// Output chunks keep their stream and offset, and the stream ends with the
// record.
func TestReadExecOutput_MapsStreamsAndTheRecord(t *testing.T) {
	for _, tt := range []struct {
		sent guestv1alpha1.OutputStream
		want machine.OutputStream
		bad  bool
	}{
		{guestv1alpha1.OutputStream_OUTPUT_STREAM_STDOUT, machine.OutputStdout, false},
		{guestv1alpha1.OutputStream_OUTPUT_STREAM_STDERR, machine.OutputStderr, false},
		{guestv1alpha1.OutputStream_OUTPUT_STREAM_UNSPECIFIED, 0, true},
	} {
		t.Run(tt.sent.String(), func(t *testing.T) {
			h := newHarness(t)
			a := h.agentOf(t, "m")
			a.output, a.outStream = []byte(strings.Repeat("x", 150)), tt.sent
			var got []machine.OutputChunk
			rec, err := h.guest.ReadExecOutput(context.Background(), "m", "x", machine.OutputRead{After: 100}, func(c machine.OutputChunk) error {
				got = append(got, c)
				return nil
			})
			if tt.bad {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, []machine.OutputChunk{{Stream: tt.want, Offset: 100, Data: []byte(strings.Repeat("x", 50))}}, got)
			assert.Equal(t, machine.ExecRecord{ID: "x", Status: machine.ExecExited, ExitCode: 7}, rec)
			assert.Equal(t, []uint64{100}, a.outAfter)
		})
	}
}

// ADR 0075: Boot returns the user the agent resolved the entrypoint's to, and
// nothing when the agent reports none.
func TestBoot_ReturnsTheUserTheAgentReports(t *testing.T) {
	h := newHarness(t)
	h.agentOf(t, "a").entrypoint = &guestv1alpha1.Ids{Uid: 1000, Gid: 2000}

	got, err := h.guest.Boot(context.Background(), "a", machine.GuestBoot{})
	require.NoError(t, err)
	assert.Equal(t, &machine.IDs{UID: 1000, GID: 2000}, got.Entrypoint)

	// Control: an agent that reports no user, as one older than the field.
	h.agentOf(t, "b")
	got, err = h.guest.Boot(context.Background(), "b", machine.GuestBoot{})
	require.NoError(t, err)
	assert.Nil(t, got.Entrypoint, "an agent that reports no user gives none, not root")
}

// ADR 0118 item 12: Boot's Hello names the features the daemon serves, and
// Boot returns the agent's version and the features it answered, keeping only
// those the daemon asked for. An agent older than every feature answers none.
func TestBoot_NegotiatesTheFeaturesAndReturnsTheAgent(t *testing.T) {
	for _, tt := range []struct {
		name     string
		answered []string
		want     []string
	}{
		{"an agent that serves the terminal", []string{"terminal/v1"}, []string{"terminal/v1"}},
		{"an agent that answers a feature it was not asked for", []string{"display/v1", "terminal/v1"}, []string{"terminal/v1"}},
		{"an agent older than every feature", nil, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			a := h.agentOf(t, "m")
			a.features = tt.answered

			got, err := h.guest.Boot(context.Background(), "m", machine.GuestBoot{})
			require.NoError(t, err)
			assert.Equal(t, machine.GuestAgent{Version: "9.9.9", Features: tt.want}, got.Agent)
			assert.Equal(t, []string{"terminal/v1", "remove-file/v1", "plugins/v1", "containers/v1", "claims/v1", "hold-output/v1", "shared-memory/v1", "process-group/v1", "drivers/v1", "whole-read/v1"}, a.hello.GetFeatures(), "the daemon names what it serves")
		})
	}
}

// An exec on a terminal carries its size to the agent, and one on pipes none.
func TestExec_SendsTheTerminal(t *testing.T) {
	h := newHarness(t)
	a := h.agentOf(t, "m")

	_, err := h.guest.Exec(context.Background(), "m", "t", machine.ExecSpec{Command: []string{"sh"}, Terminal: &machine.TerminalSize{Rows: 24, Columns: 80}})
	require.NoError(t, err)
	assert.Equal(t, uint32(24), a.exec.GetTerminal().GetRows())
	assert.Equal(t, uint32(80), a.exec.GetTerminal().GetColumns())

	// Control: a command on pipes sends no terminal.
	_, err = h.guest.Exec(context.Background(), "m", "p", machine.ExecSpec{Command: []string{"sh"}})
	require.NoError(t, err)
	assert.Nil(t, a.exec.GetTerminal())
}

// A resize carries the exec and the size, and the agent's refusals map as for
// the other exec calls: an exec it does not hold is absent, and one that ended
// or runs on no terminal is not running.
func TestResizeTerminal_SendsTheSizeAndMapsTheAgentsAnswer(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	a := h.agentOf(t, "m")
	require.NoError(t, h.guest.ResizeTerminal(ctx, "m", "x", machine.TerminalSize{Rows: 50, Columns: 132}))
	require.Len(t, a.resizes, 1)
	assert.Equal(t, "x", a.resizes[0].GetExecId())
	assert.Equal(t, uint32(50), a.resizes[0].GetSize().GetRows())
	assert.Equal(t, uint32(132), a.resizes[0].GetSize().GetColumns())

	a.fail["ResizeTerminal"] = status.Error(codes.NotFound, "no such exec")
	require.ErrorIs(t, h.guest.ResizeTerminal(ctx, "m", "x", machine.TerminalSize{Rows: 1, Columns: 1}), machine.ErrExecAbsent)
	a.fail["ResizeTerminal"] = status.Error(codes.FailedPrecondition, "no terminal")
	require.ErrorIs(t, h.guest.ResizeTerminal(ctx, "m", "x", machine.TerminalSize{Rows: 1, Columns: 1}), machine.ErrExecNotRunning)
}

// ADR 0075: a write and a patch carry the owner they were given, and none
// when they were given none.
func TestWriteFileAndPatchFile_SendTheOwner(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	a := h.agentOf(t, "m")
	a.patchOut = guestv1alpha1.PatchOutcome_PATCH_OUTCOME_APPLIED
	owner := &machine.IDs{UID: 1000, GID: 2000}

	require.NoError(t, h.guest.WriteFile(ctx, "m", "/f", owner, strings.NewReader("c")))
	assert.Equal(t, uint32(1000), a.writeStart.GetOwner().GetUid())
	assert.Equal(t, uint32(2000), a.writeStart.GetOwner().GetGid())
	_, err := h.guest.PatchFile(ctx, "m", "/f", "sha256:b", "sha256:e", owner, []byte("p"))
	require.NoError(t, err)
	assert.Equal(t, uint32(1000), a.patch.GetOwner().GetUid())
	assert.Equal(t, uint32(2000), a.patch.GetOwner().GetGid())

	// Control: no owner sends none, which the agent reads as keeping the
	// file's.
	require.NoError(t, h.guest.WriteFile(ctx, "m", "/f", nil, strings.NewReader("c")))
	assert.Nil(t, a.writeStart.GetOwner())
	_, err = h.guest.PatchFile(ctx, "m", "/f", "sha256:b", "sha256:e", nil, []byte("p"))
	require.NoError(t, err)
	assert.Nil(t, a.patch.GetOwner())
}

func TestPatchFile_MapsEachOutcome(t *testing.T) {
	for _, tt := range []struct {
		sent guestv1alpha1.PatchOutcome
		want machine.PatchOutcome
		bad  bool
	}{
		{guestv1alpha1.PatchOutcome_PATCH_OUTCOME_APPLIED, machine.PatchApplied, false},
		{guestv1alpha1.PatchOutcome_PATCH_OUTCOME_ALREADY_APPLIED, machine.PatchAlreadyApplied, false},
		{guestv1alpha1.PatchOutcome_PATCH_OUTCOME_UNSPECIFIED, 0, true},
	} {
		t.Run(tt.sent.String(), func(t *testing.T) {
			h := newHarness(t)
			a := h.agentOf(t, "m")
			a.patchOut = tt.sent
			got, err := h.guest.PatchFile(context.Background(), "m", "/f", "sha256:b", "sha256:e", nil, []byte("p"))
			if tt.bad {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, "/f", a.patch.GetPath())
			assert.Equal(t, "sha256:b", a.patch.GetBaseDigest())
			assert.Equal(t, "sha256:e", a.patch.GetExpectedDigest())
			assert.Equal(t, []byte("p"), a.patch.GetPatch())
		})
	}
}

// Terminate sends one request, which carries no signal, and a connection that
// breaks before the answer is repeated on another: the agent takes a repeat.
func TestRemoveFile_SendsThePath(t *testing.T) {
	h := newHarness(t)
	a := h.agentOf(t, "m")

	require.NoError(t, h.guest.RemoveFile(context.Background(), "m", "/work/a.txt"))
	assert.Equal(t, []string{"/work/a.txt"}, a.removes)
}

func TestTerminate_SendsOneRequestAndRepeatsAfterAReset(t *testing.T) {
	ctx := context.Background()

	t.Run("one request on one connection", func(t *testing.T) {
		h := newHarness(t)
		a := h.agentOf(t, "m")
		require.NoError(t, h.guest.Terminate(ctx, "m"))
		assert.Equal(t, 1, a.terminates)
		assert.Equal(t, 1, a.connections())
	})

	t.Run("a reset connection is replaced", func(t *testing.T) {
		h := newHarness(t)
		a := h.agentOf(t, "m")
		a.dropOnConnect = func(n int) bool { return n == 1 }
		require.NoError(t, h.guest.Terminate(ctx, "m"))
		assert.Equal(t, 1, a.terminates, "the first connection never reached the agent")
		assert.Equal(t, 2, a.connections())
	})

	t.Run("a Machine whose guest port nothing serves is unreachable", func(t *testing.T) {
		h := newHarness(t)
		require.ErrorIs(t, h.guest.Terminate(ctx, "absent"), machine.ErrGuestUnreachable)
	})
}

// FindDisk and ReleaseDisk send the disk's ID, and a connection that breaks
// before the answer is replaced.
func TestDisks_SendTheDiskNamed(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	a := h.agentOf(t, "m")
	require.NoError(t, h.guest.FindDisk(ctx, "m", machine.DiskAttachment{Disk: "scratch"}))
	require.NoError(t, h.guest.ReleaseDisk(ctx, "m", "scratch"))
	assert.Equal(t, []string{"find:scratch", "release:scratch"}, a.disks)

	h = newHarness(t)
	a = h.agentOf(t, "m")
	a.dropOnConnect = func(n int) bool { return n == 1 }
	require.NoError(t, h.guest.ReleaseDisk(ctx, "m", "scratch"))
	assert.Equal(t, []string{"release:scratch"}, a.disks)
	assert.Equal(t, 2, a.connections())
}

// A connection that breaks before the answer is replaced: the calls repeat safely.
func TestSharedMemory_IsFoundAndReleased(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	a := h.agentOf(t, "m")
	a.dropOnConnect = func(n int) bool { return n == 1 }
	require.NoError(t, h.guest.FindSharedMemory(ctx, "m"))
	require.NoError(t, h.guest.ReleaseSharedMemory(ctx, "m"))
	assert.Equal(t, []string{"find", "release"}, a.sharedMemory)
}

func TestApplyPlugins_SendsWhenEachServiceIsStartedAgain(t *testing.T) {
	h := newHarness(t)
	a := h.agentOf(t, "m")
	_, err := h.guest.ApplyPlugins(context.Background(), "m", []machine.GuestPlugin{{Name: "p", Services: []machine.PluginService{
		{Name: "none"}, {Name: "failed", Restart: machine.RestartOnFailure}, {Name: "driver", Restart: machine.RestartAlways},
	}}})
	require.NoError(t, err)
	require.Len(t, a.plugins, 1)
	var got []guestv1alpha1.RestartPolicy
	for _, s := range a.plugins[0].GetPlugins()[0].GetServices() {
		got = append(got, s.GetRestart())
	}
	assert.Equal(t, []guestv1alpha1.RestartPolicy{
		guestv1alpha1.RestartPolicy_RESTART_POLICY_NO, guestv1alpha1.RestartPolicy_RESTART_POLICY_ON_FAILURE, guestv1alpha1.RestartPolicy_RESTART_POLICY_ALWAYS,
	}, got)
}

func TestApplyPlugins_ReadsHowOftenEachServiceWasStartedAgainAndHowItEnded(t *testing.T) {
	h := newHarness(t)
	h.agentOf(t, "m").running = []*guestv1alpha1.RunningService{
		{Plugin: "p", Service: "steady", ExecId: "service/p/steady/1"},
		{Plugin: "p", Service: "screen", ExecId: "service/p/screen/5", Restarts: 3, LastEnd: &guestv1alpha1.ExecRecord{
			ExecId: "service/p/screen/4", Status: guestv1alpha1.ExecStatus_EXEC_STATUS_EXITED, ExitCode: 7,
		}},
	}
	got, err := h.guest.ApplyPlugins(context.Background(), "m", nil)
	require.NoError(t, err)
	assert.Equal(t, []machine.PluginServiceExec{
		{Plugin: "p", Service: "steady", Exec: "service/p/steady/1"},
		{Plugin: "p", Service: "screen", Exec: "service/p/screen/5", Restarts: 3, LastEnd: &machine.ExecRecord{ID: "service/p/screen/4", Status: machine.ExecExited, ExitCode: 7}},
	}, got)
}

// GrowDisk sends the disk named and returns the size the agent reports, and a
// connection that breaks before the answer is replaced: the call repeats safely.
func TestGrowDisk_SendsTheDiskNamedAndReturnsTheDevicesSize(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	a := h.agentOf(t, "m")
	size, err := h.guest.GrowDisk(ctx, "m", "scratch")
	require.NoError(t, err)
	assert.Equal(t, uint64(8<<20), size)
	assert.Equal(t, []string{"grow:scratch"}, a.disks)

	h = newHarness(t)
	a = h.agentOf(t, "m")
	a.dropOnConnect = func(n int) bool { return n == 1 }
	size, err = h.guest.GrowDisk(ctx, "m", "scratch")
	require.NoError(t, err)
	assert.Equal(t, uint64(8<<20), size)
	assert.Equal(t, []string{"grow:scratch"}, a.disks)
	assert.Equal(t, 2, a.connections())
}

// OnlineVcpus sends the count wanted and returns the counts the agent reports,
// and a connection that breaks before the answer is replaced: the call repeats
// safely.
func TestOnlineVcpus_SendsTheCountAndReturnsTheGuestsSize(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	a := h.agentOf(t, "m")
	size, err := h.guest.OnlineVcpus(ctx, "m", 4)
	require.NoError(t, err)
	assert.Equal(t, machine.GuestSize{VCPUs: 4, MemoryBytes: 512 << 20}, size)
	assert.Equal(t, []uint32{4}, a.onlined)

	h = newHarness(t)
	a = h.agentOf(t, "m")
	a.dropOnConnect = func(n int) bool { return n == 1 }
	size, err = h.guest.OnlineVcpus(ctx, "m", 3)
	require.NoError(t, err)
	assert.Equal(t, uint32(3), size.VCPUs)
	assert.Equal(t, []uint32{3}, a.onlined)
	assert.Equal(t, 2, a.connections())
}

// Each status of the agent becomes the error the port promises, by what the
// call was doing. The rows whose want is nil are controls: a status that must
// not become that sentinel.
func TestErrors_AreMappedToThePortsErrors(t *testing.T) {
	ctx := context.Background()
	st := func(c codes.Code, msg string) error { return status.Error(c, msg) }
	detailed := func(c codes.Code, msg string, d protoadapt.MessageV1) error {
		withDetail, err := status.New(c, msg).WithDetails(d)
		require.NoError(t, err)
		return withDetail.Err()
	}
	calls := map[string]func(h *harness) error{
		"Health": func(h *harness) error { return h.guest.Health(ctx, "m") },
		"Boot": func(h *harness) error {
			return booted(h.guest.Boot(ctx, "m", machine.GuestBoot{}))
		},
		"CatchUp":             func(h *harness) error { return h.guest.CatchUp(ctx, "m", machine.CatchUp{}) },
		"Terminate":           func(h *harness) error { return h.guest.Terminate(ctx, "m") },
		"FindDisk":            func(h *harness) error { return h.guest.FindDisk(ctx, "m", machine.DiskAttachment{Disk: "d"}) },
		"ReleaseDisk":         func(h *harness) error { return h.guest.ReleaseDisk(ctx, "m", "d") },
		"FindSharedMemory":    func(h *harness) error { return h.guest.FindSharedMemory(ctx, "m") },
		"ReleaseSharedMemory": func(h *harness) error { return h.guest.ReleaseSharedMemory(ctx, "m") },
		"OnlineVcpus": func(h *harness) error {
			_, err := h.guest.OnlineVcpus(ctx, "m", 2)
			return err
		},
		"Exec": func(h *harness) error {
			_, err := h.guest.Exec(ctx, "m", "x", machine.ExecSpec{})
			return err
		},
		"ReadExecOutput": func(h *harness) error {
			_, err := h.guest.ReadExecOutput(ctx, "m", "x", machine.OutputRead{}, func(machine.OutputChunk) error { return nil })
			return err
		},
		"ReadFile": func(h *harness) error {
			return h.guest.ReadFile(ctx, "m", "/f", func([]byte) error { return nil })
		},
		"WriteFile": func(h *harness) error { return h.guest.WriteFile(ctx, "m", "/f", nil, strings.NewReader("c")) },
		"PatchFile": func(h *harness) error {
			_, err := h.guest.PatchFile(ctx, "m", "/f", "b", "e", nil, nil)
			return err
		},
		"Signal": func(h *harness) error { return h.guest.Signal(ctx, "m", "x", 15) },
		"WriteExecInput": func(h *harness) error {
			_, err := h.guest.WriteExecInput(ctx, "m", "x", 0, []byte("a"), false)
			return err
		},
		"RemoveFile": func(h *harness) error { return h.guest.RemoveFile(ctx, "m", "/f") },
		"ListFiles": func(h *harness) error {
			return h.guest.ListFiles(ctx, "m", "/", func([]machine.FileEntry) error { return nil })
		},
		"SearchFiles": func(h *harness) error {
			return h.guest.SearchFiles(ctx, "m", "/", "*", func([]string) error { return nil })
		},
	}
	sentinels := []error{machine.ErrExecAbsent, machine.ErrFileAbsent, machine.ErrNotRegular, machine.ErrPatchPrecondition, machine.ErrGuestUnreachable, machine.ErrDiskInUse, machine.ErrDiskUnknown, machine.ErrExecNotRunning, machine.ErrSignalInvalid, machine.ErrInputInvalid, machine.ErrNotDirectory, machine.ErrPatternInvalid, machine.ErrExecLimit, machine.ErrDirectoryNotEmpty, machine.ErrFileChanged}
	tests := []struct {
		name   string
		call   string
		answer error
		want   error // a sentinel, or nil when none may match
		check  func(t *testing.T, err error)
	}{
		{name: "a start past the most commands", call: "Exec", answer: st(codes.ResourceExhausted, "16 running"), want: machine.ErrExecLimit},
		{name: "an exec that is not held", call: "Exec", answer: st(codes.NotFound, "not found: exec x"), want: machine.ErrExecAbsent},
		{name: "output of an exec that is not held", call: "ReadExecOutput", answer: st(codes.NotFound, "not found: exec x"), want: machine.ErrExecAbsent},
		// Signal: the code and the call decide, as for a patch; a guest that has
		// not booted is the one precondition that is not a command that ended.
		{name: "a signal to an exec that is not held", call: "Signal", answer: st(codes.NotFound, "not found: exec x"), want: machine.ErrExecAbsent},
		{name: "a signal to a command that has ended", call: "Signal", answer: st(codes.FailedPrecondition, "exec x is not running"), want: machine.ErrExecNotRunning},
		{name: "a signal to a guest that has not booted", call: "Signal", answer: detailed(codes.FailedPrecondition, "x", &guestv1alpha1.NotBooted{State: guestv1alpha1.BootState_BOOT_STATE_PENDING})},
		{name: "a number that is not a signal", call: "Signal", answer: st(codes.InvalidArgument, "invalid request: 99 is not a signal number"), want: machine.ErrSignalInvalid},
		{name: "input to an exec that is not held", call: "WriteExecInput", answer: st(codes.NotFound, "not found: exec x"), want: machine.ErrExecAbsent},
		{name: "input to a command that has ended or has none", call: "WriteExecInput", answer: st(codes.FailedPrecondition, "exec x is not running"), want: machine.ErrExecNotRunning},
		{name: "input past what the agent has taken", call: "WriteExecInput", answer: st(codes.InvalidArgument, "invalid request: offset 9 is beyond the 3 bytes of input taken"), want: machine.ErrInputInvalid},
		{name: "a signal the kernel refused", call: "Signal", answer: st(codes.Internal, "signal exec x: EPERM")},
		{name: "the same code on an exec is not a signal number", call: "Exec", answer: st(codes.InvalidArgument, "invalid request: x")},
		// A pattern the agent refuses is the caller's, for a search only: the same
		// code on a listing is not.
		{name: "a pattern the agent refuses", call: "SearchFiles", answer: st(codes.InvalidArgument, `invalid request: pattern "[a": unclosed character class; missing ']'`), want: machine.ErrPatternInvalid},
		{name: "the same code on a listing is not a pattern", call: "ListFiles", answer: st(codes.InvalidArgument, "invalid request: path f is not absolute")},
		{name: "a path that names nothing, listed", call: "ListFiles", answer: st(codes.NotFound, "not found: /"), want: machine.ErrFileAbsent},
		{name: "a file where a directory is needed, listed", call: "ListFiles", answer: detailed(codes.InvalidArgument, "x", &guestv1alpha1.WrongFileKind{Path: "/f", Expected: guestv1alpha1.EntryKind_ENTRY_KIND_DIRECTORY}), want: machine.ErrNotDirectory},
		{name: "a path that names nothing, read", call: "ReadFile", answer: st(codes.NotFound, "not found: /f"), want: machine.ErrFileAbsent},
		{name: "a path that names nothing, patched", call: "PatchFile", answer: st(codes.NotFound, "not found: /f"), want: machine.ErrFileAbsent},
		{name: "a path that names nothing, searched", call: "SearchFiles", answer: st(codes.NotFound, "not found: /"), want: machine.ErrFileAbsent},
		// WrongFileKind. The controls: the same code with no detail maps by its
		// code alone, even where the message says what a detail would, and a
		// detail naming another kind of file is not a file that is not regular.
		{name: "a file that is not a regular file, read", call: "ReadFile", answer: detailed(codes.InvalidArgument, "x", &guestv1alpha1.WrongFileKind{Path: "/f", Expected: guestv1alpha1.EntryKind_ENTRY_KIND_FILE}), want: machine.ErrNotRegular},
		{name: "a file that is not a regular file, written", call: "WriteFile", answer: detailed(codes.InvalidArgument, "x", &guestv1alpha1.WrongFileKind{Path: "/f", Expected: guestv1alpha1.EntryKind_ENTRY_KIND_FILE}), want: machine.ErrNotRegular},
		{name: "a file where a directory is needed", call: "SearchFiles", answer: detailed(codes.InvalidArgument, "x", &guestv1alpha1.WrongFileKind{Path: "/f", Expected: guestv1alpha1.EntryKind_ENTRY_KIND_DIRECTORY}), want: machine.ErrNotDirectory},
		{name: "the same code with no detail", call: "ReadFile", answer: st(codes.InvalidArgument, "invalid request: /f is not a regular file")},
		{name: "invalid input is not a missing file", call: "ReadFile", answer: st(codes.InvalidArgument, "invalid request: path f is not absolute")},
		{name: "a file that changed while it was read", call: "ReadFile", answer: detailed(codes.Aborted, "x", &guestv1alpha1.FileChanged{Path: "/f"}), want: machine.ErrFileChanged},
		{name: "the same code with no detail is not a change", call: "ReadFile", answer: st(codes.Aborted, "/f changed while it was read")},
		// Patch: a precondition with no detail is the digests' by its code and
		// call, whatever its message says; one with NotBooted is not.
		{name: "a path that names nothing, removed", call: "RemoveFile", answer: st(codes.NotFound, "not found: /f"), want: machine.ErrFileAbsent},
		{name: "a directory that is not empty, removed", call: "RemoveFile", answer: st(codes.FailedPrecondition, "precondition failed: /f is a directory that is not empty"), want: machine.ErrDirectoryNotEmpty},
		{name: "a removal to a guest that has not booted", call: "RemoveFile", answer: detailed(codes.FailedPrecondition, "x", &guestv1alpha1.NotBooted{State: guestv1alpha1.BootState_BOOT_STATE_PENDING})},
		{name: "a link at an inner component, removed", call: "RemoveFile", answer: detailed(codes.InvalidArgument, "x", &guestv1alpha1.WrongFileKind{Path: "/l", Expected: guestv1alpha1.EntryKind_ENTRY_KIND_DIRECTORY}), want: machine.ErrNotDirectory},
		{name: "a patch whose file is at neither digest", call: "PatchFile", answer: st(codes.FailedPrecondition, "x"), want: machine.ErrPatchPrecondition},
		{name: "a patch precondition whose message talks of booting", call: "PatchFile", answer: st(codes.FailedPrecondition, "the guest has not booted"), want: machine.ErrPatchPrecondition},
		{name: "a patch to a guest that has not booted", call: "PatchFile", answer: detailed(codes.FailedPrecondition, "x", &guestv1alpha1.NotBooted{State: guestv1alpha1.BootState_BOOT_STATE_PENDING})},
		{name: "a patch to a guest that failed to boot", call: "PatchFile", answer: detailed(codes.FailedPrecondition, "x", &guestv1alpha1.NotBooted{State: guestv1alpha1.BootState_BOOT_STATE_FAILED})},
		{name: "an exec to a guest that has not booted", call: "Exec", answer: detailed(codes.FailedPrecondition, "x", &guestv1alpha1.NotBooted{State: guestv1alpha1.BootState_BOOT_STATE_PENDING})},
		// Terminate: a refusal is an answer, so it is not an agent that could
		// not be reached, which the lifecycle falls back from.
		{name: "a terminate the agent refuses", call: "Terminate", answer: st(codes.FailedPrecondition, "this agent is not the guest's init and cannot stop it")},
		{name: "a terminate to an agent that is gone", call: "Terminate", answer: st(codes.Unavailable, "transport is closing"), want: machine.ErrGuestUnreachable},
		// Disks: the DiskInUse detail is the in-use answer, and the same code with
		// no detail is not; NotFound is an unknown disk for the disk calls only.
		{name: "a disk the guest is using", call: "ReleaseDisk", answer: detailed(codes.FailedPrecondition, "x", &guestv1alpha1.DiskInUse{DiskId: "d"}), want: machine.ErrDiskInUse},
		{name: "a precondition with no detail, whatever the message says", call: "ReleaseDisk", answer: st(codes.FailedPrecondition, "the disk is in use")},
		{name: "a disk the guest has no record of", call: "ReleaseDisk", answer: st(codes.NotFound, "not found: disk d"), want: machine.ErrDiskUnknown},
		{name: "a disk to find that is not found", call: "FindDisk", answer: st(codes.NotFound, "not found: disk d"), want: machine.ErrDiskUnknown},
		{name: "shared memory that did not appear in the guest", call: "FindSharedMemory", answer: st(codes.Internal, "no shared memory appeared")},
		{name: "shared memory to release to an agent that is gone", call: "ReleaseSharedMemory", answer: st(codes.Unavailable, "transport is closing"), want: machine.ErrGuestUnreachable},
		{name: "a find that failed in the guest", call: "FindDisk", answer: st(codes.Internal, "no new device appeared")},
		{name: "a release to an agent that is gone", call: "ReleaseDisk", answer: st(codes.Unavailable, "transport is closing"), want: machine.ErrGuestUnreachable},
		// OnlineVcpus: a refusal or a failure in the guest is an answer, and
		// only a lost agent is unreachable.
		{name: "a vCPU count the agent refuses", call: "OnlineVcpus", answer: st(codes.InvalidArgument, "invalid request: vcpus must be at least 1")},
		{name: "a vCPU online that failed in the guest", call: "OnlineVcpus", answer: st(codes.Internal, "cpu1: online: busy")},
		{name: "a vCPU online whose agent is gone", call: "OnlineVcpus", answer: st(codes.Unavailable, "transport is closing"), want: machine.ErrGuestUnreachable},
		{name: "a connection the agent lost", call: "Health", answer: st(codes.Unavailable, "transport is closing"), want: machine.ErrGuestUnreachable},
		// ExecOutputGone, with the same code and no detail as the control.
		{
			name: "output the agent no longer holds", call: "ReadExecOutput",
			answer: detailed(codes.OutOfRange, "x", &guestv1alpha1.ExecOutputGone{EarliestOffset: 4096}),
			check: func(t *testing.T, err error) {
				var gone *machine.OutputGoneError
				require.ErrorAs(t, err, &gone)
				assert.Equal(t, uint64(4096), gone.Earliest)
			},
		},
		{name: "out of range with no detail, whatever the message says", call: "ReadExecOutput", answer: st(codes.OutOfRange, "output before offset 4096 is no longer held; the earliest held offset is 4096")},
		// BootFailed, with the same code and a message naming a step as controls.
		{
			name: "a failed boot step", call: "Boot",
			answer: detailed(codes.Internal, "x", &guestv1alpha1.BootFailed{Step: guestv1alpha1.BootStep_BOOT_STEP_MOUNT_IMAGE, Detail: "no device carries the UUID"}),
			check: func(t *testing.T, err error) {
				var step *machine.BootStepError
				require.ErrorAs(t, err, &step)
				assert.Equal(t, "mount the image", step.Step)
				assert.Equal(t, "no device carries the UUID", step.Detail)
			},
		},
		{
			name: "a repeat of a boot that failed", call: "Boot",
			answer: detailed(codes.FailedPrecondition, "x", &guestv1alpha1.BootFailed{Step: guestv1alpha1.BootStep_BOOT_STEP_OVERLAY, Detail: "busy"}),
			check: func(t *testing.T, err error) {
				var step *machine.BootStepError
				require.ErrorAs(t, err, &step)
				assert.Equal(t, "overlay the root disk", step.Step)
			},
		},
		{name: "an internal failure with no detail, whatever the message says", call: "Boot", answer: st(codes.Internal, "boot step mount the image: no device carries the UUID")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			a := h.agentOf(t, "m")
			a.fail[tt.call] = tt.answer
			err := calls[tt.call](h)
			require.Error(t, err)
			if tt.check != nil {
				tt.check(t, err)
				return
			}
			for _, s := range sentinels {
				if s == tt.want {
					assert.ErrorIs(t, err, s)
				} else {
					assert.NotErrorIs(t, err, s)
				}
			}
			var step *machine.BootStepError
			assert.False(t, errors.As(err, &step), "no boot step is named")
			var gone *machine.OutputGoneError
			assert.False(t, errors.As(err, &gone))
		})
	}

	t.Run("control: with nothing failing every call succeeds", func(t *testing.T) {
		for name, call := range calls {
			h := newHarness(t)
			a := h.agentOf(t, "m")
			a.patchOut = guestv1alpha1.PatchOutcome_PATCH_OUTCOME_APPLIED
			a.execStatus = guestv1alpha1.ExecStatus_EXEC_STATUS_STARTED
			assert.NoError(t, call(h), name)
		}
	})
}

// A Machine nothing serves, or whose connection cannot be opened, is a guest
// that is not reachable, for every call.
func TestUnreachable_WhenTheDriverCannotOpenAStream(t *testing.T) {
	ctx := context.Background()

	t.Run("a Machine whose guest port nothing serves", func(t *testing.T) {
		h := newHarness(t)
		h.driver.ServeGuest("m", machine.GuestAgentPort+1, func(c net.Conn) { _ = c.Close() })
		require.ErrorIs(t, h.guest.Health(ctx, "m"), machine.ErrGuestUnreachable)
		bootErr := booted(h.guest.Boot(ctx, "m", machine.GuestBoot{}))
		require.ErrorIs(t, bootErr, machine.ErrGuestUnreachable)
		require.ErrorIs(t, bootErr, machine.ErrVMMEnded)
		_, err := h.guest.Exec(ctx, "m", "x", machine.ExecSpec{})
		require.ErrorIs(t, err, machine.ErrGuestUnreachable)
		assert.Equal(t, 5, h.driver.Calls("guest-conn"), "the Driver was asked, and once more for each call's repeat, except Boot, which does not repeat when the VMM has ended")
	})

	t.Run("a failure of the Driver", func(t *testing.T) {
		h := newHarness(t)
		h.agentOf(t, "m")
		h.driver.FailAt("guest-conn", errBoom)
		require.ErrorIs(t, h.guest.Health(ctx, "m"), machine.ErrGuestUnreachable)

		// Control: the same call reaches the agent once the Driver heals.
		h.driver.Heal("guest-conn")
		require.NoError(t, h.guest.Health(ctx, "m"))
	})
}

// Every call goes to the Machine it names, on the Guest Agent's port.
func TestCalls_GoToTheMachineNamed(t *testing.T) {
	h := newHarness(t)
	a, b := h.agentOf(t, "a"), h.agentOf(t, "b")

	_, err := h.guest.Exec(context.Background(), "a", "only-a", machine.ExecSpec{Command: []string{"x"}})
	require.NoError(t, err)
	assert.Equal(t, "only-a", a.exec.GetExecId())
	assert.Nil(t, b.exec)
	_, err = h.guest.Exec(context.Background(), "b", "only-b", machine.ExecSpec{Command: []string{"x"}})
	require.NoError(t, err)
	assert.Equal(t, "only-b", b.exec.GetExecId())
	assert.Equal(t, "only-a", a.exec.GetExecId())
}

// A connection that breaks before the call is answered is replaced by another,
// and the call repeats once.
func TestCalls_RepeatOnANewConnectionAfterAReset(t *testing.T) {
	ctx := context.Background()

	t.Run("the first connection is reset", func(t *testing.T) {
		h := newHarness(t)
		a := h.agentOf(t, "m")
		a.dropOnConnect = func(n int) bool { return n == 1 }

		_, err := h.guest.Exec(ctx, "m", "x", machine.ExecSpec{Command: []string{"x"}})
		require.NoError(t, err)
		assert.Equal(t, "x", a.exec.GetExecId(), "the repeat reached the agent")
		assert.Equal(t, 2, a.connections())
		assert.Equal(t, 2, h.driver.Calls("guest-conn"))
	})

	t.Run("control: with no reset one connection serves the call", func(t *testing.T) {
		h := newHarness(t)
		a := h.agentOf(t, "m")
		_, err := h.guest.Exec(ctx, "m", "x", machine.ExecSpec{Command: []string{"x"}})
		require.NoError(t, err)
		assert.Equal(t, 1, a.connections())
	})

	t.Run("a guest that keeps resetting is not retried for ever", func(t *testing.T) {
		h := newHarness(t)
		a := h.agentOf(t, "m")
		a.dropOnConnect = func(int) bool { return true }

		require.ErrorIs(t, h.guest.Health(ctx, "m"), machine.ErrGuestUnreachable)
		assert.Equal(t, 2, a.connections(), "one repeat")
	})

	t.Run("a refusal is not a reset and is not repeated", func(t *testing.T) {
		h := newHarness(t)
		a := h.agentOf(t, "m")
		a.fail["Exec"] = status.Error(codes.InvalidArgument, "invalid request: argv is empty")
		_, err := h.guest.Exec(ctx, "m", "x", machine.ExecSpec{})
		require.Error(t, err)
		assert.Equal(t, 1, a.connections())
	})
}

// A stream cut by a reset resumes after the last byte passed on, so the caller
// sees every byte once.
func TestReadExecOutput_ResumesAfterTheLastByteAfterAReset(t *testing.T) {
	h := newHarness(t)
	a := h.agentOf(t, "m")
	want := distinct(1000)
	a.output, a.outStream, a.holdAfter = []byte(want), guestv1alpha1.OutputStream_OUTPUT_STREAM_STDOUT, 4

	var got []byte
	half := make(chan struct{})
	type result struct {
		rec machine.ExecRecord
		err error
	}
	done := make(chan result, 1)
	go func() {
		rec, err := h.guest.ReadExecOutput(context.Background(), "m", "x", machine.OutputRead{}, func(c machine.OutputChunk) error {
			assert.Equal(t, uint64(len(got)), c.Offset, "no gap and no repeat")
			got = append(got, c.Data...)
			if len(got) == 400 {
				close(half)
			}
			return nil
		})
		done <- result{rec, err}
	}()
	within(t, half)
	a.closeConn(1)

	r := within(t, done)
	require.NoError(t, r.err)
	assert.Equal(t, want, string(got))
	assert.Equal(t, machine.ExecExited, r.rec.Status)
	assert.Equal(t, []uint64{0, 400}, a.outAfter, "the second read began where the first was cut")
}

// A read of a held command whose stream breaks after a chunk ends with the
// command still started, since a read after the last byte sent would tell the
// agent that the client took it. The control is the read above, which resumes.
func TestReadExecOutput_OfAHeldCommandLeavesTheResumeToItsClient(t *testing.T) {
	h := newHarness(t)
	a := h.agentOf(t, "m")
	a.output, a.outStream, a.holdAfter = []byte(distinct(1000)), guestv1alpha1.OutputStream_OUTPUT_STREAM_STDOUT, 4

	got := 0
	half := make(chan struct{})
	done := make(chan struct{})
	var rec machine.ExecRecord
	var err error
	go func() {
		defer close(done)
		rec, err = h.guest.ReadExecOutput(context.Background(), "m", "x", machine.OutputRead{Held: true}, func(c machine.OutputChunk) error {
			if got += len(c.Data); got == 400 {
				close(half)
			}
			return nil
		})
	}()
	within(t, half)
	a.closeConn(1)

	within(t, done)
	require.NoError(t, err)
	assert.Equal(t, machine.ExecRecord{ID: "x", Status: machine.ExecStarted}, rec)
	assert.Equal(t, []uint64{0}, a.outAfter)
}

// A read that sets the tail sends it to the agent and starts where the agent
// does; once a byte was passed on, a resume after a reset asks after that byte
// and sets no tail, or the caller would see bytes twice.
func TestReadExecOutput_TailIsSentUntilAByteIsPassedOn(t *testing.T) {
	h := newHarness(t)
	a := h.agentOf(t, "m")
	all := distinct(1000)
	a.output, a.outStream, a.holdAfter = []byte(all), guestv1alpha1.OutputStream_OUTPUT_STREAM_STDOUT, 4

	var got []byte
	half := make(chan struct{})
	type result struct {
		rec machine.ExecRecord
		err error
	}
	done := make(chan result, 1)
	go func() {
		rec, err := h.guest.ReadExecOutput(context.Background(), "m", "x", machine.OutputRead{Tail: 600}, func(c machine.OutputChunk) error {
			assert.Equal(t, uint64(400+len(got)), c.Offset, "no gap and no repeat")
			got = append(got, c.Data...)
			if len(got) == 400 {
				close(half)
			}
			return nil
		})
		done <- result{rec, err}
	}()
	within(t, half)
	a.closeConn(1)

	r := within(t, done)
	require.NoError(t, r.err)
	assert.Equal(t, all[400:], string(got), "the read started 600 bytes before the end")
	assert.Equal(t, []uint64{600, 0}, a.outTail, "the resume sets no tail")
	assert.Equal(t, []uint64{0, 800}, a.outAfter, "the resume began where the first read was cut")
}

// A file read cut by a reset is read again only while nothing of it was passed
// on: a second read may find another content, which is not the rest of the first.
func TestReadFile_IsNotRepeatedOnceAChunkWasSent(t *testing.T) {
	t.Run("a reset before the first chunk is repeated", func(t *testing.T) {
		h := newHarness(t)
		a := h.agentOf(t, "m")
		a.file = []byte("content")
		a.dropOnConnect = func(n int) bool { return n == 1 }

		var got []byte
		require.NoError(t, h.guest.ReadFile(context.Background(), "m", "/f", func(c []byte) error { got = append(got, c...); return nil }))
		assert.Equal(t, "content", string(got))
		assert.Equal(t, 2, a.connections())
	})

	t.Run("a reset after a chunk is reported, not repeated", func(t *testing.T) {
		h := newHarness(t)
		a := h.agentOf(t, "m")
		a.file, a.holdAfter = []byte(distinct(1000)), 4

		var got []byte
		half := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- h.guest.ReadFile(context.Background(), "m", "/f", func(c []byte) error {
				got = append(got, c...)
				if len(got) == 400 {
					close(half)
				}
				return nil
			})
		}()
		within(t, half)
		a.closeConn(1)

		require.ErrorIs(t, within(t, done), machine.ErrGuestUnreachable)
		assert.Equal(t, distinct(400), string(got), "nothing of a second read follows the first")
	})
}

// A write sends the digest of what it sent, and a reset after its content was
// read is not repeated, since the reader cannot be read again.
func TestWriteFile_SendsTheDigestAndIsNotRepeatedOnceRead(t *testing.T) {
	ctx := context.Background()
	content := strings.Repeat("0123456789", 5000)
	sum := sha256.Sum256([]byte(content))

	t.Run("the digest of the whole content", func(t *testing.T) {
		h := newHarness(t)
		a := h.agentOf(t, "m")
		require.NoError(t, h.guest.WriteFile(ctx, "m", "/f", nil, strings.NewReader(content)))
		assert.Equal(t, content, string(a.written))
		assert.Equal(t, "sha256:"+hex.EncodeToString(sum[:]), a.digest)
	})

	t.Run("a reset before any content is read is repeated", func(t *testing.T) {
		h := newHarness(t)
		a := h.agentOf(t, "m")
		a.dropOnConnect = func(n int) bool { return n == 1 }
		require.NoError(t, h.guest.WriteFile(ctx, "m", "/f", nil, strings.NewReader(content)))
		assert.Equal(t, content, string(a.written))
	})

	t.Run("a reset after content was read is reported, not repeated", func(t *testing.T) {
		h := newHarness(t)
		a := h.agentOf(t, "m")
		a.holdWrite = true
		done := make(chan error, 1)
		go func() { done <- h.guest.WriteFile(ctx, "m", "/f", nil, strings.NewReader(content)) }()
		require.Eventually(t, func() bool { return a.connections() == 1 }, 5*time.Second, time.Millisecond)
		time.Sleep(50 * time.Millisecond) // the agent has the first chunk and holds
		a.closeConn(1)

		require.ErrorIs(t, within(t, done), machine.ErrGuestUnreachable)
		assert.Equal(t, 1, h.driver.Calls("guest-conn"), "the content was not sent again")
		assert.Empty(t, a.written, "the agent kept the old file")
	})
}

func TestSearchFiles_ARefusedPatternIsTheCallers(t *testing.T) {
	h := newHarness(t)
	a := h.agentOf(t, "m")
	a.paths = []string{"/a/x"}
	search := func(pattern string) ([]string, error) {
		var got []string
		err := h.guest.SearchFiles(context.Background(), "m", "/", pattern, func(run []string) error {
			got = append(got, run...)
			return nil
		})
		return got, err
	}

	got, err := search("**/x")
	require.NoError(t, err)
	assert.Equal(t, []string{"/a/x"}, got, "control: a pattern the agent takes is not refused")

	a.fail["SearchFiles"] = status.Error(codes.InvalidArgument, `invalid request: pattern "[a": unclosed character class; missing ']'`)
	_, err = search("[a")
	require.ErrorIs(t, err, machine.ErrPatternInvalid)
	assert.ErrorContains(t, err, `pattern "[a"`, "the reason names the pattern")
}

func TestSearchFiles_ReturnsThePaths(t *testing.T) {
	h := newHarness(t)
	a := h.agentOf(t, "m")
	a.paths = []string{"/a/x", "/b/x"}
	var got []string
	err := h.guest.SearchFiles(context.Background(), "m", "/", "**/x", func(run []string) error {
		got = append(got, run...)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"/a/x", "/b/x"}, got)
}

func TestListFiles_ReturnsTheEntriesWithKindAndSize(t *testing.T) {
	h := newHarness(t)
	a := h.agentOf(t, "m")
	a.entries = []*guestv1alpha1.FileEntry{
		{Path: "/a", Kind: guestv1alpha1.EntryKind_ENTRY_KIND_FILE, Size: 3},
		{Path: "/b", Kind: guestv1alpha1.EntryKind_ENTRY_KIND_DIRECTORY},
		{Path: "/c", Kind: guestv1alpha1.EntryKind_ENTRY_KIND_SYMLINK, Size: 1},
		{Path: "/d", Kind: guestv1alpha1.EntryKind_ENTRY_KIND_OTHER},
		{Path: "/e", Kind: guestv1alpha1.EntryKind_ENTRY_KIND_UNSPECIFIED},
	}
	var got []machine.FileEntry
	runs := 0
	err := h.guest.ListFiles(context.Background(), "m", "/", func(run []machine.FileEntry) error {
		runs++
		got = append(got, run...)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 3, runs, "one run to a message of the agent")
	assert.Equal(t, []machine.FileEntry{
		{Path: "/a", Kind: machine.EntryFile, Size: 3},
		{Path: "/b", Kind: machine.EntryDirectory},
		{Path: "/c", Kind: machine.EntrySymlink, Size: 1},
		{Path: "/d", Kind: machine.EntryOther},
		{Path: "/e", Kind: machine.EntryOther},
	}, got, "every message's entries, in order, and a kind not known is other")
}

// A listing cut by a reset is read again and the entries already passed on are
// skipped, whatever size the messages of the new connection are.
func TestListFiles_ResumesAfterAReset(t *testing.T) {
	h := newHarness(t)
	a := h.agentOf(t, "m")
	var want []string
	for i := range 10 {
		p := fmt.Sprintf("/d/f%02d", i)
		want = append(want, p)
		a.entries = append(a.entries, &guestv1alpha1.FileEntry{Path: p, Kind: guestv1alpha1.EntryKind_ENTRY_KIND_FILE})
	}
	a.holdAfter = 2 // connection 1 sends four entries and holds
	a.listRun = func(n int) int {
		if n == 1 {
			return 2
		}
		return 3 // the fourth entry falls inside the second message of the new connection
	}

	var got []string
	passed := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- h.guest.ListFiles(context.Background(), "m", "/d", func(run []machine.FileEntry) error {
			for _, e := range run {
				got = append(got, e.Path)
			}
			if len(got) == 4 {
				close(passed)
			}
			return nil
		})
	}()
	within(t, passed)
	a.closeConn(1)

	require.NoError(t, within(t, done))
	assert.Equal(t, want, got, "every entry once, in order")
	assert.Equal(t, 2, a.connections())
}

// A search cut by a reset resumes as a listing does.
func TestSearchFiles_ResumesAfterAReset(t *testing.T) {
	h := newHarness(t)
	a := h.agentOf(t, "m")
	for i := range 6 {
		a.paths = append(a.paths, fmt.Sprintf("/d/f%02d", i))
	}
	a.holdAfter = 3

	var got []string
	passed := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- h.guest.SearchFiles(context.Background(), "m", "/d", "*", func(run []string) error {
			got = append(got, run...)
			if len(got) == 3 {
				close(passed)
			}
			return nil
		})
	}()
	within(t, passed)
	a.closeConn(1)

	require.NoError(t, within(t, done))
	assert.Equal(t, a.paths, got, "every path once, in order")
	assert.Equal(t, 2, a.connections())
}

func TestSignal_SendsTheExecAndTheNumber(t *testing.T) {
	h := newHarness(t)
	a := h.agentOf(t, "m")
	require.NoError(t, h.guest.Signal(context.Background(), "m", "x", 15))
	require.Len(t, a.signals, 1)
	assert.Equal(t, "x", a.signals[0].GetExecId())
	assert.Equal(t, int32(15), a.signals[0].GetSignal())
}

// The adapter's own time limit would cut a Boot the lifecycle bounds, so the
// only bound on a call is the caller's context.
func TestCalls_AreBoundedOnlyByTheCallersContext(t *testing.T) {
	t.Run("a slow answer is waited for", func(t *testing.T) {
		h := newHarness(t)
		a := h.agentOf(t, "m")
		a.fail["Boot"] = nil
		h.driver.ServeGuest("m", machine.GuestAgentPort, func(c net.Conn) {
			time.Sleep(300 * time.Millisecond)
			a.serve(c)
		})
		require.NoError(t, booted(h.guest.Boot(context.Background(), "m", machine.GuestBoot{})))
	})

	t.Run("the caller's deadline ends the call", func(t *testing.T) {
		h := newHarness(t)
		h.driver.ServeGuest("m", machine.GuestAgentPort, func(c net.Conn) { <-time.After(5 * time.Second); _ = c.Close() })
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		err := booted(h.guest.Boot(ctx, "m", machine.GuestBoot{}))
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.NotErrorIs(t, err, machine.ErrGuestUnreachable)
	})
}

// connectorFunc is a guestchannel.Connector that counts its dials and answers each
// by the function it wraps, which is given the number of the dial from 1.
type connectorFunc struct {
	mu    sync.Mutex
	dials int
	fn    func(dial int) (net.Conn, error)
}

func (c *connectorFunc) GuestConn(context.Context, machine.MachineID, uint32) (net.Conn, error) {
	c.mu.Lock()
	c.dials++
	n := c.dials
	c.mu.Unlock()
	return c.fn(n)
}

func (c *connectorFunc) Dials() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dials
}

// notListeningThenDriver answers ErrGuestUnreachable for the first n dials and
// the Driver's connection after.
func notListeningThenDriver(d *memory.Driver, n int) *connectorFunc {
	return &connectorFunc{fn: func(dial int) (net.Conn, error) {
		if dial <= n {
			return nil, machine.ErrGuestUnreachable
		}
		return d.GuestConn(context.Background(), "m", machine.GuestAgentPort)
	}}
}

// Boot waits for the agent to listen, fails at once on a VMM that has ended,
// and gives up when its context ends.
func TestBoot_WaitsForTheAgent(t *testing.T) {
	t.Run("a connector not listening for three dials is waited for", func(t *testing.T) {
		h := newHarness(t)
		h.agentOf(t, "m")
		conn := notListeningThenDriver(h.driver, 3)

		require.NoError(t, booted(guestchannel.NewGuest(conn).Boot(context.Background(), "m", machine.GuestBoot{})))
		assert.Equal(t, 4, conn.Dials())
	})

	t.Run("the time Boot carries is read after the agent answers, and none leaves the clock alone", func(t *testing.T) {
		h := newHarness(t)
		a := h.agentOf(t, "m")
		conn := notListeningThenDriver(h.driver, 3)
		clock := &dialCountingClock{conn: conn, at: time.Unix(1_700_000_000, 7)}

		require.NoError(t, booted(guestchannel.NewGuest(conn).Boot(context.Background(), "m", machine.GuestBoot{Clock: clock})))
		require.NotNil(t, a.boot)
		assert.Equal(t, clock.at.UnixNano(), a.boot.GetHostUnixNanos())
		assert.Equal(t, 4, clock.dialsWhenRead, "the agent had been reached when the clock was read")

		// The control: a description with no clock carries 0.
		require.NoError(t, booted(guestchannel.NewGuest(h.driver).Boot(context.Background(), "m", machine.GuestBoot{})))
		assert.Zero(t, a.boot.GetHostUnixNanos())
	})

	t.Run("a VMM that has ended fails Boot at once, where not listening is waited for", func(t *testing.T) {
		ended := &connectorFunc{fn: func(int) (net.Conn, error) {
			return nil, errors.Join(machine.ErrGuestUnreachable, machine.ErrVMMEnded)
		}}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		start := time.Now()
		err := booted(guestchannel.NewGuest(ended).Boot(ctx, "m", machine.GuestBoot{}))
		require.ErrorIs(t, err, machine.ErrVMMEnded)
		require.ErrorIs(t, err, machine.ErrGuestUnreachable)
		assert.Equal(t, 1, ended.Dials())
		assert.Less(t, time.Since(start), 200*time.Millisecond)

		h := newHarness(t)
		h.agentOf(t, "m")
		control := notListeningThenDriver(h.driver, 3)
		require.NoError(t, booted(guestchannel.NewGuest(control).Boot(ctx, "m", machine.GuestBoot{})))
		assert.Equal(t, 4, control.Dials(), "the control: the same failure without the ended VMM is waited for")
	})

	t.Run("a connector that never listens fails at the context's end", func(t *testing.T) {
		never := &connectorFunc{fn: func(int) (net.Conn, error) { return nil, machine.ErrGuestUnreachable }}
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()

		err := booted(guestchannel.NewGuest(never).Boot(ctx, "m", machine.GuestBoot{}))
		require.ErrorIs(t, err, machine.ErrGuestUnreachable)
		assert.NotErrorIs(t, err, machine.ErrVMMEnded)
		assert.Contains(t, err.Error(), "did not listen")
		assert.Greater(t, never.Dials(), 1)
	})

	t.Run("a cancelled wait is a cancellation, where a deadline is an unreachable agent", func(t *testing.T) {
		never := &connectorFunc{fn: func(int) (net.Conn, error) { return nil, machine.ErrGuestUnreachable }}
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(200*time.Millisecond, cancel)
		defer cancel()

		err := booted(guestchannel.NewGuest(never).Boot(ctx, "m", machine.GuestBoot{}))
		require.ErrorIs(t, err, context.Canceled)
		assert.NotErrorIs(t, err, machine.ErrGuestUnreachable)
		assert.NotContains(t, err.Error(), "did not listen")

		dctx, dcancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer dcancel()
		err = booted(guestchannel.NewGuest(never).Boot(dctx, "m", machine.GuestBoot{}))
		require.ErrorIs(t, err, machine.ErrGuestUnreachable)
		assert.Contains(t, err.Error(), "did not listen", "the control: the same connector under a deadline")
	})

	t.Run("a call other than Boot does not wait: it repeats once, as it did", func(t *testing.T) {
		never := &connectorFunc{fn: func(int) (net.Conn, error) { return nil, machine.ErrGuestUnreachable }}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		err := guestchannel.NewGuest(never).Health(ctx, "m")
		require.ErrorIs(t, err, machine.ErrGuestUnreachable)
		assert.NoError(t, ctx.Err(), "the call ended before its context did")
		assert.Equal(t, 2, never.Dials())
	})
}

// dialCountingClock tells the time it was given and notes how many dials the
// connector had made when it was read.
type dialCountingClock struct {
	conn          *connectorFunc
	at            time.Time
	dialsWhenRead int
}

func (c *dialCountingClock) Now() time.Time {
	c.dialsWhenRead = c.conn.Dials()
	return c.at
}

// FindDisk sends the mount path and the read-only flag with the disk's ID
// (ADR 0053), and an attachment with no mount path sends none.
func TestFindDisk_SendsTheMountPathAndReadOnly(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	a := h.agentOf(t, "m")

	require.NoError(t, h.guest.FindDisk(ctx, "m", machine.DiskAttachment{Disk: "data", ReadOnly: true, MountPath: "/data"}))
	require.NoError(t, h.guest.FindDisk(ctx, "m", machine.DiskAttachment{Disk: "raw"}))

	require.Len(t, a.finds, 2)
	assert.Equal(t, "data", a.finds[0].GetDiskId())
	assert.Equal(t, "/data", a.finds[0].GetMountPath())
	assert.True(t, a.finds[0].GetReadOnly())
	assert.Equal(t, "raw", a.finds[1].GetDiskId())
	assert.Empty(t, a.finds[1].GetMountPath(), "control: no mount path is sent when none is asked")
	assert.False(t, a.finds[1].GetReadOnly())
}
