package supervision

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/statedir"
)

// vmmControllers are the controllers a VMM's cgroup limits it with (ADR 0015).
const vmmControllers = "+cpu +memory +pids"

// pageServerCgroups is the parent of the page servers' cgroups, one per lazily
// restored Machine. It is outside every Pod's cgroup: a vCPU thread whose own
// access to guest memory faults in the kernel while a signal is pending spins
// there, where task-based CFS throttling does not stop it, and uses up any
// cpu.max it shares with the page server that would answer it (ADR 0226).
func (a *Adapter) pageServerCgroups() string { return a.cfg.VMMCgroup + "-pages" }

// pageServersWeight is the cpu.weight of all page servers together, where a
// cgroup has 100 unless it is given another. A weight only shares out CPU that
// is contended for: it slows restores on a busy node, and stops none.
const pageServersWeight = "10"

// endingCgroups is the parent of the cgroups the processes of a Machine that is
// being ended are moved to, which limit nothing (liftLimits).
func (a *Adapter) endingCgroups() string { return a.cfg.VMMCgroup + "-ending" }

// createCgroup makes the Machine's cgroup below parent, with the controllers
// that limit it, and returns its path. A cgroup left by an earlier VMM of the
// Machine is removed first; it cannot hold processes, since no supervisor of
// the Machine exists.
func createCgroup(parent string, id machine.MachineID) (string, error) {
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", fmt.Errorf("create the cgroup parent: %w", err)
	}
	if err := os.WriteFile(filepath.Join(parent, "cgroup.subtree_control"), []byte(vmmControllers), 0o644); err != nil {
		return "", fmt.Errorf("enable %q in %s: %w", vmmControllers, parent, err)
	}
	path := filepath.Join(parent, string(id))
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("remove the cgroup an earlier VMM left: %w", err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		return "", fmt.Errorf("create the cgroup %s: %w", path, err)
	}
	return path, nil
}

// recordVMMCgroup keeps the path of the VMM's cgroup in the Machine's state
// directory, where a snapshot reads the limits over the VMM (package
// snapshotroom).
func recordVMMCgroup(stateDir, vmm string) error {
	if err := os.WriteFile(statedir.VMMCgroup(stateDir), []byte(vmm), 0o600); err != nil {
		return fmt.Errorf("record the VMM's cgroup: %w", err)
	}
	return nil
}

// Names of the two cgroups micad makes below a Machine's own cgroup: the
// cgroup v2 rule that a cgroup with controllers enabled for its children holds
// no process of its own puts the VMM and its supervisor in children of it.
const (
	machineVMMCgroup        = "vmm"
	machineSupervisorCgroup = "supervisor"
)

// cgroupPlacement is where a Machine's supervisor, VMM and page server run: the
// supervisor's cgroup ("" for micad's own), the VMM's, and the page server's (""
// for a Machine with none).
type cgroupPlacement struct {
	supervisor, vmm, pageServer string
}

