// Package guestchannel is the machine.Guest adapter: a client of the Guest Agent's
// gRPC contract, reaching the agent of a given Machine over the byte stream
// the Driver opens to its guest (guest.md, ADR 0014).
package guestchannel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	guestv1alpha1 "github.com/garamsh/mica/daemon/internal/guestapi/v1alpha1"
	"github.com/garamsh/mica/daemon/internal/machine"
)

// apiVersion is the Guest Agent contract version this adapter speaks: the
// version of the generated client it calls through.
const apiVersion = "v1alpha1"

// features are the Guest Agent features this adapter serves, which Boot names
// in its Hello: the agent answers those it serves too, and the Machine records
// them (guest.md §Hello).
var features = []string{machine.FeatureTerminal, machine.FeatureRemoveFile, machine.FeaturePlugins, machine.FeatureContainers, machine.FeatureClaims, machine.FeatureHoldOutput, machine.FeatureSharedMemory, machine.FeatureProcessGroup, machine.FeatureDrivers, machine.FeatureWholeRead}

// Connector opens a byte stream to a Machine's guest port. machine.Driver is
// one: whatever the VMM needs before the first byte is the Driver's.
type Connector interface {
	GuestConn(ctx context.Context, id machine.MachineID, port uint32) (net.Conn, error)
}

// Guest is a machine.Guest over the Guest Agent's gRPC contract. It holds no
// connection: each call opens one through the Connector, for the Machine the
// call names, and closes it. A vsock connection resets when the guest is
// restored, so a call whose connection breaks before it is answered opens
// another and repeats once, which is safe because every call the agent serves
// is repeat-safe (guest.md). A stream that broke resumes where it was.
//
// The adapter puts no time limit of its own on a call: the lifecycle bounds a
// Boot, and a long output or file stream is the caller's to cut.
type Guest struct {
	conn Connector
}

var _ machine.Guest = (*Guest)(nil)

// NewGuest returns a Guest that reaches each Machine's agent through conn.
func NewGuest(conn Connector) *Guest { return &Guest{conn: conn} }

// operation is what a call does, which decides what a status of the agent
// means: the same NOT_FOUND is an exec for one and a path for another.
type operation int

const (
	opOther operation = iota
	opBoot
	opExec
	opSignal
	opInput
	opFile
	opSearch
	opPatch
	opRemove
	opDisk
	opProbes
	opResize
	opContainer
)

// errCut is a stream that ended before its last message: the connection
// broke between messages. A repeat is safe.
var errCut = errors.New("the stream ended before its last message")

// reconnect is the client's backoff between dials for opBoot. A refused dial
// costs one local socket exchange, and a guest boots in seconds, so the
// longest wait is one second: that is all a listening agent waits to be
// found, against a boot timeout of minutes.
var reconnect = backoff.Config{
	BaseDelay:  100 * time.Millisecond,
	Multiplier: 1.6,
	Jitter:     0.2,
	MaxDelay:   time.Second,
}

// dialError marks the ErrVMMEnded a Boot's dial returned. Its Internal status
// ends the dial's backoff at once, and mapError recognizes it by type.
type dialError struct{ err error }

func (e *dialError) Error() string { return e.err.Error() }
func (e *dialError) Unwrap() error { return e.err }
func (e *dialError) GRPCStatus() *status.Status {
	return status.New(codes.Internal, e.err.Error())
}

// run calls f with a client of the Machine's agent, and repeats it once, on a
// connection of its own, when the first connection broke before the call was
// answered. f is called again from the same variables, so a stream resumes
// from what it has already passed on.
func (g *Guest) run(ctx context.Context, id machine.MachineID, op operation, f func(guestv1alpha1.GuestServiceClient) error) error {
	var err error
	for range 2 {
		err = g.once(ctx, id, op, f)
		if err == nil || ctx.Err() != nil || !reset(err) {
			break
		}
	}
	return mapError(op, err)
}

func (g *Guest) once(ctx context.Context, id machine.MachineID, op operation, f func(guestv1alpha1.GuestServiceClient) error) error {
	var dialed atomic.Bool
	dialer := func(dial context.Context, _ string) (net.Conn, error) {
		return g.conn.GuestConn(dial, id, machine.GuestAgentPort)
	}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	if op == opBoot {
		// Boot waits for the agent to listen: it redials with backoff until
		// the context ends, unless the VMM has ended.
		dialer = func(dial context.Context, _ string) (net.Conn, error) {
			conn, err := g.conn.GuestConn(dial, id, machine.GuestAgentPort)
			switch {
			case err == nil:
				dialed.Store(true)
			case errors.Is(err, machine.ErrVMMEnded):
				return nil, &dialError{err}
			}
			return conn, err
		}
		opts = append(opts, grpc.WithConnectParams(grpc.ConnectParams{Backoff: reconnect}))
	}
	cc, err := grpc.NewClient("passthrough:///guest", append(opts, grpc.WithContextDialer(dialer))...)
	if err != nil {
		return err
	}
	defer func() { _ = cc.Close() }()
	err = f(guestv1alpha1.NewGuestServiceClient(cc))
	var ended *dialError
	if op == opBoot && err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) && !dialed.Load() && !errors.As(err, &ended) {
		return fmt.Errorf("%w: the agent did not listen before the boot's time ended: %w",
			machine.ErrGuestUnreachable, ctx.Err())
	}
	return err
}

// reset reports whether the error is a connection that broke or never opened.
func reset(err error) bool {
	if errors.Is(err, errCut) {
		return true
	}
	st, ok := status.FromError(err)
	return ok && st.Code() == codes.Unavailable
}

