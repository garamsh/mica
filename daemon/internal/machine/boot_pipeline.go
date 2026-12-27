package machine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
)

// bootPlan is what a call that brings a VMM up chooses; the sequence is the
// pipeline's. Start and RestoreSnapshot each fill one in.
type bootPlan struct {
	machine Machine
	// kernel is the file a boot gives the VMM; a restore gives none.
	kernel KernelFile
	// initrd is the boot set's initrd, given to an OS-form boot only.
	initrd KernelFile
	// restoredDisks are the disks the VMM is given at boot after the image and
	// the root disk: a restore's recorded disks, which its saved state already
	// holds (ADR 0041). Start gives none; it hot-plugs its disks.
	restoredDisks []DiskAttachment
	// restoredLayers are a restore's recorded plugin layers, which its saved
	// state holds as it holds the recorded disks (ADR 0184).
	restoredLayers []BlockDevice
	// claims are the locked disks of the Machine's claim volumes, which follow
	// the root disk in the VMM at a boot and at a restore (ADR 0221).
	claims heldClaims
	// newIdentity is set for a restore that gives the guest a new identity
	// (BootSpec.NewIdentity).
	newIdentity bool
	// describe is the Driver's description of the VMM process.
	describe func(ctx context.Context, boot BootSpec) (ProcessDescription, error)
	// vmm is the Driver step that returns once the started VMM's VM runs, or,
	// for a restore, is loaded and paused.
	vmm func(ctx context.Context, boot BootSpec) error
	// resume runs the VM a restore loaded; a boot has none.
	resume func(ctx context.Context) error
	// guest is the step that tells the guest what it needs, given the image as
	// the node holds it. Its errors are framed by the plan. An OS-form boot has
	// none.
	guest func(ctx context.Context, image LocatedImage) error
	// guestWhile names what the guest step is doing, for the reason given
	// when it outlasts the boot timeout.
	guestWhile string
}

// begun is what a bring-up has made that its unwind removes. start says that the
// supervisor was asked to start the VMM, which a start that fails can leave
// behind, and vmm that a VMM process exists or existed.
type begun struct{ network, start, vmm bool }

// bootResult is the outcome of a bring-up or of its unwind. failure is nil when
// the VMM is up. Otherwise the first-stage unwind has run: endErr is set when
// the VMM that exists could not be ended, in which case its network is kept,
// and withdrawErr when the network could not be removed.
type bootResult struct {
	failure *Error
	// kernelDigest is the digest of the kernel file the Driver's description
	// names, set when the VMM is up.
	kernelDigest string
	begun        begun
	endErr       error
	withdrawErr  error
}

// reason is the failure's reason, extended by what the unwind could not do.
func (r bootResult) reason() string {
	reason := r.failure.Reason
	if r.endErr != nil {
		reason += vmmNotGone + r.endErr.Error()
	}
	if r.withdrawErr != nil {
		reason += fmt.Sprintf("; the network could not be removed: %v", r.withdrawErr)
	}
	return reason
}

// bringUp runs the sequence that makes a Machine's VMM run: the run directory,
// the block devices, the network, the Driver's description, the VMM under its
// supervisor (the step that hands over the current fencing expiry), the wait
// for its VM, and the guest step. A failure ends the VMM it started and
// withdraws the network it applied, and says what could not be undone.
func (s *service) bringUp(ctx context.Context, p bootPlan) bootResult {
	m := p.machine
	id := m.ID
	var up begun
	stopped := func(failure *Error) bootResult { return s.unwind(ctx, id, up, failure) }

	boot := BootSpec{Kernel: p.kernel, Resources: m.Resources, Ceiling: m.Ceiling, Cgroup: m.Cgroup, Hardware: m.Hardware, NewIdentity: p.newIdentity}
	if m.OS != nil {
		boot.Initrd, boot.CommandLine = p.initrd, m.OS.CommandLine
	}
	if m.HostDirectory != nil {
		hd := *m.HostDirectory
		boot.HostDirectory, boot.Virtiofsd, boot.HostDirectoryRoot = &hd, s.hostDirs.Virtiofsd(), s.hostDirs.Root()
	}
	var err error
	if boot.RunDir, err = s.supervisor.RunDir(id); err != nil {
		return stopped(fail(ErrFailed, "name the run directory: %v", err))
	}
	devices, image, err := s.bootDevices(ctx, m)
	if err != nil {
		return stopped(asFailure(err))
	}
	restored, err := s.diskDevices(ctx, p.restoredDisks...)
	if err != nil {
		return stopped(asFailure(err))
	}
	if err := p.claims.give(m.User); err != nil {
		return stopped(fail(ErrFailed, "%v", err))
	}
	boot.Devices, boot.RecordedDisks = append(devices, p.claims.devices()...), append(restored, p.restoredLayers...)
	tap, err := s.network.Apply(ctx, id, m.User, m.Policy)
	if err != nil {
		return stopped(fail(ErrPreconditionFailed, "the network policy was not applied: %v", err))
	}
	up.network = true
	// After the network, whose removal the unwind goes by.
	if dir, failure := s.readySharedMemory(m); failure != nil {
		return stopped(failure)
	} else {
		boot.SharedDir = dir
	}
	boot.Network = NetworkDevice{Tap: tap, MAC: m.Network.MAC}
	process, err := p.describe(ctx, boot)
	if errors.Is(err, ErrUnsupported) {
		return stopped(fail(ErrUnsupported, "describe the VMM process: %v", err))
	}
	if err != nil {
		return stopped(fail(ErrFailed, "describe the VMM process: %v", err))
	}
	process = process.For(boot)
	process.HeldFiles = p.claims.locks()
	up.start = true
	if err := s.supervisor.Start(ctx, id, process, m.User); err != nil {
		return stopped(fail(ErrFailed, "start the VMM process: %v", err))
	}
	up.vmm = true
	if p.resume == nil {
		if err := p.claims.renew(); err != nil {
			return stopped(fail(ErrFailed, "%v", err))
		}
	}
	if err := s.awaitVMM(ctx, id, func(ctx context.Context) error { return p.vmm(ctx, boot) }); err != nil {
		return stopped(fail(ErrFailed, "%v%s", err, s.vmmOutput(ctx, id)))
	}
	if p.resume != nil {
		// Between the load and the first vCPU: a load that failed leaves the
		// snapshot as good as it was, and nothing runs on a claim whose
		// generation is still the snapshot's (ADR 0221 item 13).
		if err := p.claims.renew(); err != nil {
			return stopped(fail(ErrFailed, "%v", err))
		}
		if err := s.awaitVMM(ctx, id, p.resume); err != nil {
			return stopped(fail(ErrFailed, "%v%s", err, s.vmmOutput(ctx, id)))
		}
	}
	if p.guest != nil {
		if err := s.awaitGuest(ctx, p.guestWhile, func(ctx context.Context) error { return p.guest(ctx, image) }); err != nil {
			return stopped(fail(ErrFailed, "%v", err))
		}
	}
	return bootResult{begun: up, kernelDigest: kernelDigest(process)}
}