// placeCgroups makes the cgroups the Machine's supervisor and VMM start in.
// A Machine created with no cgroup gets the node's: the supervisors' cgroup
// and a VMM cgroup of its own under the VMMs' parent. One created with a
// cgroup gets that cgroup, made below its parent, which must exist, with a
// supervisor and a VMM cgroup in it; its host path is recorded in the state
// directory, where removeVMMCgroup finds it. A page server's is in neither.
func (a *Adapter) placeCgroups(id machine.MachineID, stateDir, cgroup string, pageServer bool) (cgroupPlacement, error) {
	var pages string
	if pageServer {
		var err error
		if pages, err = createCgroup(a.pageServerCgroups(), id); err != nil {
			return cgroupPlacement{}, err
		}
		if err := os.WriteFile(filepath.Join(a.pageServerCgroups(), "cpu.weight"), []byte(pageServersWeight), 0o644); err != nil {
			return cgroupPlacement{}, fmt.Errorf("weigh the page servers' CPU: %w", err)
		}
	}
	if cgroup == "" {
		vmm, err := createCgroup(a.cfg.VMMCgroup, id)
		if err != nil {
			return cgroupPlacement{}, err
		}
		if err := recordVMMCgroup(stateDir, vmm); err != nil {
			return cgroupPlacement{}, err
		}
		return cgroupPlacement{supervisor: a.cfg.Cgroup, vmm: vmm, pageServer: pages}, nil
	}
	rel, err := machine.CgroupPath(cgroup)
	if err != nil {
		return cgroupPlacement{}, err
	}
	dir := filepath.Join(a.cfg.CgroupRoot, rel)
	parent := filepath.Dir(dir)
	if info, err := os.Stat(parent); err != nil || !info.IsDir() {
		return cgroupPlacement{}, fmt.Errorf("the parent %s of the Machine's cgroup %q is not a cgroup on this host", parent, cgroup)
	}
	// Children an earlier VMM of the Machine left hold no process, since no
	// supervisor of the Machine exists.
	for _, child := range []string{machineVMMCgroup, machineSupervisorCgroup} {
		if err := os.Remove(filepath.Join(dir, child)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return cgroupPlacement{}, fmt.Errorf("remove the cgroup an earlier VMM left: %w", err)
		}
	}
	// The kubelet enables the controllers of a Pod's ancestors and not of the
	// Pod's cgroup, which holds no process; an OCI runtime enables them there
	// as it makes a container's cgroup, and micad does the same, or the
	// Machine's cgroup has none to enable for its children.
	if err := os.WriteFile(filepath.Join(parent, "cgroup.subtree_control"), []byte(vmmControllers), 0o644); err != nil {
		return cgroupPlacement{}, fmt.Errorf("enable %q in %s: %w", vmmControllers, parent, err)
	}
	if err := os.Mkdir(dir, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return cgroupPlacement{}, fmt.Errorf("create the Machine's cgroup %s: %w", dir, err)
	}
	if err := os.WriteFile(statedir.Cgroup(stateDir), []byte(dir), 0o600); err != nil {
		return cgroupPlacement{}, fmt.Errorf("record the Machine's cgroup: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cgroup.subtree_control"), []byte(vmmControllers), 0o644); err != nil {
		return cgroupPlacement{}, fmt.Errorf("enable %q in %s: %w", vmmControllers, dir, err)
	}
	p := cgroupPlacement{supervisor: filepath.Join(dir, machineSupervisorCgroup), vmm: filepath.Join(dir, machineVMMCgroup), pageServer: pages}
	if err := recordVMMCgroup(stateDir, p.vmm); err != nil {
		return cgroupPlacement{}, err
	}
	for _, c := range []string{p.supervisor, p.vmm} {
		if err := os.Mkdir(c, 0o755); err != nil {
			return cgroupPlacement{}, fmt.Errorf("create the cgroup %s: %w", c, err)
		}
	}
	return p, nil
}

// cgroupsOf returns the cgroups that hold the Machine's processes and no other
// Machine's, each before the one it is below: for a Machine with a cgroup of its
// own its supervisor's, its VMM's and that cgroup, for any other the VMM's, and
// the page server's and the one the Machine is ended in. Not all of them exist.
func (a *Adapter) cgroupsOf(id machine.MachineID) []string {
	stateDir, err := a.machineDir(id)
	if err != nil {
		return nil
	}
	shared := []string{filepath.Join(a.pageServerCgroups(), string(id)), filepath.Join(a.endingCgroups(), string(id))}
	raw, err := os.ReadFile(statedir.Cgroup(stateDir))
	if err != nil {
		return append(shared, filepath.Join(a.cfg.VMMCgroup, string(id)))
	}
	own := string(raw)
	if !filepath.IsAbs(own) || !strings.HasPrefix(own, a.cfg.CgroupRoot+"/") {
		return shared
	}
	return append([]string{filepath.Join(own, machineSupervisorCgroup), filepath.Join(own, machineVMMCgroup), own}, shared...)
}