// bootStepNames are the names a boot step goes by in guest.md and on the
// console, by the contract's enum.
var bootStepNames = map[guestv1alpha1.BootStep]string{
	guestv1alpha1.BootStep_BOOT_STEP_CLOCK:           "set the wall clock",
	guestv1alpha1.BootStep_BOOT_STEP_CHECK:           "check the devices",
	guestv1alpha1.BootStep_BOOT_STEP_MOUNT_IMAGE:     "mount the image",
	guestv1alpha1.BootStep_BOOT_STEP_MOUNT_ROOT_DISK: "mount the root disk",
	guestv1alpha1.BootStep_BOOT_STEP_OVERLAY:         "overlay the root disk",
	guestv1alpha1.BootStep_BOOT_STEP_SWITCH_ROOT:     "switch root",
	guestv1alpha1.BootStep_BOOT_STEP_NETWORK:         "configure the network",
	guestv1alpha1.BootStep_BOOT_STEP_ENTRYPOINT:      "start the entrypoint",
}

// mapError turns what the agent or the connection answered into the errors the
// Guest port promises. A status the agent means a client to act on carries a
// detail message in the contract (guest.proto, "Status details"), and the
// detail's type decides the mapping, never the status message, which is for
// people. A status with no detail we know maps by its code and the call alone.
func mapError(op operation, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, errCut) {
		return fmt.Errorf("%w: %v", machine.ErrGuestUnreachable, err)
	}
	if errors.Is(err, machine.ErrPodUnsupported) {
		return err
	}
	var ended *dialError
	if errors.As(err, &ended) {
		return fmt.Errorf("%w: the agent VMM has ended: %w", machine.ErrGuestUnreachable, machine.ErrVMMEnded)
	}
	st, ok := status.FromError(err)
	if !ok {
		return err // from the caller's own callback or reader
	}
	msg := st.Message()
	var notBooted bool
	for _, d := range st.Details() {
		switch d := d.(type) {
		case *guestv1alpha1.ExecOutputGone:
			return &machine.OutputGoneError{Earliest: d.GetEarliestOffset()}
		case *guestv1alpha1.BootFailed:
			step, known := bootStepNames[d.GetStep()]
			if !known {
				step = d.GetStep().String()
			}
			return &machine.BootStepError{Step: step, Detail: d.GetDetail()}
		case *guestv1alpha1.WrongFileKind:
			if d.GetExpected() == guestv1alpha1.EntryKind_ENTRY_KIND_FILE {
				return fmt.Errorf("%w: %s", machine.ErrNotRegular, d.GetPath())
			}
			if d.GetExpected() == guestv1alpha1.EntryKind_ENTRY_KIND_DIRECTORY {
				return fmt.Errorf("%w: %s", machine.ErrNotDirectory, d.GetPath())
			}
			return fmt.Errorf("guest agent: %s is not a %s: %s", d.GetPath(), d.GetExpected(), msg)
		case *guestv1alpha1.FileChanged:
			return fmt.Errorf("%w: %s", machine.ErrFileChanged, d.GetPath())
		case *guestv1alpha1.PluginRefused:
			return &machine.PluginRefusedError{Plugin: d.GetPlugin(), Reason: d.GetReason()}
		case *guestv1alpha1.DiskInUse:
			return fmt.Errorf("%w: %s", machine.ErrDiskInUse, d.GetDiskId())
		case *guestv1alpha1.NotBooted:
			notBooted = true
		}
	}
	switch st.Code() {
	case codes.Unavailable:
		return fmt.Errorf("%w: %s", machine.ErrGuestUnreachable, msg)
	case codes.Canceled:
		return fmt.Errorf("%w: %s", context.Canceled, msg)
	case codes.DeadlineExceeded:
		return fmt.Errorf("%w: %s", context.DeadlineExceeded, msg)
	case codes.ResourceExhausted:
		if op == opExec {
			return fmt.Errorf("%w: %s", machine.ErrExecLimit, msg)
		}
	case codes.NotFound:
		switch op {
		case opExec, opSignal, opInput, opResize:
			return fmt.Errorf("%w: %s", machine.ErrExecAbsent, msg)
		case opFile, opSearch, opPatch, opRemove:
			return fmt.Errorf("%w: %s", machine.ErrFileAbsent, msg)
		case opDisk:
			return fmt.Errorf("%w: %s", machine.ErrDiskUnknown, msg)
		case opContainer:
			return fmt.Errorf("%w: %s", machine.ErrContainerAbsent, msg)
		}
	case codes.FailedPrecondition:
		if !notBooted {
			switch op {
			case opPatch:
				return fmt.Errorf("%w: %s", machine.ErrPatchPrecondition, msg)
			case opRemove:
				return fmt.Errorf("%w: %s", machine.ErrDirectoryNotEmpty, msg)
			case opSignal, opInput, opResize:
				return fmt.Errorf("%w: %s", machine.ErrExecNotRunning, msg)
			}
		}
	case codes.InvalidArgument:
		switch op {
		case opSignal:
			return fmt.Errorf("%w: %s", machine.ErrSignalInvalid, msg)
		case opInput:
			return fmt.Errorf("%w: %s", machine.ErrInputInvalid, msg)
		case opSearch:
			return fmt.Errorf("%w: %s", machine.ErrPatternInvalid, msg)
		}
	}
	return fmt.Errorf("guest agent answered %s: %s", st.Code(), msg)
}

