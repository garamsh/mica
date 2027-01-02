package memory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// Guest is an in-memory machine.Guest: one guest per Machine, holding files
// and commands. It does not model a VMM, so it answers whether or not the
// Machine runs; the lifecycle is what refuses a call. Its steps are "health",
// "boot", "catch-up", "exec", "read-exec-output", "signal", "write-exec-input", "resize-terminal",
// "read-file", "write-file", "patch-file", "remove-file", "list-files", "search-files", "terminate", "find-disk", "watch-probes",
// "release-disk", "online-vcpus", "sync-claims", "freeze-claims" and "thaw-claims"; a failing step
// answers machine.ErrGuestUnreachable unless told another error.
type Guest struct {
	Failures

	mu        sync.Mutex
	silent    map[string]bool
	denied    map[string]error
	files     map[machine.MachineID]map[string]*guestFile
	owners    map[machine.MachineID]map[string]machine.IDs
	special   map[machine.MachineID]map[string]bool
	execs     map[machine.ExecID]*guestExec
	signals   map[machine.ExecID][]int32
	catchUps  map[machine.MachineID][]machine.CatchUp
	boots     map[machine.MachineID][]machine.GuestBoot
	bootTimes map[machine.MachineID][]int64
	refused   map[machine.ExecID]string
	loseExec  bool
	retention int
	ends      func(machine.MachineID)
	refuse    error
	terms     map[machine.MachineID]int
	found     map[machine.MachineID]map[machine.DiskID]bool
	// drives answers the drives a VMM has since boot, nil where no test told
	// (SeesDrivesOf); took are the ones a guest took for another disk.
	drives     func(machine.MachineID) []machine.DiskID
	took       map[machine.MachineID]map[machine.DiskID]machine.DiskID
	finds      map[machine.MachineID][]machine.DiskAttachment
	released   map[machine.MachineID]map[machine.DiskID]bool
	held       map[machine.MachineID]map[machine.DiskID]bool
	present    map[machine.MachineID]uint32
	online     map[machine.MachineID]uint32
	devSize    map[machine.MachineID]map[machine.DiskID]uint64
	grows      map[machine.MachineID][]machine.DiskID
	probeFeeds map[machine.MachineID]*probeFeed
	// layerDisks are the disks the layers of each filesystem UUID go by, as
	// Layer names them; plugins are each guest's merged plugins and services
	// its running services' execs; serviceStarts counts each service's starts.
	layerDisks    map[string]machine.DiskID
	plugins       map[machine.MachineID][]machine.GuestPlugin
	services      map[machine.MachineID][]machine.ExecID
	serviceStarts map[string]int
	agent         machine.GuestAgent
	// containers are the containers each Pod-form guest holds.
	containers map[machine.MachineID]map[string]*guestContainer
	created    map[machine.MachineID][]machine.GuestContainer
	// frozen are the guests whose claims are frozen, and claimSteps what each
	// was asked of its claims, in order.
	frozen      map[machine.MachineID]bool
	atClaimStep map[string]func(context.Context) error
	claimSteps  map[machine.MachineID][]string
	// programs is whether Exec runs its command as one of programs.go's.
	programs bool
}

type guestExec struct {
	record machine.ExecRecord
	output []machine.OutputChunk
	next   uint64
	held   int
	// stdin is whether the command was started with an input, and input what
	// it was given, until closed.
	stdin  bool
	input  []byte
	closed bool
	// holdOutput is whether the command was started with its output held.
	holdOutput bool
	// heldReads and reads are how many reads of its output were opened as of a
	// held command, and in all.
	heldReads, reads int
	// sizes are the window sizes of the command's terminal, the one it was
	// started with first, and none for a command on pipes.
	sizes []machine.TerminalSize
	// program is the program of programs.go that runs as the command, and
	// timer what ends it at its time limit; both are unset otherwise.
	program string
	timer   *time.Timer
}

// NewGuest returns a Guest with no files and no commands, holding the newest
// retention bytes of each command's output, all of it when retention is zero.
func NewGuest(retention int) *Guest {
	return &Guest{
		files:         make(map[machine.MachineID]map[string]*guestFile),
		owners:        make(map[machine.MachineID]map[string]machine.IDs),
		special:       make(map[machine.MachineID]map[string]bool),
		execs:         make(map[machine.ExecID]*guestExec),
		signals:       make(map[machine.ExecID][]int32),
		catchUps:      make(map[machine.MachineID][]machine.CatchUp),
		boots:         make(map[machine.MachineID][]machine.GuestBoot),
		bootTimes:     make(map[machine.MachineID][]int64),
		refused:       make(map[machine.ExecID]string),
		terms:         make(map[machine.MachineID]int),
		found:         make(map[machine.MachineID]map[machine.DiskID]bool),
		finds:         make(map[machine.MachineID][]machine.DiskAttachment),
		released:      make(map[machine.MachineID]map[machine.DiskID]bool),
		held:          make(map[machine.MachineID]map[machine.DiskID]bool),
		present:       make(map[machine.MachineID]uint32),
		online:        make(map[machine.MachineID]uint32),
		devSize:       make(map[machine.MachineID]map[machine.DiskID]uint64),
		grows:         make(map[machine.MachineID][]machine.DiskID),
		probeFeeds:    make(map[machine.MachineID]*probeFeed),
		layerDisks:    make(map[string]machine.DiskID),
		plugins:       make(map[machine.MachineID][]machine.GuestPlugin),
		services:      make(map[machine.MachineID][]machine.ExecID),
		serviceStarts: make(map[string]int),
		retention:     retention,
		containers:    make(map[machine.MachineID]map[string]*guestContainer),
		created:       make(map[machine.MachineID][]machine.GuestContainer),
		agent:         machine.GuestAgent{Version: AgentVersion, Features: []string{machine.FeatureTerminal, machine.FeatureRemoveFile, machine.FeaturePlugins, machine.FeatureContainers, machine.FeatureClaims, machine.FeatureHoldOutput, machine.FeatureSharedMemory, machine.FeatureProcessGroup, machine.FeatureDrivers, machine.FeatureWholeRead}},
	}
}