// vmmOutputTail bounds how much of the VMM's log a failed boot's reason
// carries: the last lines, where a VMM that ends says why.
const vmmOutputTail = 1024

// vmmOutput is the end of what the Machine's VMM wrote, which the reason of a
// boot whose VM did not reach Running carries: a VMM that ends writes why to its
// standard error, which the Driver's console log holds with the guest's
// console. It is empty when the log cannot be read or holds nothing, and the
// reason is then the step's alone.
func (s *service) vmmOutput(ctx context.Context, id MachineID) string {
	log, err := s.driver.ConsoleLog(ctx, id)
	if err != nil {
		return ""
	}
	defer log.Close()
	end, err := lastBytes(log, vmmOutputTail)
	if err != nil {
		return ""
	}
	if text := strings.TrimSpace(strings.ToValidUTF8(string(end), "?")); text != "" {
		return "; the VMM's log ends with:\n" + text
	}
	return ""
}

// lastBytes reads r to its end and returns at most its last n bytes, from the
// start of a line when it cut the text.
func lastBytes(r io.Reader, n int) ([]byte, error) {
	buf := make([]byte, 0, 2*n)
	chunk := make([]byte, 32<<10)
	cut := false
	for {
		k, err := r.Read(chunk)
		buf = append(buf, chunk[:k]...)
		if len(buf) > n {
			buf, cut = append(buf[:0], buf[len(buf)-n:]...), true
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	if i := bytes.IndexByte(buf, '\n'); cut && i >= 0 {
		buf = buf[i+1:]
	}
	return buf, nil
}

// asFailure is err as the failure a bring-up reports.
func asFailure(err error) *Error {
	var e *Error
	if !errors.As(err, &e) {
		e = fail(ErrFailed, "%v", err)
	}
	return e
}

// kernelDigest is the digest of the kernel file a description names, empty
// when it names none or does not pin it.
func kernelDigest(p ProcessDescription) string {
	for _, f := range p.BootFiles {
		if f.In == InKernel {
			return f.SHA256
		}
	}
	return ""
}

// unwind ends what a bring-up made, as far as up says it got, and returns the
// failure with what could not be undone. A caller whose own step after a
// successful bring-up fails uses it too.
func (s *service) unwind(ctx context.Context, id MachineID, up begun, failure *Error) bootResult {
	res := bootResult{failure: failure, begun: up}
	if !up.network {
		return res
	}
	ctx, cancel := s.compensating(ctx)
	defer cancel()
	if up.start {
		if err := s.supervisor.Terminate(ctx, id); err != nil {
			res.begun.vmm, res.endErr = true, err
			return res
		}
	}
	s.dropSharedMemory(id)
	res.withdrawErr = s.network.Withdraw(ctx, id)
	return res
}

// awaitGuest runs the guest step for at most the node's boot timeout. The bound
// is the lifecycle's own: it holds when the caller's context never ends and
// when the Guest adapter ignores the context it is given, and a caller that
// gives up does not cancel the step, since an accepted call completes or fails
// into its defined state.
func (s *service) awaitGuest(ctx context.Context, while string, step func(context.Context) error) error {
	guestCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- step(guestCtx) }()
	timer := time.NewTimer(s.bootTimeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return fmt.Errorf("the guest did not finish %s within %s", while, s.bootTimeout)
	}
}

// awaitVMM runs a Driver step that waits for the started VMM's VM to run, for
// at most the node's boot timeout, and gives up when the Machine's supervisor
// is no longer listed, which is the VMM having ended (ADR 0003). The Driver
// waits on a socket the VMM binds, which a VMM that has ended never does, so the
// step's own end would come only with the call's bound. Like awaitGuest it holds
// when the Driver ignores the context it is given.
func (s *service) awaitVMM(ctx context.Context, id MachineID, step func(context.Context) error) error {
	stepCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- step(stepCtx) }()
	timer := time.NewTimer(s.bootTimeout)
	defer timer.Stop()
	tick := time.NewTicker(s.vmmEndPoll)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			return err
		case <-timer.C:
			return fmt.Errorf("the VMM did not reach Running within %s", s.bootTimeout)
		case <-tick.C:
			// A listing that fails observes nothing; the next one tries again.
			if live, err := s.supervisor.Live(ctx); err == nil && !slices.Contains(live, id) {
				return errors.New("the VMM ended before its VM reached Running")
			}
		}
	}
}