// networkConfig is the Machine's whole network as the agent takes it: each
// family served gets its address with a prefix length and its gateway. A
// Machine holds one host address per family (ADR 0011), so the prefix is the
// whole address, /32 and /128.
func networkConfig(n machine.GuestNetwork) *guestv1alpha1.NetworkConfig {
	out := &guestv1alpha1.NetworkConfig{}
	for _, a := range n.Addresses {
		a = a.Unmap()
		cfg := netip.PrefixFrom(a, a.BitLen()).String()
		switch {
		case a.Is4() && out.Ipv4 == nil:
			out.Ipv4 = &guestv1alpha1.Ipv4Config{Address: cfg, Gateway: gateway(n.Gateways, true)}
		case a.Is6() && out.Ipv6 == nil:
			out.Ipv6 = &guestv1alpha1.Ipv6Config{Address: cfg, Gateway: gateway(n.Gateways, false)}
		}
	}
	for _, r := range n.Resolvers {
		out.Resolvers = append(out.Resolvers, r.String())
	}
	return out
}

// gateway is the first gateway of the family, or empty.
func gateway(gateways []netip.Addr, v4 bool) string {
	for _, g := range gateways {
		if g.Unmap().Is4() == v4 {
			return g.Unmap().String()
		}
	}
	return ""
}

// execRecord converts the agent's record, refusing a status this daemon does
// not know instead of guessing one.
func execRecord(r *guestv1alpha1.ExecRecord) (machine.ExecRecord, error) {
	var s machine.ExecStatus
	switch r.GetStatus() {
	case guestv1alpha1.ExecStatus_EXEC_STATUS_NOT_STARTED:
		s = machine.ExecNotStarted
	case guestv1alpha1.ExecStatus_EXEC_STATUS_STARTED:
		s = machine.ExecStarted
	case guestv1alpha1.ExecStatus_EXEC_STATUS_EXITED:
		s = machine.ExecExited
	case guestv1alpha1.ExecStatus_EXEC_STATUS_CUT_SHORT:
		s = machine.ExecCutShort
	default:
		return machine.ExecRecord{}, fmt.Errorf("the guest agent sent exec status %v, which this daemon does not know", r.GetStatus())
	}
	return machine.ExecRecord{
		ID:         machine.ExecID(r.GetExecId()),
		Status:     s,
		Reason:     r.GetReason(),
		ExitCode:   r.GetExitCode(),
		TermSignal: r.GetTermSignal(),
		EndedAt:    endedAt(r.GetEndedAt()),
		TimedOut:   r.GetTimedOut(),
	}, nil
}

// endedAt is the time the guest reported, or zero where it reported none.
func endedAt(at *timestamppb.Timestamp) time.Time {
	if at == nil {
		return time.Time{}
	}
	return at.AsTime()
}

// Health implements machine.Guest.
func (g *Guest) Health(ctx context.Context, id machine.MachineID) error {
	return g.run(ctx, id, opOther, func(c guestv1alpha1.GuestServiceClient) error {
		_, err := c.Health(ctx, &guestv1alpha1.HealthRequest{})
		return err
	})
}

// Boot implements machine.Guest. It first says Hello, naming the features the
// adapter serves, and sends nothing to an agent that does not serve
// apiVersion. An agent from before a feature answers without it, and the
// Machine records that. A boot step that failed is a *machine.BootStepError.
func (g *Guest) Boot(ctx context.Context, id machine.MachineID, boot machine.GuestBoot) (machine.GuestBooted, error) {
	req := &guestv1alpha1.BootRequest{
		ImageUuid:    boot.ImageUUID,
		RootDiskUuid: boot.RootDiskUUID,
		Run: &guestv1alpha1.RunConfig{
			Argv:       boot.Run.Command,
			Env:        boot.Run.Env,
			WorkingDir: boot.Run.WorkingDir,
			User:       boot.User,
			Files:      runFiles(boot.Files),
			Probes:     runProbes(boot.Probes),
		},
		Network: networkConfig(boot.Network),
	}
	if p := boot.Pod; p != nil {
		req.Pod = podForm(p)
		req.ImageUuid = ""
		req.Run = nil
	}
	if d := boot.HostDirectory; d != nil {
		req.HostDirectory = &guestv1alpha1.HostDirectory{Tag: machine.HostDirectoryTag, MountPath: d.MountPath}
	}
	var booted machine.GuestBooted
	err := g.run(ctx, id, opBoot, func(c guestv1alpha1.GuestServiceClient) error {
		hello, err := c.Hello(ctx, &guestv1alpha1.HelloRequest{Features: features}, grpc.WaitForReady(true))
		if err != nil {
			return err
		}
		if !slices.Contains(hello.GetApiVersions(), apiVersion) {
			return fmt.Errorf("the Guest Agent %q serves the API versions %q and not %q, the version this daemon speaks",
				hello.GetAgentVersion(), hello.GetApiVersions(), apiVersion)
		}
		booted.Agent = machine.GuestAgent{Version: hello.GetAgentVersion(), Features: commonFeatures(hello.GetFeatures())}
		if boot.Pod != nil && !slices.Contains(booted.Agent.Features, machine.FeatureContainers) {
			return machine.ErrPodUnsupported
		}
		if boot.Pod.HasClaims() && !slices.Contains(booted.Agent.Features, machine.FeatureClaims) {
			return machine.ErrClaimsUnsupported
		}
		// The time is read here, after the agent has answered: the agent
		// listens some time after the VMM starts.
		req.HostUnixNanos = hostUnixNanos(boot.Clock)
		resp, err := c.Boot(ctx, req, grpc.WaitForReady(true))
		if err != nil {
			return err
		}
		booted.Entrypoint = idsFromWire(resp.GetEntrypointUser())
		return nil
	})
	return booted, err
}