// AgentVersion is the version the substitute's agent says it is, unless told
// another with SetAgent.
const AgentVersion = "memory"

// SetAgent makes every later Boot answer that the agent is this one: a
// version, and the features it and the daemon both serve.
func (g *Guest) SetAgent(agent machine.GuestAgent) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.agent = machine.GuestAgent{Version: agent.Version, Features: slices.Clone(agent.Features)}
}

// Retain makes the guest hold the newest n bytes of each command's output from
// now on, all of it when n is zero.
func (g *Guest) Retain(n int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.retention = n
}

// Digest is the digest of content as a patch names it.
func Digest(content []byte) string {
	sum := sha256.Sum256(content)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// enter counts the step and turns its injected failure into the unreachable
// error, so the lifecycle's mapping of a guest that cannot be reached is the
// one under test.
func (g *Guest) enter(step string) error {
	if err := g.Enter(step); err != nil {
		return errors.Join(machine.ErrGuestUnreachable, err)
	}
	return nil
}

// Health implements machine.Guest.
func (g *Guest) Health(_ context.Context, _ machine.MachineID) error { return g.enter("health") }

// Boot implements machine.Guest. A step failed with a *machine.BootStepError
// is the agent answering that a boot step failed, and is returned as it is.
// It reports the entrypoint's user as resolvedUser resolves it, and the agent
// SetAgent last set.
func (g *Guest) Boot(ctx context.Context, id machine.MachineID, boot machine.GuestBoot) (machine.GuestBooted, error) {
	if err := g.Enter("boot"); err != nil {
		var step *machine.BootStepError
		if errors.As(err, &step) {
			return machine.GuestBooted{}, err
		}
		return machine.GuestBooted{}, errors.Join(machine.ErrGuestUnreachable, err)
	}
	// A call whose context has ended did not reach the guest, as the real
	// channel's would not.
	if err := ctx.Err(); err != nil {
		return machine.GuestBooted{}, errors.Join(machine.ErrGuestUnreachable, err)
	}
	g.mu.Lock()
	if boot.Pod != nil && !slices.Contains(g.agent.Features, machine.FeatureContainers) {
		g.mu.Unlock()
		return machine.GuestBooted{}, machine.ErrPodUnsupported
	}
	if boot.Pod.HasClaims() && !slices.Contains(g.agent.Features, machine.FeatureClaims) {
		g.mu.Unlock()
		return machine.GuestBooted{}, machine.ErrClaimsUnsupported
	}
	if boot.Pod != nil {
		// A guest that boots again holds no container: what a container wrote stays in its
		// writable layer on the root disk, which g.files keeps until DeleteContainer.
		for name := range g.containers[id] {
			delete(g.execs, execKey(machine.WithContainer(context.Background(), name), id, entrypointExec))
		}
		delete(g.containers, id)
	}
	g.boots[id] = append(g.boots[id], boot)
	var sent int64
	if boot.Clock != nil {
		sent = boot.Clock.Now().UnixNano()
	}
	g.bootTimes[id] = append(g.bootTimes[id], sent)
	agent := machine.GuestAgent{Version: g.agent.Version, Features: slices.Clone(g.agent.Features)}
	g.mu.Unlock()
	return machine.GuestBooted{Entrypoint: resolvedUser(boot.User), Agent: agent}, nil
}

// resolvedUser is the user the substitute reports for an entrypoint user: 0:0
// for none and the numbers of a "uid:gid". It resolves no names, and reports
// nil for any other user, as a guest that did not report one.
func resolvedUser(user string) *machine.IDs {
	if user == "" {
		return &machine.IDs{}
	}
	uid, gid, ok := strings.Cut(user, ":")
	if !ok {
		return nil
	}
	u, uErr := strconv.ParseUint(uid, 10, 32)
	gr, gErr := strconv.ParseUint(gid, 10, 32)
	if uErr != nil || gErr != nil {
		return nil
	}
	return &machine.IDs{UID: uint32(u), GID: uint32(gr)}
}

// BootTimes returns the host time, in nanoseconds since the Unix epoch, that
// each boot description sent to the guest of the Machine carried, in order: the
// reading of its Clock when the call was made, or 0 for a description with no
// Clock.
func (g *Guest) BootTimes(id machine.MachineID) []int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.bootTimes[id])
}

// Boots returns the boot descriptions the guest of the Machine was sent, in
// order.
func (g *Guest) Boots(id machine.MachineID) []machine.GuestBoot {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.boots[id])
}