// removeVMMCgroup removes the Machine's cgroups once its processes have gone,
// and then the record of a Machine's own. A caller that expects the processes to
// be gone calls it through untilNotBusy. A cgroup that stays keeps its record and
// is the error: the next start of the Machine removes it, and RemoveState refuses
// to remove the state directory, and the record in it, while it stays.
func (a *Adapter) removeVMMCgroup(id machine.MachineID) error {
	stateDir, err := a.machineDir(id)
	if err != nil {
		return nil
	}
	var errs []error
	for _, c := range a.cgroupsOf(id) {
		if err := os.Remove(c); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove the cgroup %s: %w", c, err))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	_ = os.Remove(statedir.Cgroup(stateDir))
	return nil
}

// liftLimits kills what is left of a Machine whose supervisor was killed or is
// gone and moves it to a cgroup that limits nothing. The kernel lets a cgroup
// overrun its cpu.max and has it pay that back period by period, and a throttled
// process does not get to its exit before; after a long overrun that takes
// minutes, while the VMM holds its memory and its disks (ADR 0226). The Pod's own
// cpu.max is the kubelet's and is not written.
//
// Each cgroup is killed before a process leaves it, so that no guest code runs
// without the limits: a vCPU with a kill pending does not enter the guest. The
// supervisor's end is no sign to wait for, since it is the init of the VMM's PID
// namespace and does not end before the VMM.
func (a *Adapter) liftLimits(id machine.MachineID) error {
	to := filepath.Join(a.endingCgroups(), string(id))
	var errs []error
	for _, from := range a.cgroupsOf(id) {
		if from == to || len(processesIn(from)) == 0 {
			continue
		}
		if err := os.MkdirAll(to, 0o755); err != nil {
			return fmt.Errorf("create the cgroup to end the Machine in: %w", err)
		}
		// The cgroup is made anew for the Machine's next start, which a kill of
		// it would otherwise reach (recreateCgroup).
		if err := os.WriteFile(filepath.Join(from, "cgroup.kill"), []byte("1"), 0o644); err != nil {
			errs = append(errs, fmt.Errorf("kill the processes in %s: %w", from, err))
			continue
		}
		for _, pid := range processesIn(from) {
			if err := os.WriteFile(filepath.Join(to, "cgroup.procs"), []byte(pid), 0o644); err != nil && !errors.Is(err, syscall.ESRCH) {
				errs = append(errs, fmt.Errorf("move process %s out of %s: %w", pid, from, err))
			}
		}
	}
	return errors.Join(errs...)
}

// processesIn returns the process ids in the cgroup, none for one that does not
// exist.
func processesIn(cgroup string) []string {
	raw, err := os.ReadFile(filepath.Join(cgroup, "cgroup.procs"))
	if err != nil {
		return nil
	}
	return strings.Fields(string(raw))
}

// waitCgroupsEmpty waits until no process is in any of the cgroups, for at most
// timeout or until ctx ends. It looks once whatever ctx says.
func waitCgroupsEmpty(ctx context.Context, cgroups []string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		var left []string
		for _, c := range cgroups {
			left = append(left, processesIn(c)...)
		}
		if len(left) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("processes %s remain after %v", strings.Join(left, ", "), timeout)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("processes %s remain: %w", strings.Join(left, ", "), ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// untilNotBusy repeats a removal of cgroups for a second while it says that one
// is busy: the kernel releases a cgroup a moment after its last process has
// exited. It waits, so the caller does not hold a.mu, which every start takes.
func untilNotBusy(remove func() error) error {
	err := remove()
	for range 20 {
		if !errors.Is(err, syscall.EBUSY) {
			break
		}
		time.Sleep(50 * time.Millisecond)
		err = remove()
	}
	return err
}

// recreateCgroup makes an empty cgroup again with the mode and owner it had.
// A cgroup that cgroup.kill was written to ends every process created into it
// afterwards, and only a new cgroup clears that. A cgroup that holds processes
// or child cgroups is not removed.
func recreateCgroup(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	if err := os.Mkdir(path, info.Mode().Perm()); err != nil {
		return fmt.Errorf("make %s again: %w", path, err)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		if err := os.Chown(path, int(st.Uid), int(st.Gid)); err != nil {
			return fmt.Errorf("give %s its owner back: %w", path, err)
		}
	}
	return nil
}