// commonFeatures is what the agent answered of the features the adapter named,
// in the agent's order. A name the adapter did not ask for is dropped: the
// adapter could not use it, and an agent that answers one is wrong.
func commonFeatures(answered []string) []string {
	var common []string
	for _, f := range answered {
		if slices.Contains(features, f) && !slices.Contains(common, f) {
			common = append(common, f)
		}
	}
	return common
}

// idsFromWire is what the agent's ids are, nil for none.
func idsFromWire(ids *guestv1alpha1.Ids) *machine.IDs {
	if ids == nil {
		return nil
	}
	return &machine.IDs{UID: ids.GetUid(), GID: ids.GetGid()}
}

// idsToWire is the ids as the agent takes them, nil for none.
func idsToWire(ids *machine.IDs) *guestv1alpha1.Ids {
	if ids == nil {
		return nil
	}
	return &guestv1alpha1.Ids{Uid: ids.UID, Gid: ids.GID}
}

// runFiles is the files as the Boot call carries them.
func runFiles(files []machine.PlacedFile) []*guestv1alpha1.File {
	var out []*guestv1alpha1.File
	for _, f := range files {
		out = append(out, &guestv1alpha1.File{Path: f.Path, Content: f.Content, Mode: f.Mode, Uid: f.UID, Gid: f.GID})
	}
	return out
}

// hostUnixNanos is the clock's reading in nanoseconds since the Unix epoch, or
// 0, which leaves the guest's clock alone, when there is no clock.
func hostUnixNanos(clock machine.WallClock) int64 {
	if clock == nil {
		return 0
	}
	return clock.Now().UnixNano()
}

// CatchUp implements machine.Guest.
func (g *Guest) CatchUp(ctx context.Context, id machine.MachineID, catchUp machine.CatchUp) error {
	req := &guestv1alpha1.CatchUpRequest{
		RestoreId:     string(catchUp.RestoreID),
		Entropy:       catchUp.Entropy,
		HostUnixNanos: catchUp.HostTime.UnixNano(),
		Network:       networkConfig(catchUp.Network),
	}
	if catchUp.Identity != nil {
		req.Identity = &guestv1alpha1.GuestIdentity{Hostname: catchUp.Identity.Hostname, MachineId: catchUp.Identity.MachineID}
	}
	return g.run(ctx, id, opOther, func(c guestv1alpha1.GuestServiceClient) error {
		_, err := c.CatchUp(ctx, req)
		return err
	})
}

// Exec implements machine.Guest.
func (g *Guest) Exec(ctx context.Context, id machine.MachineID, exec machine.ExecID, spec machine.ExecSpec) (machine.ExecRecord, error) {
	var rec machine.ExecRecord
	err := g.run(ctx, id, opExec, func(c guestv1alpha1.GuestServiceClient) error {
		resp, err := c.Exec(ctx, &guestv1alpha1.ExecRequest{
			ExecId:         string(exec),
			Container:      machine.ContainerOf(ctx),
			Argv:           spec.Command,
			Env:            spec.Env,
			WorkingDir:     spec.WorkingDir,
			User:           spec.User,
			AdditionalGids: spec.AdditionalGIDs,
			Stdin:          spec.Stdin,
			TimeoutSeconds: spec.TimeoutSeconds,
			Terminal:       terminalSize(spec.Terminal),
			HoldOutput:     spec.HoldOutput,
			ProcessGroup:   spec.ProcessGroup,
		})
		if err != nil {
			return err
		}
		rec, err = execRecord(resp.GetRecord())
		return err
	})
	return rec, err
}

// terminalSize is the size as the agent takes it, nil for none.
func terminalSize(t *machine.TerminalSize) *guestv1alpha1.TerminalSize {
	if t == nil {
		return nil
	}
	return &guestv1alpha1.TerminalSize{Rows: t.Rows, Columns: t.Columns}
}

// ResizeTerminal implements machine.Guest. A repeat sets the same size, so run
// may repeat it.
func (g *Guest) ResizeTerminal(ctx context.Context, id machine.MachineID, exec machine.ExecID, size machine.TerminalSize) error {
	return g.run(ctx, id, opResize, func(c guestv1alpha1.GuestServiceClient) error {
		_, err := c.ResizeTerminal(ctx, &guestv1alpha1.ResizeTerminalRequest{ExecId: string(exec), Container: machine.ContainerOf(ctx), Size: terminalSize(&size)})
		return err
	})
}

// ReadExecOutput implements machine.Guest. A stream that breaks is resumed
// after the last byte passed on, and from the tail again if none was; one of a
// held command that passed bytes on ends the read.
func (g *Guest) ReadExecOutput(ctx context.Context, id machine.MachineID, exec machine.ExecID, read machine.OutputRead, send func(machine.OutputChunk) error) (machine.ExecRecord, error) {
	var record machine.ExecRecord
	next := read.After
	var passed bool
	err := g.run(ctx, id, opExec, func(c guestv1alpha1.GuestServiceClient) error {
		req := &guestv1alpha1.ReadExecOutputRequest{ExecId: string(exec), Container: machine.ContainerOf(ctx), AfterOffset: next}
		if !passed {
			req.TailBytes = read.Tail
		}
		stream, err := c.ReadExecOutput(ctx, req)
		if err != nil {
			return err
		}
		for {
			msg, err := stream.Recv()
			if err == io.EOF {
				err = errCut
			}
			if err != nil && read.Held && passed && reset(err) {
				record = machine.ExecRecord{ID: exec, Status: machine.ExecStarted}
				return nil
			}
			if err != nil {
				return err
			}
			switch p := msg.GetPart().(type) {
			case *guestv1alpha1.ReadExecOutputResponse_Chunk:
				var s machine.OutputStream
				switch p.Chunk.GetStream() {
				case guestv1alpha1.OutputStream_OUTPUT_STREAM_STDOUT:
					s = machine.OutputStdout
				case guestv1alpha1.OutputStream_OUTPUT_STREAM_STDERR:
					s = machine.OutputStderr
				default:
					return fmt.Errorf("the guest agent sent output stream %v, which this daemon does not know", p.Chunk.GetStream())
				}
				if err := send(machine.OutputChunk{Stream: s, Offset: p.Chunk.GetOffset(), Data: p.Chunk.GetData()}); err != nil {
					return err
				}
				next = p.Chunk.GetOffset() + uint64(len(p.Chunk.GetData()))
				passed = true
			case *guestv1alpha1.ReadExecOutputResponse_Record:
				record, err = execRecord(p.Record)
				return err
			}
		}
	})
	return record, err
}