// CatchUp implements machine.Guest.
func (g *Guest) CatchUp(_ context.Context, id machine.MachineID, catchUp machine.CatchUp) error {
	if err := g.enter("catch-up"); err != nil {
		return err
	}
	g.mu.Lock()
	delete(g.frozen, id)
	g.catchUps[id] = append(g.catchUps[id], catchUp)
	g.mu.Unlock()
	return nil
}

// CatchUps returns what the guest of the Machine was told, in order.
func (g *Guest) CatchUps(id machine.MachineID) []machine.CatchUp {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]machine.CatchUp(nil), g.catchUps[id]...)
}

// LoseExecAnswer makes the next Exec start its command and then fail as a call
// that did not get an answer: the command runs and the caller cannot know.
func (g *Guest) LoseExecAnswer() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.loseExec = true
}

// RefuseExec makes Exec answer with a record that says the command did not
// start, for the identifier.
func (g *Guest) RefuseExec(exec machine.ExecID, reason string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refused[exec] = reason
}

// Exec implements machine.Guest: the command starts and runs until Finish.
func (g *Guest) Exec(ctx context.Context, id machine.MachineID, exec machine.ExecID, spec machine.ExecSpec) (machine.ExecRecord, error) {
	if err := g.enter("exec"); err != nil {
		return machine.ExecRecord{}, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if reason, ok := g.refused[exec]; ok {
		return machine.ExecRecord{ID: exec, Status: machine.ExecNotStarted, Reason: reason}, nil
	}
	key := execKey(ctx, id, exec)
	e, ok := g.execs[key]
	if !ok {
		e = &guestExec{record: machine.ExecRecord{ID: exec, Status: machine.ExecStarted}, stdin: spec.Stdin, holdOutput: spec.HoldOutput}
		if spec.Terminal != nil {
			e.sizes = []machine.TerminalSize{*spec.Terminal}
		}
		if g.programs {
			run, err := g.runOf(ctx, id, spec)
			if err != nil {
				return machine.ExecRecord{}, err
			}
			if reason := g.startProgram(id, e, spec, run); reason != "" {
				e.record = machine.ExecRecord{ID: exec, Status: machine.ExecNotStarted, Reason: reason}
			}
		}
		g.execs[key] = e
	}
	if g.loseExec {
		g.loseExec = false
		return machine.ExecRecord{}, machine.ErrGuestUnreachable
	}
	return e.record, nil
}

// Started returns how many commands the guests were started with the
// identifier: one or none, since a repeat starts nothing.
func (g *Guest) Started(exec machine.ExecID) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, ok := g.execs[exec]; ok {
		return 1
	}
	return 0
}

// Emit makes the command print the data on the stream, and drops the oldest
// chunks beyond the retention.
func (g *Guest) Emit(exec machine.ExecID, stream machine.OutputStream, data string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.emit(g.execs[exec], stream, data)
}

// emit appends the data to the command's output. g.mu is held.
func (g *Guest) emit(e *guestExec, stream machine.OutputStream, data string) {
	e.output = append(e.output, machine.OutputChunk{Stream: stream, Offset: e.next, Data: []byte(data)})
	e.next += uint64(len(data))
	e.held += len(data)
	for g.retention > 0 && e.held > g.retention && len(e.output) > 1 {
		e.held -= len(e.output[0].Data)
		e.output = e.output[1:]
	}
}

// Finish ends the command with the exit code.
func (g *Guest) Finish(exec machine.ExecID, exitCode int32) {
	g.mu.Lock()
	defer g.mu.Unlock()
	r := &g.execs[exec].record
	r.Status, r.ExitCode = machine.ExecExited, exitCode
}

// FinishTimedOut ends the command as the guest ends one at its time limit:
// killed by SIGKILL, with the record saying so.
func (g *Guest) FinishTimedOut(exec machine.ExecID) {
	g.mu.Lock()
	defer g.mu.Unlock()
	r := &g.execs[exec].record
	r.Status, r.TermSignal, r.TimedOut = machine.ExecExited, 9, true
}

// FinishAt ends the command with the exit code, and the time the guest read
// when it reaped it.
func (g *Guest) FinishAt(exec machine.ExecID, exitCode int32, at time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	r := &g.execs[exec].record
	r.Status, r.ExitCode, r.EndedAt = machine.ExecExited, exitCode, at
}

// Signal implements machine.Guest: a command that runs takes the signal, which
// Signals reports, and one that has ended refuses it.
func (g *Guest) Signal(ctx context.Context, id machine.MachineID, exec machine.ExecID, signal int32) error {
	if err := g.enter("signal"); err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	e, ok := g.execs[execKey(ctx, id, exec)]
	switch {
	case !ok:
		return machine.ErrExecAbsent
	case e.record.Status != machine.ExecStarted:
		return machine.ErrExecNotRunning
	}
	g.signals[exec] = append(g.signals[exec], signal)
	if e.program != "" && endsProgram(signal) {
		endProgram(e, signal)
	}
	return nil
}

