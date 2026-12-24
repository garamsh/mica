package supervision

import (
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

// createVMMCgroup makes the cgroup the Machine's VMM starts in and returns its
// path. A cgroup left by an earlier VMM of the Machine is removed first; it
// cannot hold processes, since no supervisor of the Machine exists.
func (a *Adapter) createVMMCgroup(id machine.MachineID) (string, error) {
	parent := a.cfg.VMMCgroup
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", fmt.Errorf("create the VMM cgroup parent: %w", err)
	}
	if err := os.WriteFile(filepath.Join(parent, "cgroup.subtree_control"), []byte(vmmControllers), 0o644); err != nil {
		return "", fmt.Errorf("enable %q in %s: %w", vmmControllers, parent, err)
	}
	path := filepath.Join(parent, string(id))
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("remove the VMM cgroup an earlier VMM left: %w", err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		return "", fmt.Errorf("create the VMM cgroup: %w", err)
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

// cgroupPlacement is where a Machine's supervisor and VMM run: the
// supervisor's cgroup ("" for micad's own) and the VMM's.
type cgroupPlacement struct {
	supervisor, vmm string
}

// placeCgroups makes the cgroups the Machine's supervisor and VMM start in.
// A Machine created with no cgroup gets the node's: the supervisors' cgroup
// and a VMM cgroup of its own under the VMMs' parent. One created with a
// cgroup gets that cgroup, made below its parent, which must exist, with a
// supervisor and a VMM cgroup in it; its host path is recorded in the state
// directory, where removeVMMCgroup finds it.
func (a *Adapter) placeCgroups(id machine.MachineID, stateDir, cgroup string) (cgroupPlacement, error) {
	if cgroup == "" {
		vmm, err := a.createVMMCgroup(id)
		if err != nil {
			return cgroupPlacement{}, err
		}
		if err := recordVMMCgroup(stateDir, vmm); err != nil {
			return cgroupPlacement{}, err
		}
		return cgroupPlacement{supervisor: a.cfg.Cgroup, vmm: vmm}, nil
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
	p := cgroupPlacement{supervisor: filepath.Join(dir, machineSupervisorCgroup), vmm: filepath.Join(dir, machineVMMCgroup)}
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

// removeVMMCgroup removes the Machine's VMM cgroup once its processes have
// gone: for a Machine with a cgroup of its own, the VMM's, the supervisor's
// and that cgroup, and then its record. The kernel releases a cgroup of exited
// processes a moment after the last exit, so a busy cgroup is retried briefly.
// A cgroup that stays keeps its record and is the error: the next start of the
// Machine removes it, and RemoveState refuses to remove the state directory,
// and the record in it, while it stays.
func (a *Adapter) removeVMMCgroup(id machine.MachineID) error {
	stateDir, err := a.machineDir(id)
	if err != nil {
		return nil
	}
	record := statedir.Cgroup(stateDir)
	dir, err := os.ReadFile(record)
	if err != nil {
		return removeCgroup(filepath.Join(a.cfg.VMMCgroup, string(id)))
	}
	own := string(dir)
	if !filepath.IsAbs(own) || !strings.HasPrefix(own, a.cfg.CgroupRoot+"/") {
		return nil
	}
	var errs []error
	for _, c := range []string{filepath.Join(own, machineVMMCgroup), filepath.Join(own, machineSupervisorCgroup), own} {
		if err := removeCgroup(c); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	_ = os.Remove(record)
	return nil
}

// removeCgroup removes an empty cgroup, retrying while the kernel still holds
// it busy, and succeeds when it is gone.
func removeCgroup(path string) error {
	var err error
	for range 20 {
		err = os.Remove(path)
		if err == nil || errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if !errors.Is(err, syscall.EBUSY) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("remove the cgroup %s: %w", path, err)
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