// ReadFile implements machine.Guest. A connection that breaks is opened again
// only while nothing was sent: a second read may find another content, which is
// not the rest of the first.
func (g *Guest) ReadFile(ctx context.Context, id machine.MachineID, path string, send func(chunk []byte) error) error {
	sent := false
	err := g.run(ctx, id, opFile, func(c guestv1alpha1.GuestServiceClient) error {
		if sent {
			return errNotRepeatable
		}
		stream, err := c.ReadFile(ctx, &guestv1alpha1.ReadFileRequest{Path: path, Container: machine.ContainerOf(ctx)})
		if err != nil {
			return err
		}
		for {
			msg, err := stream.Recv()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			sent = true
			if err := send(msg.GetChunk()); err != nil {
				return err
			}
		}
	})
	if errors.Is(err, errNotRepeatable) {
		return machine.ErrGuestUnreachable
	}
	return err
}

// WriteFile implements machine.Guest. The content is sent with its digest, so
// the agent keeps the old file unless every byte arrived. A reader is
// consumed once: a connection that breaks after the first read is not
// repeated, and the caller, who holds the content, repeats the call.
func (g *Guest) WriteFile(ctx context.Context, id machine.MachineID, path string, owner *machine.IDs, content io.Reader) error {
	consumed := false
	err := g.run(ctx, id, opFile, func(c guestv1alpha1.GuestServiceClient) error {
		if consumed {
			return errNotRepeatable
		}
		stream, err := c.WriteFile(ctx)
		if err != nil {
			return err
		}
		if err := stream.Send(&guestv1alpha1.WriteFileRequest{Part: &guestv1alpha1.WriteFileRequest_Start{Start: &guestv1alpha1.WriteFileStart{Path: path, Container: machine.ContainerOf(ctx), Owner: idsToWire(owner)}}}); err != nil {
			return sendFailure(stream, err)
		}
		hash := sha256.New()
		buf := make([]byte, 32<<10)
		for {
			consumed = true
			n, readErr := content.Read(buf)
			if n > 0 {
				hash.Write(buf[:n])
				if err := stream.Send(&guestv1alpha1.WriteFileRequest{Part: &guestv1alpha1.WriteFileRequest_Chunk{Chunk: buf[:n]}}); err != nil {
					return sendFailure(stream, err)
				}
			}
			if readErr == io.EOF {
				break
			}
			if readErr != nil {
				// Dropping the stream without its end leaves the old file whole.
				return fmt.Errorf("read the content: %w", readErr)
			}
		}
		end := &guestv1alpha1.WriteFileEnd{Digest: "sha256:" + hex.EncodeToString(hash.Sum(nil))}
		if err := stream.Send(&guestv1alpha1.WriteFileRequest{Part: &guestv1alpha1.WriteFileRequest_End{End: end}}); err != nil {
			return sendFailure(stream, err)
		}
		_, err = stream.CloseAndRecv()
		return err
	})
	if errors.Is(err, errNotRepeatable) {
		return machine.ErrGuestUnreachable
	}
	return err
}

// errNotRepeatable stops a WriteFile whose reader has been read, and a ReadFile
// that has sent a chunk.
var errNotRepeatable = errors.New("the content was already passed on")

// sendFailure returns the status that ended the stream: Send reports only EOF
// when the server has answered, and the answer is on CloseAndRecv.
func sendFailure(stream grpc.ClientStreamingClient[guestv1alpha1.WriteFileRequest, guestv1alpha1.WriteFileResponse], err error) error {
	if errors.Is(err, io.EOF) {
		if _, recvErr := stream.CloseAndRecv(); recvErr != nil {
			return recvErr
		}
	}
	return err
}

// PatchFile implements machine.Guest.
func (g *Guest) PatchFile(ctx context.Context, id machine.MachineID, path, baseDigest, expectedDigest string, owner *machine.IDs, patch []byte) (machine.PatchOutcome, error) {
	var outcome machine.PatchOutcome
	err := g.run(ctx, id, opPatch, func(c guestv1alpha1.GuestServiceClient) error {
		resp, err := c.PatchFile(ctx, &guestv1alpha1.PatchFileRequest{
			Path:           path,
			Container:      machine.ContainerOf(ctx),
			BaseDigest:     baseDigest,
			ExpectedDigest: expectedDigest,
			Patch:          patch,
			Owner:          idsToWire(owner),
		})
		if err != nil {
			return err
		}
		switch resp.GetOutcome() {
		case guestv1alpha1.PatchOutcome_PATCH_OUTCOME_APPLIED:
			outcome = machine.PatchApplied
		case guestv1alpha1.PatchOutcome_PATCH_OUTCOME_ALREADY_APPLIED:
			outcome = machine.PatchAlreadyApplied
		default:
			return fmt.Errorf("the guest agent sent patch outcome %v, which this daemon does not know", resp.GetOutcome())
		}
		return nil
	})
	return outcome, err
}