// WriteExecInput implements machine.Guest: a command started with an input
// takes the bytes, which Input reports, and the same offset again writes
// nothing twice.
func (g *Guest) WriteExecInput(ctx context.Context, id machine.MachineID, exec machine.ExecID, offset uint64, data []byte, closeInput bool) (machine.ExecInput, error) {
	if err := g.enter("write-exec-input"); err != nil {
		return machine.ExecInput{}, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	e, ok := g.execs[execKey(ctx, id, exec)]
	switch {
	case !ok:
		return machine.ExecInput{}, machine.ErrExecAbsent
	case !e.stdin && e.sizes == nil, e.record.Status != machine.ExecStarted:
		// A command on a terminal takes input whatever stdin says.
		return machine.ExecInput{}, machine.ErrExecNotRunning
	case offset > uint64(len(e.input)):
		return machine.ExecInput{}, machine.ErrInputInvalid
	}
	fresh := data[min(uint64(len(e.input))-offset, uint64(len(data))):]
	if e.closed && len(fresh) > 0 {
		return machine.ExecInput{}, machine.ErrExecNotRunning
	}
	e.input = append(e.input, fresh...)
	e.closed = e.closed || closeInput
	g.takeInput(e, fresh)
	return machine.ExecInput{Accepted: uint64(len(e.input)), Closed: e.closed}, nil
}

// ResizeTerminal implements machine.Guest: a running command on a terminal
// takes the size, which TerminalSizes reports, and any other command refuses
// it.
func (g *Guest) ResizeTerminal(ctx context.Context, id machine.MachineID, exec machine.ExecID, size machine.TerminalSize) error {
	if err := g.enter("resize-terminal"); err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	e, ok := g.execs[execKey(ctx, id, exec)]
	switch {
	case !ok:
		return machine.ErrExecAbsent
	case e.sizes == nil, e.record.Status != machine.ExecStarted:
		return machine.ErrExecNotRunning
	}
	e.sizes = append(e.sizes, size)
	return nil
}

// TerminalSizes returns the window sizes the command's terminal was given, the
// one it started with first, or nil for a command on pipes.
func (g *Guest) TerminalSizes(exec machine.ExecID) []machine.TerminalSize {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.execs[exec].sizes)
}

// Input returns what the command was given and whether its input is closed.
func (g *Guest) Input(exec machine.ExecID) (data []byte, closed bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	e := g.execs[exec]
	return slices.Clone(e.input), e.closed
}

// Held reports whether the command of the Machines' own roots was started with
// its output held for its reader.
func (g *Guest) Held(exec machine.ExecID) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, e := range g.execs {
		if e.record.ID == exec && e.holdOutput {
			return true
		}
	}
	return false
}

// Reads reports how many reads of the output of the command of the Machines'
// own roots were opened, and how many of them as of a held command.
func (g *Guest) Reads(exec machine.ExecID) (held, all int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, e := range g.execs {
		if e.record.ID == exec {
			held, all = held+e.heldReads, all+e.reads
		}
	}
	return held, all
}

// Signals returns the signals the command took, in order.
func (g *Guest) Signals(exec machine.ExecID) []int32 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.signals[exec])
}

// ReadExecOutput implements machine.Guest.
func (g *Guest) ReadExecOutput(ctx context.Context, id machine.MachineID, exec machine.ExecID, read machine.OutputRead, send func(machine.OutputChunk) error) (machine.ExecRecord, error) {
	if err := g.enter("read-exec-output"); err != nil {
		return machine.ExecRecord{}, err
	}
	g.mu.Lock()
	e, ok := g.execs[execKey(ctx, id, exec)]
	if !ok {
		g.mu.Unlock()
		return machine.ExecRecord{}, machine.ErrExecAbsent
	}
	e.reads++
	if read.Held {
		e.heldReads++
	}
	after, tail := read.After, read.Tail
	if tail > 0 {
		after = e.next - min(tail, e.next)
		if len(e.output) > 0 {
			after = max(after, e.output[0].Offset)
		}
	}
	if len(e.output) > 0 && after < e.output[0].Offset {
		earliest := e.output[0].Offset
		g.mu.Unlock()
		return machine.ExecRecord{}, &machine.OutputGoneError{Earliest: earliest}
	}
	var chunks []machine.OutputChunk
	for _, c := range e.output {
		if c.Offset+uint64(len(c.Data)) > after {
			if tail > 0 && c.Offset < after {
				c.Data, c.Offset = c.Data[after-c.Offset:], after
			}
			chunks = append(chunks, c)
		}
	}
	record := e.record
	g.mu.Unlock()
	for _, c := range chunks {
		if err := send(c); err != nil {
			return machine.ExecRecord{}, err
		}
	}
	return record, nil
}

// PutFile makes the guest of the Machine hold the file.
func (g *Guest) PutFile(id machine.MachineID, path, content string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.files[id] == nil {
		g.files[id] = make(map[string]*guestFile)
	}
	g.files[id][path] = &guestFile{content: []byte(content)}
}

// PutSpecial makes the path name something that is not a regular file.
func (g *Guest) PutSpecial(id machine.MachineID, path string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.special[id] == nil {
		g.special[id] = make(map[string]bool)
	}
	g.special[id][path] = true
}

// File returns the content of the file.
func (g *Guest) File(id machine.MachineID, path string) (string, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f, ok := g.files[id][path]
	if !ok {
		return "", false
	}
	return string(f.content), true
}

// ContainerFile is File for the writable layer of a container of the Machine.
func (g *Guest) ContainerFile(id machine.MachineID, container, path string) (string, bool) {
	return g.File(scope(machine.WithContainer(context.Background(), container), id), path)
}

// Owner returns the owner the last write or patch that named one gave the
// file, and whether one did.
func (g *Guest) Owner(id machine.MachineID, path string) (machine.IDs, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	o, ok := g.owners[id][path]
	return o, ok
}

