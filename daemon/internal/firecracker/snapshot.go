package firecracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/garamsh/mvmd/daemon/internal/diskdevice"
	"github.com/garamsh/mvmd/daemon/internal/machine"
	"github.com/garamsh/mvmd/daemon/internal/vmmconfig"
)

const (
	// stateName and memoryName are the files Snapshot has the VMM write in the
	// run directory. They are the same on every Snapshot of a Machine, so the
	// files of a failed attempt are written over by the next.
	stateName  = "snapshot.state"
	memoryName = "snapshot.mem"
	// inStateName and inMemoryName are the names of the two files in
	// machine.InSnapshotDir, where a restored VMM sees them (ADR 0019).
	inStateName  = "state"
	inMemoryName = "memory"
	// netIface is the interface Boot names, and so the one a snapshot records.
	netIface = "eth0"
)

// Snapshot implements machine.Driver. The Machine is paused, as the lifecycle
// holds it: Firecracker refuses to snapshot a guest that is running. The files
// are written by the VMM, as its user, at paths in its root that are the run
// directory's, and returned at the host's path of that directory. The guest
// kernel's digest is the pinned one, which New checked and the supervisor
// checks again at every start.
func (d *Driver) Snapshot(ctx context.Context, id machine.MachineID) (machine.DriverSnapshot, error) {
	dir, err := d.cfg.Dirs.RunDir(id)
	if err != nil {
		return machine.DriverSnapshot{}, err
	}
	c := newClient(filepath.Join(dir, vmmconfig.APISocket))
	err = c.do(ctx, "PUT", "/snapshot/create", map[string]any{
		"snapshot_type": "Full",
		"snapshot_path": vmmconfig.InRun(stateName),
		"mem_file_path": vmmconfig.InRun(memoryName),
	}, nil)
	if err != nil {
		return machine.DriverSnapshot{}, err
	}
	return machine.DriverSnapshot{Files: []string{filepath.Join(dir, stateName), filepath.Join(dir, memoryName)}}, nil
}

// The page server's share of a lazy restore's process overhead: the threads of
// its Go runtime, which a blocked read of the userfaultfd or a chunk adds to,
// and its memory beside the page cache of the chunks it reads, which the
// kernel reclaims under the cgroup's limit (ADR 0177).
const (
	pageServerTasks  = 16
	pageServerMemory = 64 << 20
)

// DescribeRestore implements machine.Driver. The files are the two Snapshot
// returned, wherever the Snapshot Store holds them now, and are told apart by
// name; on a node with userfaultfd the store writes the memory file's
// StateIndex at its path with machine.StateIndexSuffix appended in place of the
// file (Info), and the index is read from there. The VMM sees the state file,
// and the memory file when it is
// given whole, read-only at their fixed paths beside the Machine's own devices
// at theirs; it is given no kernel or initrd, since a restored guest is already
// running one. An indexed memory file is served by a page server the
// supervisor starts with its chunks, and the VMM is given the userfaultfd
// device to make the descriptor it registers its memory with. Each recorded
// disk is a run file under its drive's name, where the snapshot recorded it
// (ADR 0042), and is not bound.
func (d *Driver) DescribeRestore(_ context.Context, _ machine.MachineID, spec machine.BootSpec, files []string) (machine.ProcessDescription, error) {
	lazy := d.cfg.Userfaultfd != ""
	var state, memory string
	for _, f := range files {
		switch {
		case !filepath.IsAbs(f):
			return machine.ProcessDescription{}, fmt.Errorf("the snapshot file %q is not an absolute path", f)
		case filepath.Base(f) == stateName && state == "":
			state = f
		case filepath.Base(f) == memoryName && memory == "":
			memory = f
		default:
			return machine.ProcessDescription{}, fmt.Errorf("the snapshot file %q is not the one state file %s and one memory file %s a restore is given", f, stateName, memoryName)
		}
	}
	if state == "" || memory == "" {
		return machine.ProcessDescription{}, fmt.Errorf("a restore is given a state file %s and a memory file %s, and %d files were given", stateName, memoryName, len(files))
	}
	boot := []machine.File{{Host: state, In: inSnapshot(inStateName), ReadOnly: true}}
	if !lazy {
		boot = append(boot, machine.File{Host: memory, In: inSnapshot(inMemoryName), ReadOnly: true})
	}
	p, err := d.process(spec, append(boot, machine.DeviceFiles(spec.Devices)...))
	if err != nil {
		return machine.ProcessDescription{}, err
	}
	p.RunFiles = append(p.RunFiles, diskdevice.RunFiles(spec.RecordedDisks)...)
	if lazy {
		index := memory + machine.StateIndexSuffix
		chunks, err := indexedChunks(index)
		if err != nil {
			return machine.ProcessDescription{}, err
		}
		p.PageServer = &machine.PageServer{Index: index, Chunks: chunks}
		p.DeviceNodes = append(p.DeviceNodes, d.cfg.Userfaultfd)
		p.Overhead.Tasks += pageServerTasks
		p.Overhead.MemoryBytes += pageServerMemory
	}
	return p, nil
}