// RemoveFile implements machine.Guest.
func (g *Guest) RemoveFile(ctx context.Context, id machine.MachineID, path string) error {
	return g.run(ctx, id, opRemove, func(c guestv1alpha1.GuestServiceClient) error {
		_, err := c.RemoveFile(ctx, &guestv1alpha1.RemoveFileRequest{Path: path, Container: machine.ContainerOf(ctx)})
		return err
	})
}

// Terminate implements machine.Guest. The request carries no signal (ADR 0018).
func (g *Guest) Terminate(ctx context.Context, id machine.MachineID) error {
	return g.run(ctx, id, opOther, func(c guestv1alpha1.GuestServiceClient) error {
		_, err := c.Terminate(ctx, &guestv1alpha1.TerminateRequest{})
		return err
	})
}

// FindDisk implements machine.Guest (ADR 0022, 0053). The device the agent found is
// not returned: the daemon records no guest device name.
func (g *Guest) FindDisk(ctx context.Context, id machine.MachineID, a machine.DiskAttachment) error {
	return g.run(ctx, id, opDisk, func(c guestv1alpha1.GuestServiceClient) error {
		_, err := c.FindDisk(ctx, &guestv1alpha1.FindDiskRequest{DiskId: string(a.Disk), MountPath: a.MountPath, ReadOnly: a.ReadOnly})
		return err
	})
}

var restartPolicies = map[machine.RestartPolicy]guestv1alpha1.RestartPolicy{
	machine.RestartNo:        guestv1alpha1.RestartPolicy_RESTART_POLICY_NO,
	machine.RestartOnFailure: guestv1alpha1.RestartPolicy_RESTART_POLICY_ON_FAILURE,
	machine.RestartAlways:    guestv1alpha1.RestartPolicy_RESTART_POLICY_ALWAYS,
}

// ApplyPlugins implements machine.Guest (ADR 0180 item 4).
func (g *Guest) ApplyPlugins(ctx context.Context, id machine.MachineID, plugins []machine.GuestPlugin) ([]machine.PluginServiceExec, error) {
	req := &guestv1alpha1.ApplyPluginsRequest{Container: machine.ContainerOf(ctx), Plugins: make([]*guestv1alpha1.Plugin, 0, len(plugins))}
	for _, p := range plugins {
		services := make([]*guestv1alpha1.PluginService, 0, len(p.Services))
		for _, svc := range p.Services {
			services = append(services, &guestv1alpha1.PluginService{Name: svc.Name, Argv: svc.Argv, Restart: restartPolicies[svc.Restart]})
		}
		req.Plugins = append(req.Plugins, &guestv1alpha1.Plugin{
			Name: p.Name, UsrLayerUuid: p.UsrUUID, EtcLayerUuid: p.EtcUUID,
			Base:     &guestv1alpha1.PluginBase{OsId: p.Base.OSID, OsVersionId: p.Base.OSVersionID, Architecture: p.Base.Architecture},
			Services: services,
		})
	}
	var execs []machine.PluginServiceExec
	err := g.run(ctx, id, opOther, func(c guestv1alpha1.GuestServiceClient) error {
		resp, err := c.ApplyPlugins(ctx, req)
		if err != nil {
			return err
		}
		execs = execs[:0]
		for _, svc := range resp.GetServices() {
			e := machine.PluginServiceExec{Plugin: svc.GetPlugin(), Service: svc.GetService(), Exec: machine.ExecID(svc.GetExecId()), Restarts: svc.GetRestarts()}
			if svc.GetLastEnd() != nil {
				end, err := execRecord(svc.GetLastEnd())
				if err != nil {
					return err
				}
				e.LastEnd = &end
			}
			execs = append(execs, e)
		}
		return nil
	})
	return execs, err
}

// GrowDisk implements machine.Guest (ADR 0050, 0055).
func (g *Guest) GrowDisk(ctx context.Context, id machine.MachineID, disk machine.DiskID) (uint64, error) {
	var size uint64
	err := g.run(ctx, id, opDisk, func(c guestv1alpha1.GuestServiceClient) error {
		r, err := c.GrowDisk(ctx, &guestv1alpha1.GrowDiskRequest{DiskId: string(disk)})
		if err != nil {
			return err
		}
		size = r.GetSizeBytes()
		return nil
	})
	return size, err
}

// OnlineVcpus implements machine.Guest (ADR 0029).
func (g *Guest) OnlineVcpus(ctx context.Context, id machine.MachineID, vcpus uint32) (machine.GuestSize, error) {
	var size machine.GuestSize
	err := g.run(ctx, id, opOther, func(c guestv1alpha1.GuestServiceClient) error {
		r, err := c.OnlineVcpus(ctx, &guestv1alpha1.OnlineVcpusRequest{Vcpus: vcpus})
		if err != nil {
			return err
		}
		size = machine.GuestSize{VCPUs: r.GetVcpus(), MemoryBytes: r.GetMemoryBytes()}
		return nil
	})
	return size, err
}

// ReleaseDisk implements machine.Guest (ADR 0022).
func (g *Guest) ReleaseDisk(ctx context.Context, id machine.MachineID, disk machine.DiskID) error {
	return g.run(ctx, id, opDisk, func(c guestv1alpha1.GuestServiceClient) error {
		_, err := c.ReleaseDisk(ctx, &guestv1alpha1.ReleaseDiskRequest{DiskId: string(disk)})
		return err
	})
}

// FindSharedMemory implements machine.Guest. As with a disk, the device the
// agent found is not returned.
func (g *Guest) FindSharedMemory(ctx context.Context, id machine.MachineID) error {
	return g.run(ctx, id, opOther, func(c guestv1alpha1.GuestServiceClient) error {
		_, err := c.FindSharedMemory(ctx, &guestv1alpha1.FindSharedMemoryRequest{})
		return err
	})
}