// own records the owner a write named, if it named one. The caller holds mu.
func (g *Guest) own(id machine.MachineID, path string, owner *machine.IDs) {
	if owner == nil {
		return
	}
	if g.owners[id] == nil {
		g.owners[id] = make(map[string]machine.IDs)
	}
	g.owners[id][path] = *owner
}

// guestFile is a regular file. A write and a patch give its path another one,
// as the Guest Agent's rename does, and a program of a command changes the
// content of this one, which a read that holds it open sees.
type guestFile struct{ content []byte }

// open returns the file or why it cannot be read.
func (g *Guest) open(id machine.MachineID, path string) (*guestFile, error) {
	if g.special[id][path] {
		return nil, machine.ErrNotRegular
	}
	f, ok := g.files[id][path]
	if !ok {
		return nil, machine.ErrFileAbsent
	}
	return f, nil
}

// ReadFile implements machine.Guest, in chunks of four bytes, or in 64 chunks
// of a larger file. Each holds what the file does as it is sent, and the last is
// held back until the file is known to hold what was read, as the Guest Agent
// does.
func (g *Guest) ReadFile(ctx context.Context, id machine.MachineID, path string, send func([]byte) error) error {
	id = scope(ctx, id)
	if err := g.enter("read-file"); err != nil {
		return err
	}
	g.mu.Lock()
	f, err := g.open(id, path)
	g.mu.Unlock()
	if err != nil {
		return err
	}
	var read []byte
	for sent, ended := 0, false; !ended; {
		g.mu.Lock()
		size := max(4, len(f.content)/64)
		chunk := slices.Clone(f.content[min(len(read), len(f.content)):min(len(read)+size, len(f.content))])
		read = append(read, chunk...)
		ended = len(chunk) == 0
		changed := ended && !bytes.HasPrefix(f.content, read)
		g.mu.Unlock()
		if changed {
			return fmt.Errorf("%w: %s", machine.ErrFileChanged, path)
		}
		if ahead := len(read) - len(chunk); sent < ahead {
			if err := send(slices.Clone(read[sent:ahead])); err != nil {
				return err
			}
			sent = ahead
		}
	}
	return nil
}

// WriteFile implements machine.Guest.
func (g *Guest) WriteFile(ctx context.Context, id machine.MachineID, path string, owner *machine.IDs, content io.Reader) error {
	id = scope(ctx, id)
	if err := g.enter("write-file"); err != nil {
		return err
	}
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, content); err != nil {
		return err // the stream broke: the old content stays
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.special[id][path] {
		return machine.ErrNotRegular
	}
	if g.files[id] == nil {
		g.files[id] = make(map[string]*guestFile)
	}
	g.files[id][path] = &guestFile{content: buf.Bytes()}
	g.own(id, path, owner)
	return nil
}