// indexedChunks reads the StateIndex the store wrote at path and returns the
// host paths of its chunks.
func indexedChunks(path string) ([]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read the memory file's chunk index: %w", err)
	}
	var idx machine.StateIndex
	if err := json.Unmarshal(raw, &idx); err != nil {
		return nil, fmt.Errorf("read the memory file's chunk index %s: %w", path, err)
	}
	chunks := make([]string, 0, len(idx.Chunks))
	for _, c := range idx.Chunks {
		if filepath.Base(c.Path) != c.SHA256 {
			return nil, fmt.Errorf("the chunk %s of %s is not a file named by its digest", c.Path, path)
		}
		chunks = append(chunks, c.Path)
	}
	return chunks, nil
}

// Restore implements machine.Driver. It loads the snapshot DescribeRestore
// described into the started VMM and resumes the guest. A memory file given
// whole is mapped from its path; on a node with userfaultfd the VMM is pointed
// at the page server's socket, once the page server has made it, and hands the
// page server its userfaultfd. The snapshot's network interface is attached to
// the tap the Machine was given, and the guest keeps the MAC the snapshot
// recorded. Firecracker takes a load on a fresh process only, so after a
// failed one the lifecycle ends the VMM and a repeat is made on a new process.
func (d *Driver) Restore(ctx context.Context, id machine.MachineID, spec machine.BootSpec) error {
	c, err := d.started(ctx, id)
	if err != nil {
		return err
	}
	backend := map[string]any{"backend_type": "File", "backend_path": inSnapshot(inMemoryName)}
	if d.cfg.Userfaultfd != "" {
		sock, err := vmmconfig.RunPath(d.cfg.Dirs, id, machine.PageServerSocket)
		if err != nil {
			return err
		}
		if err := awaitFile(ctx, sock); err != nil {
			return fmt.Errorf("wait for the page server: %w", err)
		}
		backend = map[string]any{"backend_type": "Uffd", "backend_path": vmmconfig.InRun(machine.PageServerSocket)}
	}
	load := map[string]any{
		"snapshot_path": inSnapshot(inStateName),
		"mem_backend":   backend,
		"resume_vm":     true,
	}
	if tap := spec.Network.Tap; tap != "" {
		load["network_overrides"] = []map[string]any{{"iface_id": netIface, "host_dev_name": tap}}
	}
	return c.do(ctx, "PUT", "/snapshot/load", load, nil)
}

// awaitFile returns once path exists, or when ctx ends. The page server makes
// its socket appear only once it listens, and takes one connection, which is
// the VMM's, so the socket is waited on by its name and never connected to.
func awaitFile(ctx context.Context, path string) error {
	for wait := time.Millisecond; ; wait = min(2*wait, 50*time.Millisecond) {
		_, err := os.Lstat(path)
		if err == nil {
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s never appeared: %w", path, ctx.Err())
		case <-time.After(wait):
		}
	}
}