// ReleaseSharedMemory implements machine.Guest.
func (g *Guest) ReleaseSharedMemory(ctx context.Context, id machine.MachineID) error {
	return g.run(ctx, id, opOther, func(c guestv1alpha1.GuestServiceClient) error {
		_, err := c.ReleaseSharedMemory(ctx, &guestv1alpha1.ReleaseSharedMemoryRequest{})
		return err
	})
}

// Signal implements machine.Guest.
func (g *Guest) Signal(ctx context.Context, id machine.MachineID, exec machine.ExecID, signal int32) error {
	return g.run(ctx, id, opSignal, func(c guestv1alpha1.GuestServiceClient) error {
		_, err := c.Signal(ctx, &guestv1alpha1.SignalRequest{ExecId: string(exec), Container: machine.ContainerOf(ctx), Signal: signal})
		return err
	})
}

// WriteExecInput implements machine.Guest. A call that did not reach the agent
// is repeated by run, which is safe: the agent skips the bytes it has taken.
func (g *Guest) WriteExecInput(ctx context.Context, id machine.MachineID, exec machine.ExecID, offset uint64, data []byte, closeInput bool) (machine.ExecInput, error) {
	var taken machine.ExecInput
	err := g.run(ctx, id, opInput, func(c guestv1alpha1.GuestServiceClient) error {
		resp, err := c.WriteExecInput(ctx, &guestv1alpha1.WriteExecInputRequest{ExecId: string(exec), Container: machine.ContainerOf(ctx), Offset: offset, Data: data, Close: closeInput})
		if err != nil {
			return err
		}
		taken = machine.ExecInput{Accepted: resp.GetAcceptedOffset(), Closed: resp.GetClosed()}
		return nil
	})
	return taken, err
}

var entryKinds = map[guestv1alpha1.EntryKind]machine.EntryKind{
	guestv1alpha1.EntryKind_ENTRY_KIND_FILE:      machine.EntryFile,
	guestv1alpha1.EntryKind_ENTRY_KIND_DIRECTORY: machine.EntryDirectory,
	guestv1alpha1.EntryKind_ENTRY_KIND_SYMLINK:   machine.EntrySymlink,
	guestv1alpha1.EntryKind_ENTRY_KIND_OTHER:     machine.EntryOther,
}

// ListFiles implements machine.Guest. An entry of a kind this daemon does not
// know is EntryOther. Each message of the agent is passed on as it arrives. A
// stream that breaks is read again, and the entries that sort at or before the
// last one passed on are skipped, as the agent sorts by path.
func (g *Guest) ListFiles(ctx context.Context, id machine.MachineID, path string, send func(entries []machine.FileEntry) error) error {
	var last string
	var sent bool
	return g.run(ctx, id, opFile, func(c guestv1alpha1.GuestServiceClient) error {
		stream, err := c.ListFiles(ctx, &guestv1alpha1.ListFilesRequest{Path: path, Container: machine.ContainerOf(ctx)})
		if err != nil {
			return err
		}
		for {
			msg, err := stream.Recv()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			var run []machine.FileEntry
			for _, e := range msg.GetEntries() {
				if sent && e.GetPath() <= last {
					continue
				}
				kind, known := entryKinds[e.GetKind()]
				if !known {
					kind = machine.EntryOther
				}
				run = append(run, machine.FileEntry{Path: e.GetPath(), Kind: kind, Size: e.GetSize()})
			}
			if len(run) == 0 {
				continue
			}
			if err := send(run); err != nil {
				return err
			}
			last, sent = run[len(run)-1].Path, true
		}
	})
}

// SearchFiles implements machine.Guest, passing on and resuming as ListFiles
// does.
func (g *Guest) SearchFiles(ctx context.Context, id machine.MachineID, path, pattern string, send func(paths []string) error) error {
	var last string
	var sent bool
	return g.run(ctx, id, opSearch, func(c guestv1alpha1.GuestServiceClient) error {
		stream, err := c.SearchFiles(ctx, &guestv1alpha1.SearchFilesRequest{Path: path, Container: machine.ContainerOf(ctx), Pattern: pattern})
		if err != nil {
			return err
		}
		for {
			msg, err := stream.Recv()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			var run []string
			for _, e := range msg.GetMatches() {
				if sent && e.GetPath() <= last {
					continue
				}
				run = append(run, e.GetPath())
			}
			if len(run) == 0 {
				continue
			}
			if err := send(run); err != nil {
				return err
			}
			last, sent = run[len(run)-1], true
		}
	})
}

// SyncClaims implements machine.Guest (ADR 0221).
func (g *Guest) SyncClaims(ctx context.Context, id machine.MachineID) error {
	return g.run(ctx, id, opOther, func(c guestv1alpha1.GuestServiceClient) error {
		_, err := c.SyncClaims(ctx, &guestv1alpha1.SyncClaimsRequest{})
		return err
	})
}

// FreezeClaims implements machine.Guest (ADR 0221).
func (g *Guest) FreezeClaims(ctx context.Context, id machine.MachineID) error {
	return g.run(ctx, id, opOther, func(c guestv1alpha1.GuestServiceClient) error {
		_, err := c.FreezeClaims(ctx, &guestv1alpha1.FreezeClaimsRequest{})
		return err
	})
}

// ThawClaims implements machine.Guest (ADR 0221).
func (g *Guest) ThawClaims(ctx context.Context, id machine.MachineID) error {
	return g.run(ctx, id, opOther, func(c guestv1alpha1.GuestServiceClient) error {
		_, err := c.ThawClaims(ctx, &guestv1alpha1.ThawClaimsRequest{})
		return err
	})
}