// PatchFile implements machine.Guest. The patch is a unified diff, applied as
// the Guest Agent applies one; a diff that does not apply to the file, or that
// does not bring it to the expected digest, leaves the file as it was and is
// machine.ErrPatchPrecondition.
func (g *Guest) PatchFile(ctx context.Context, id machine.MachineID, path, base, expected string, owner *machine.IDs, patch []byte) (machine.PatchOutcome, error) {
	id = scope(ctx, id)
	if err := g.enter("patch-file"); err != nil {
		return 0, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	f, err := g.open(id, path)
	if err != nil {
		return 0, err
	}
	current := f.content
	switch Digest(current) {
	case expected:
		return machine.PatchAlreadyApplied, nil
	case base:
		patched, err := applyUnifiedDiff(current, patch)
		if err != nil {
			return 0, fmt.Errorf("%w: the patch does not apply: %v", machine.ErrPatchPrecondition, err)
		}
		if Digest(patched) != expected {
			return 0, fmt.Errorf("%w: the patched file is not at the expected digest", machine.ErrPatchPrecondition)
		}
		g.files[id][path] = &guestFile{content: patched}
		g.own(id, path, owner)
		return machine.PatchApplied, nil
	}
	return 0, machine.ErrPatchPrecondition
}

// RemoveFile implements machine.Guest. The substitute holds no directory of
// its own: a path with files under it is a directory that is not empty, one
// with none names nothing, and one below a file is below no directory.
func (g *Guest) RemoveFile(ctx context.Context, id machine.MachineID, path string) error {
	id = scope(ctx, id)
	if err := g.enter("remove-file"); err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for p := range g.files[id] {
		if strings.HasPrefix(path, p+"/") {
			return fmt.Errorf("%w: %s", machine.ErrNotDirectory, p)
		}
	}
	if _, isFile := g.files[id][path]; isFile || g.special[id][path] {
		delete(g.files[id], path)
		delete(g.owners[id], path)
		delete(g.special[id], path)
		return nil
	}
	dir := strings.TrimSuffix(path, "/") + "/"
	for p := range g.files[id] {
		if strings.HasPrefix(p, dir) {
			return machine.ErrDirectoryNotEmpty
		}
	}
	return machine.ErrFileAbsent
}

// entriesPerMessage is how many entries a run holds, as the Guest Agent's
// messages do.
const entriesPerMessage = 512

// ListFiles implements machine.Guest: the files directly under path, and the
// directories that hold deeper ones, in runs of entriesPerMessage. A path with
// nothing under it is absent.
func (g *Guest) ListFiles(ctx context.Context, id machine.MachineID, path string, send func([]machine.FileEntry) error) error {
	id = scope(ctx, id)
	if err := g.enter("list-files"); err != nil {
		return err
	}
	out, err := g.list(id, path)
	if err != nil {
		return err
	}
	for len(out) > 0 {
		n := min(entriesPerMessage, len(out))
		if err := send(out[:n]); err != nil {
			return err
		}
		out = out[n:]
	}
	return nil
}

func (g *Guest) list(id machine.MachineID, path string) ([]machine.FileEntry, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, isFile := g.files[id][path]; isFile {
		return nil, machine.ErrNotDirectory
	}
	dir := strings.TrimSuffix(path, "/") + "/"
	dirs := make(map[string]bool)
	var out []machine.FileEntry
	for p, f := range g.files[id] {
		rest, under := strings.CutPrefix(p, dir)
		if !under {
			continue
		}
		if name, _, deeper := strings.Cut(rest, "/"); deeper {
			if !dirs[name] {
				dirs[name] = true
				out = append(out, machine.FileEntry{Path: dir + name, Kind: machine.EntryDirectory})
			}
			continue
		}
		kind := machine.EntryFile
		if g.special[id][p] {
			kind = machine.EntryOther
		}
		out = append(out, machine.FileEntry{Path: p, Kind: kind, Size: uint64(len(f.content))})
	}
	if len(out) == 0 {
		return nil, machine.ErrFileAbsent
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// SearchFiles implements machine.Guest: the files under path whose path
// relative to it matches the pattern, in runs of entriesPerMessage. The
// pattern is the Guest Agent's glob (glob.go). Unlike the agent it finds files
// only, never a directory. A path that names a file is machine.ErrNotDirectory,
// and one with nothing under it is machine.ErrFileAbsent, as ListFiles answers.
func (g *Guest) SearchFiles(ctx context.Context, id machine.MachineID, path, pattern string, send func([]string) error) error {
	id = scope(ctx, id)
	if err := g.enter("search-files"); err != nil {
		return err
	}
	re, err := compileGlob(pattern)
	if err != nil {
		return fmt.Errorf("%w: pattern %q: %v", machine.ErrPatternInvalid, pattern, err)
	}
	dir := strings.TrimSuffix(path, "/") + "/"
	g.mu.Lock()
	_, isFile := g.files[id][path]
	var out []string
	found := false
	for p := range g.files[id] {
		rest, under := strings.CutPrefix(p, dir)
		found = found || under
		if under && matchGlob(re, rest) {
			out = append(out, p)
		}
	}
	g.mu.Unlock()
	switch {
	case isFile:
		return machine.ErrNotDirectory
	case !found:
		return machine.ErrFileAbsent
	}
	sort.Strings(out)
	for len(out) > 0 {
		n := min(entriesPerMessage, len(out))
		if err := send(out[:n]); err != nil {
			return err
		}
		out = out[n:]
	}
	return nil
}

// EndsMachineWith makes a Terminate end the Machine by calling f, as an agent
// whose entrypoint stops on SIGTERM does. Without it the guest has nothing to
// end a Machine with, and Terminate answers as a call that did not reach an
// agent, so a lifecycle over this substitute falls back to the Driver.
func (g *Guest) EndsMachineWith(f func(machine.MachineID)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.ends = f
}

// RefuseTerminate makes Terminate answer err, as an agent that was reached and
// refused the request does: it is not machine.ErrGuestUnreachable. A nil err
// ends the refusal.
func (g *Guest) RefuseTerminate(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refuse = err
}

// Terminate implements machine.Guest.
func (g *Guest) Terminate(ctx context.Context, id machine.MachineID) error {
	if err := g.enter("terminate"); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(machine.ErrGuestUnreachable, err)
	}
	g.mu.Lock()
	if g.refuse != nil {
		defer g.mu.Unlock()
		return g.refuse
	}
	ends := g.ends
	if ends != nil {
		g.terms[id]++
	}
	g.mu.Unlock()
	if ends == nil {
		return machine.ErrGuestUnreachable
	}
	ends(id)
	return nil
}

// FindDisk implements machine.Guest: the guest finds the disk and records it,
// whether it is new or one it released.
func (g *Guest) FindDisk(ctx context.Context, id machine.MachineID, a machine.DiskAttachment) error {
	disk := a.Disk
	if err := g.enter("find-disk"); err != nil {
		return err
	}
	if err := g.answer(ctx, "find-disk"); err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.found[id] == nil {
		g.found[id] = make(map[machine.DiskID]bool)
	}
	if !g.found[id][disk] {
		if err := g.takeNew(id, disk); err != nil {
			return err
		}
	}
	g.found[id][disk] = true
	g.finds[id] = append(g.finds[id], a)
	delete(g.released[id], disk)
	return nil
}

// SeesDrivesOf has each guest see the drives d has put on its VMM since boot,
// and find a disk as the Guest Agent does: by its being the one device that is
// not accounted for.
func (g *Guest) SeesDrivesOf(d *Driver) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.drives, g.took = d.HotDisks, map[machine.MachineID]map[machine.DiskID]machine.DiskID{}
}

// TookFor is the disk whose device the guest took for disk, disk itself where
// it took the right one.
func (g *Guest) TookFor(id machine.MachineID, disk machine.DiskID) machine.DiskID {
	g.mu.Lock()
	defer g.mu.Unlock()
	if other, wrong := g.took[id][disk]; wrong {
		return other
	}
	return disk
}

// takeNew has the guest take the one new device for disk. The caller holds mu.
func (g *Guest) takeNew(id machine.MachineID, disk machine.DiskID) error {
	if g.drives == nil {
		return nil
	}
	accounted := map[machine.DiskID]bool{}
	for have := range g.found[id] {
		if other, ok := g.took[id][have]; ok {
			have = other
		}
		accounted[have] = true
	}
	var unaccounted []machine.DiskID
	for _, drive := range g.drives(id) {
		if !accounted[drive] {
			unaccounted = append(unaccounted, drive)
		}
	}
	switch len(unaccounted) {
	case 0:
		return errors.New("no unaccounted virtio block device appeared after the rescan")
	case 1:
	default:
		return errors.New("more than one unaccounted virtio block device")
	}
	if g.took[id] == nil {
		g.took[id] = map[machine.DiskID]machine.DiskID{}
	}
	g.took[id][disk] = unaccounted[0]
	return nil
}

// GrowDisk implements machine.Guest: it records the call and answers the device
// size set with SetDeviceSize, zero when none was set. A disk the guest has not
// found, or released, is machine.ErrDiskUnknown.
func (g *Guest) GrowDisk(ctx context.Context, id machine.MachineID, disk machine.DiskID) (uint64, error) {
	if err := g.enter("grow-disk"); err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, errors.Join(machine.ErrGuestUnreachable, err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.found[id][disk] {
		return 0, machine.ErrDiskUnknown
	}
	g.grows[id] = append(g.grows[id], disk)
	return g.devSize[id][disk], nil
}

// ReleaseDisk implements machine.Guest: it releases a disk the guest found,
// unless the disk is held open (HoldDisk). A disk it already released is
// released again without effect, and machine.ErrDiskUnknown is the answer for
// one it never found.
func (g *Guest) ReleaseDisk(ctx context.Context, id machine.MachineID, disk machine.DiskID) error {
	if err := g.enter("release-disk"); err != nil {
		return err
	}
	if err := g.answer(ctx, "release-disk"); err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.released[id][disk] {
		return nil
	}
	if !g.found[id][disk] {
		return machine.ErrDiskUnknown
	}
	if g.held[id][disk] {
		return machine.ErrDiskInUse
	}
	delete(g.found[id], disk)
	if g.released[id] == nil {
		g.released[id] = make(map[machine.DiskID]bool)
	}
	g.released[id][disk] = true
	return nil
}

// FindSharedMemory implements machine.Guest.
func (g *Guest) FindSharedMemory(ctx context.Context, _ machine.MachineID) error {
	if err := g.enter("find-shared-memory"); err != nil {
		return err
	}
	return g.answer(ctx, "find-shared-memory")
}

// ReleaseSharedMemory implements machine.Guest.
func (g *Guest) ReleaseSharedMemory(ctx context.Context, _ machine.MachineID) error {
	if err := g.enter("release-shared-memory"); err != nil {
		return err
	}
	return g.answer(ctx, "release-shared-memory")
}

// Silence has the guest never answer a step about its shared memory, about a
// disk, about a container or "apply-plugins", or answer it again.
func (g *Guest) Silence(step string, silent bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.silent == nil {
		g.silent = map[string]bool{}
	}
	g.silent[step] = silent
}

// Refuse has the guest answer a step about its shared memory with err, where
// FailAt has it not reached.
func (g *Guest) Refuse(step string, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.denied == nil {
		g.denied = map[string]error{}
	}
	g.denied[step] = err
}

func (g *Guest) answer(ctx context.Context, step string) error {
	g.mu.Lock()
	silent, refused := g.silent[step], g.denied[step]
	g.mu.Unlock()
	if silent {
		// As the channel reports a deadline: not as a guest it did not reach.
		<-ctx.Done()
		return ctx.Err()
	}
	if err := unreachable(ctx); err != nil {
		return err
	}
	return refused
}

// unreachable is the failure of a call whose context has ended.
func unreachable(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return errors.Join(machine.ErrGuestUnreachable, err)
	}
	return nil
}

// PresentVcpus sets how many vCPUs the VMM has presented to the guest of the
// Machine, as a hot-plug that has not finished leaves fewer than the Driver
// asked for. Until it is set, every vCPU asked for is present. A vCPU the VMM
// removes goes offline in the guest, so lowering the count lowers what is online.
func (g *Guest) PresentVcpus(id machine.MachineID, n uint32) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.present[id] = n
	if g.online[id] > n {
		g.online[id] = n
	}
}