// podForm is the Pod-form part of a boot as the agent takes it.
func podForm(p *machine.GuestPod) *guestv1alpha1.PodForm {
	form := &guestv1alpha1.PodForm{ShareProcessNamespace: p.ShareProcessNamespace}
	for _, v := range p.Volumes {
		var medium guestv1alpha1.VolumeMedium
		switch v.Medium {
		case machine.VolumeDisk:
			medium = guestv1alpha1.VolumeMedium_VOLUME_MEDIUM_DISK
		case machine.VolumeMemory:
			medium = guestv1alpha1.VolumeMedium_VOLUME_MEDIUM_MEMORY
		case machine.VolumeImage:
			medium = guestv1alpha1.VolumeMedium_VOLUME_MEDIUM_IMAGE
		case machine.VolumeClaim:
			medium = guestv1alpha1.VolumeMedium_VOLUME_MEDIUM_CLAIM
		}
		form.Volumes = append(form.Volumes, &guestv1alpha1.Volume{Name: v.Name, Medium: medium, SizeBytes: v.SizeBytes, ImageUuid: v.ImageUUID, DiskUuid: v.DiskUUID, FsGroup: v.FSGroup})
	}
	return form
}

// containerStatus is a container as the agent answers it.
func containerStatus(c *guestv1alpha1.Container) (machine.GuestContainerStatus, error) {
	var status machine.GuestContainerStatus
	switch c.GetState() {
	case guestv1alpha1.ContainerState_CONTAINER_STATE_CREATED:
		status.State = machine.ContainerCreated
	case guestv1alpha1.ContainerState_CONTAINER_STATE_RUNNING:
		status.State = machine.ContainerRunning
	case guestv1alpha1.ContainerState_CONTAINER_STATE_EXITED:
		status.State = machine.ContainerExited
	default:
		return status, fmt.Errorf("the guest agent sent container state %v, which this daemon does not know", c.GetState())
	}
	if p := c.GetProcess(); p != nil {
		rec, err := execRecord(p)
		if err != nil {
			return status, err
		}
		status.Process = &rec
	}
	return status, nil
}

// CreateContainer implements machine.Guest.
func (g *Guest) CreateContainer(ctx context.Context, id machine.MachineID, c machine.GuestContainer) (machine.GuestContainerStatus, error) {
	req := &guestv1alpha1.CreateContainerRequest{
		Name:               c.Name,
		KubernetesName:     c.KubernetesName,
		ImageUuid:          c.ImageUUID,
		ImageDigest:        string(c.Image),
		Command:            c.Run.Command,
		Env:                c.Run.Env,
		User:               c.Run.User,
		AdditionalGids:     c.Run.AdditionalGIDs,
		WorkingDir:         c.Run.WorkingDir,
		Files:              runFiles(c.Files),
		Probes:             runProbes(c.Probes),
		CpuMillis:          c.CPUMillis,
		MemoryBytes:        c.MemoryBytes,
		WritableLayerBytes: c.WritableLayerBytes,
		Terminal:           terminalSize(c.Terminal),
		Stdin:              c.Stdin,
		NoNewPrivileges:    c.NoNewPrivileges,
		ReadOnlyRoot:       c.ReadOnlyRoot,
	}
	if c.CapabilitiesSet || len(c.Capabilities) > 0 {
		req.Capabilities = &guestv1alpha1.Capabilities{Names: c.Capabilities}
	}
	for _, m := range c.Mounts {
		req.Mounts = append(req.Mounts, &guestv1alpha1.VolumeMount{Volume: m.Volume, Path: m.Path, SubPath: m.SubPath, ReadOnly: m.ReadOnly})
	}
	var status machine.GuestContainerStatus
	err := g.run(ctx, id, opContainer, func(cl guestv1alpha1.GuestServiceClient) error {
		resp, err := cl.CreateContainer(ctx, req)
		if err != nil {
			return err
		}
		status, err = containerStatus(resp.GetContainer())
		return err
	})
	return status, err
}

// StartContainer implements machine.Guest.
func (g *Guest) StartContainer(ctx context.Context, id machine.MachineID, name string) (machine.GuestContainerStatus, error) {
	var status machine.GuestContainerStatus
	err := g.run(ctx, id, opContainer, func(cl guestv1alpha1.GuestServiceClient) error {
		resp, err := cl.StartContainer(ctx, &guestv1alpha1.StartContainerRequest{Name: name})
		if err != nil {
			return err
		}
		status, err = containerStatus(resp.GetContainer())
		return err
	})
	return status, err
}

// StopContainer implements machine.Guest.
func (g *Guest) StopContainer(ctx context.Context, id machine.MachineID, name string, signal int32, grace time.Duration) (machine.GuestContainerStatus, error) {
	var status machine.GuestContainerStatus
	err := g.run(ctx, id, opContainer, func(cl guestv1alpha1.GuestServiceClient) error {
		resp, err := cl.StopContainer(ctx, &guestv1alpha1.StopContainerRequest{Name: name, Signal: signal, Grace: protoDuration(grace)})
		if err != nil {
			return err
		}
		status, err = containerStatus(resp.GetContainer())
		return err
	})
	return status, err
}

// DeleteContainer implements machine.Guest.
func (g *Guest) DeleteContainer(ctx context.Context, id machine.MachineID, name string) error {
	return g.run(ctx, id, opContainer, func(cl guestv1alpha1.GuestServiceClient) error {
		_, err := cl.DeleteContainer(ctx, &guestv1alpha1.DeleteContainerRequest{Name: name})
		return err
	})
}