// OnlineVcpus implements machine.Guest: the guest onlines the CPUs asked for
// that are present, and reports the count online. It takes none offline: the
// count falls only when the VMM removes a vCPU (PresentVcpus).
func (g *Guest) OnlineVcpus(ctx context.Context, id machine.MachineID, vcpus uint32) (machine.GuestSize, error) {
	if err := g.enter("online-vcpus"); err != nil {
		return machine.GuestSize{}, err
	}
	if err := ctx.Err(); err != nil {
		return machine.GuestSize{}, errors.Join(machine.ErrGuestUnreachable, err)
	}
	if vcpus == 0 {
		return machine.GuestSize{}, errors.New("the guest agent refused 0 vCPUs: at least 1 stays online")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	reach := vcpus
	if n, ok := g.present[id]; ok && n < reach {
		reach = n
	}
	if g.online[id] < reach {
		g.online[id] = reach
	}
	return machine.GuestSize{VCPUs: g.online[id]}, nil
}

// HoldDisk makes the guest use the disk, as a mounted filesystem does, so that
// ReleaseDisk refuses it, or ends the use when open is false.
func (g *Guest) HoldDisk(id machine.MachineID, disk machine.DiskID, open bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.held[id] == nil {
		g.held[id] = make(map[machine.DiskID]bool)
	}
	g.held[id][disk] = open
}

// DiskFound reports whether the guest of the Machine has found the disk and not
// released it.
func (g *Guest) DiskFound(id machine.MachineID, disk machine.DiskID) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.found[id][disk]
}

// Finds returns every FindDisk the guest of the Machine took, in order, as the
// attachment each carried.
func (g *Guest) Finds(id machine.MachineID) []machine.DiskAttachment {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.finds[id])
}

// SetDeviceSize sets the size GrowDisk reports for the disk of the Machine: what
// the guest sees of the device.
func (g *Guest) SetDeviceSize(id machine.MachineID, disk machine.DiskID, size uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.devSize[id] == nil {
		g.devSize[id] = make(map[machine.DiskID]uint64)
	}
	g.devSize[id][disk] = size
}

// Grows returns the disks of every GrowDisk the guest of the Machine served, in
// order.
func (g *Guest) Grows(id machine.MachineID) []machine.DiskID {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.grows[id])
}

// Terminated returns how many Terminate calls the guest of the Machine took.
func (g *Guest) Terminated(id machine.MachineID) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.terms[id]
}

// Layer makes the device of the disk carry an EROFS of the filesystem UUID, as
// a layer's does, so ApplyPlugins finds the layer of that UUID among the disks
// a guest found, and a merged layer's disk is in use.
func (g *Guest) Layer(disk machine.DiskID, uuid string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.layerDisks[uuid] = disk
}

// Plugins returns the plugins the guest of the Machine merged last.
func (g *Guest) Plugins(id machine.MachineID) []machine.GuestPlugin {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.plugins[id])
}

// ApplyPlugins implements machine.Guest. A plugin is refused when its base
// names an OS other than "memory" and is not empty; each layer's UUID must be
// one Layer named, of a disk the guest found, and a merged layer's disk is in
// use until a later list leaves it. The services of the plugins merged before
// end by SIGTERM, and each service of the list starts as an exec
// "service/<plugin>/<service>/<n>", running its argv as Exec does.
func (g *Guest) ApplyPlugins(ctx context.Context, id machine.MachineID, plugins []machine.GuestPlugin) ([]machine.PluginServiceExec, error) {
	if err := g.enter("apply-plugins"); err != nil {
		return nil, err
	}
	if err := g.answer(ctx, "apply-plugins"); err != nil {
		return nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	var held []machine.DiskID
	for _, p := range plugins {
		if p.Base.OSID != "" && p.Base.OSID != "memory" {
			return nil, &machine.PluginRefusedError{Plugin: p.Name, Reason: fmt.Sprintf("built for %q, and the guest is memory", p.Base.OSID)}
		}
		for _, uuid := range []string{p.UsrUUID, p.EtcUUID} {
			if uuid == "" {
				continue
			}
			disk, ok := g.layerDisks[uuid]
			if !ok || !g.found[id][disk] {
				return nil, fmt.Errorf("no block device carries the filesystem UUID %s", uuid)
			}
			held = append(held, disk)
		}
	}
	for _, exec := range g.services[id] {
		if e := g.execs[exec]; e != nil && e.record.Status == machine.ExecStarted {
			e.record.Status, e.record.TermSignal = machine.ExecExited, 15
			if e.timer != nil {
				e.timer.Stop()
			}
		}
	}
	for _, p := range g.plugins[id] {
		for _, uuid := range []string{p.UsrUUID, p.EtcUUID} {
			if disk, ok := g.layerDisks[uuid]; ok {
				delete(g.held[id], disk)
			}
		}
	}
	if g.held[id] == nil {
		g.held[id] = make(map[machine.DiskID]bool)
	}
	for _, disk := range held {
		g.held[id][disk] = true
	}
	g.services[id] = nil
	var execs []machine.PluginServiceExec
	for _, p := range plugins {
		for _, svc := range p.Services {
			key := p.Name + "/" + svc.Name
			g.serviceStarts[key]++
			exec := machine.ExecID(fmt.Sprintf("service/%s/%d", key, g.serviceStarts[key]))
			e := &guestExec{record: machine.ExecRecord{ID: exec, Status: machine.ExecStarted}}
			if g.programs {
				spec := machine.ExecSpec{Command: slices.Clone(svc.Argv)}
				run, err := g.runOf(ctx, id, spec)
				if err == nil {
					if reason := g.startProgram(id, e, spec, run); reason != "" {
						e.record = machine.ExecRecord{ID: exec, Status: machine.ExecNotStarted, Reason: reason}
					}
				}
			}
			g.execs[exec] = e
			g.services[id] = append(g.services[id], exec)
			execs = append(execs, machine.PluginServiceExec{Plugin: p.Name, Service: svc.Name, Exec: exec})
		}
	}
	g.plugins[id] = slices.Clone(plugins)
	return execs, nil
}
