package firecracker

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"golang.org/x/sys/unix"

	"github.com/garamsh/mica/daemon/internal/diskdevice"
	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/pageserver"
	"github.com/garamsh/mica/daemon/internal/snapshotroom"
	"github.com/garamsh/mica/daemon/internal/statedir"
	"github.com/garamsh/mica/daemon/internal/vmmboot"
	"github.com/garamsh/mica/daemon/internal/vmmconfig"
)

const (
	// stateName and memoryName are the files Snapshot has the VMM write in the
	// run directory. They are the same on every Snapshot of a Machine, so the
	// files of a failed attempt are written over by the next.
	stateName  = "snapshot.state"
	memoryName = "snapshot.mem"
	// pagesName is the page list a snapshot carries, beside the other two
	// when the Machine has one (ADR 0181).
	pagesName = "snapshot.pages"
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
// checks again at every start. A Machine restored lazily with a page list, or
// with a new identity and its guest's first touches recorded, has the list
// carried as a third file (carryPages).
func (d *Driver) Snapshot(ctx context.Context, id machine.MachineID) (machine.DriverSnapshot, error) {
	dir, err := d.cfg.Dirs.RunDir(id)
	if err != nil {
		return machine.DriverSnapshot{}, err
	}
	c := newClient(filepath.Join(dir, vmmconfig.APISocket))
	guest, stored, err := lazyGuest(ctx, c, dir)
	if err != nil {
		return machine.DriverSnapshot{}, err
	}
	if err := snapshotroom.Check(dir, guest, stored); err != nil {
		return machine.DriverSnapshot{}, err
	}
	err = c.do(ctx, "PUT", "/snapshot/create", map[string]any{
		"snapshot_type": "Full",
		"snapshot_path": vmmconfig.InRun(stateName),
		"mem_file_path": vmmconfig.InRun(memoryName),
	}, nil)
	if err != nil {
		return machine.DriverSnapshot{}, err
	}
	files := []string{filepath.Join(dir, stateName), filepath.Join(dir, memoryName)}
	pages, err := carryPages(dir)
	if err != nil {
		return machine.DriverSnapshot{}, err
	}
	if pages != "" {
		files = append(files, pages)
	}
	return machine.DriverSnapshot{Files: files}, nil
}

// lazyGuest is the guest memory's size of a VMM, of the run directory dir,
// that was restored lazily, and the bytes its snapshot stored, the guest's size
// where that was not recorded; both are 0 for any other VMM.
func lazyGuest(ctx context.Context, c *client, dir string) (guest, stored uint64, err error) {
	record, err := os.ReadFile(statedir.LazyRestore(statedir.Of(dir)))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return 0, 0, nil
	case err != nil:
		return 0, 0, fmt.Errorf("read whether the VMM was restored lazily: %w", err)
	}
	var cfg struct {
		MemSizeMiB uint64 `json:"mem_size_mib"`
	}
	if err := c.do(ctx, "GET", "/machine-config", nil, &cfg); err != nil {
		return 0, 0, fmt.Errorf("read the guest memory's size: %w", err)
	}
	guest = cfg.MemSizeMiB * vmmboot.MiB
	if stored, err = strconv.ParseUint(string(record), 10, 64); err != nil {
		stored = guest
	}
	return guest, stored, nil
}

// carryPages writes the page list a snapshot of the Machine whose run
// directory is dir carries, at pagesName there, and returns its path: the list
// its restore was given (machine.PrefetchPages), else, when its restore asked
// for a recording (machine.RecordPages), the one its page server recorded
// (machine.TouchedPages); "" when there is neither, or the list holds no page
// or is not one, since a list only orders reads ahead and a snapshot is never
// refused for it. The run directory is the VMM's user's, so the list is opened
// without following a link and written anew from the offsets it was read as.
func carryPages(dir string) (string, error) {
	out := filepath.Join(dir, pagesName)
	if err := os.Remove(out); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("clear the page list of an earlier snapshot: %w", err)
	}
	src := filepath.Join(dir, machine.PrefetchPages)
	if _, err := os.Lstat(src); errors.Is(err, os.ErrNotExist) {
		if _, err := os.Lstat(filepath.Join(dir, machine.RecordPages)); err != nil {
			return "", nil
		}
		src = filepath.Join(dir, machine.TouchedPages)
	}
	mem, err := os.Lstat(filepath.Join(dir, memoryName))
	if err != nil {
		return "", fmt.Errorf("read the memory file's size: %w", err)
	}
	in, err := pageserver.OpenRegular(src, unix.O_RDONLY, 0)
	if err != nil {
		return "", nil
	}
	pages, err := pageserver.ReadPages(in, mem.Size())
	in.Close()
	if err != nil || len(pages) == 0 {
		return "", nil
	}
	f, err := pageserver.OpenRegular(out, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("write the snapshot's page list: %w", err)
	}
	if err := errors.Join(pageserver.WritePages(f, pages), f.Close()); err != nil {
		return "", fmt.Errorf("write the snapshot's page list: %w", errors.Join(err, os.Remove(out)))
	}
	return out, nil
}

// pageServerLimits are what the page server of a lazy restore may use in its
// own cgroup (ADR 0226): the threads of its Go runtime, which a blocked read of
// the userfaultfd or a chunk adds to; its memory with the page cache of the
// chunks it reads, which the kernel reclaims under the limit, and the guest's
// page tables, 8 bytes per 4 KiB page, which the kernel charges to the process
// that resolves a page ahead of its fault; and one CPU, since one goroutine
// answers the faults. The Pod's limits do not hold it, so these do.
func pageServerLimits(guest machine.Resources) machine.ProcessOverhead {
	return machine.ProcessOverhead{Tasks: 16, MemoryBytes: 64<<20 + guest.MemoryBytes/512, CPUs: 1}
}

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
// (ADR 0042), and is not bound. A snapshot's page list, a third file, is
// linked into the run directory for the page server to resolve its pages
// ahead of the guest; without one, a restore with a new identity links the
// index there as machine.RecordPages, which has the page server record the
// guest's first touches for the Machine's next snapshot to carry (ADR 0181).
// A restore that is not lazy reads no list.
func (d *Driver) DescribeRestore(_ context.Context, id machine.MachineID, spec machine.BootSpec, files []string) (machine.ProcessDescription, error) {
	lazy := d.cfg.Userfaultfd != ""
	var state, memory, pages string
	for _, f := range files {
		switch {
		case !filepath.IsAbs(f):
			return machine.ProcessDescription{}, fmt.Errorf("the snapshot file %q is not an absolute path", f)
		case filepath.Base(f) == stateName && state == "":
			state = f
		case filepath.Base(f) == memoryName && memory == "":
			memory = f
		case filepath.Base(f) == pagesName && pages == "":
			pages = f
		default:
			return machine.ProcessDescription{}, fmt.Errorf("the snapshot file %q is not the one state file %s, one memory file %s or one page list %s a restore is given", f, stateName, memoryName, pagesName)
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
		chunks, stored, err := indexedChunks(index)
		if err != nil {
			return machine.ProcessDescription{}, err
		}
		d.describedStored(id, stored)
		p.PageServer = &machine.PageServer{Index: index, Chunks: chunks, Limits: pageServerLimits(spec.Ceiling.OrElse(spec.Resources))}
		switch {
		case pages != "":
			p.RunFiles = append(p.RunFiles, machine.RunFile{Name: machine.PrefetchPages, Path: pages})
		case spec.NewIdentity:
			p.RunFiles = append(p.RunFiles, machine.RunFile{Name: machine.RecordPages, Path: index})
		}
		p.DeviceNodes = append(p.DeviceNodes, d.cfg.Userfaultfd)
	}
	return p, nil
}

// indexedChunks reads the StateIndex the store wrote at path and returns the
// host paths of its chunks and the bytes they hold.
func indexedChunks(path string) ([]string, uint64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, fmt.Errorf("read the memory file's chunk index: %w", err)
	}
	var idx machine.StateIndex
	if err := json.Unmarshal(raw, &idx); err != nil {
		return nil, 0, fmt.Errorf("read the memory file's chunk index %s: %w", path, err)
	}
	chunks := make([]string, 0, len(idx.Chunks))
	var stored uint64
	for _, c := range idx.Chunks {
		if filepath.Base(c.Path) != c.SHA256 {
			return nil, 0, fmt.Errorf("the chunk %s of %s is not a file named by its digest", c.Path, path)
		}
		chunks = append(chunks, c.Path)
		stored += uint64(max(c.SizeBytes, 0))
	}
	return chunks, stored, nil
}

func (d *Driver) describedStored(id machine.MachineID, stored uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stored == nil {
		d.stored = map[machine.MachineID]uint64{}
	}
	d.stored[id] = stored
}

// recordLazyRestore marks the Machine of the state directory state as restored
// lazily, with what its snapshot stores where its description was made here.
func (d *Driver) recordLazyRestore(state string, id machine.MachineID) error {
	d.mu.Lock()
	stored, described := d.stored[id]
	delete(d.stored, id)
	d.mu.Unlock()
	var content []byte
	if described {
		content = strconv.AppendUint(nil, stored, 10)
	}
	if err := os.WriteFile(statedir.LazyRestore(state), content, 0o600); err != nil {
		return fmt.Errorf("record the lazy restore: %w", err)
	}
	return nil
}

// Restore implements machine.Driver. It loads the snapshot DescribeRestore
// described into the started VMM and leaves the VM paused. A memory file given
// whole is mapped from its path; on a node with userfaultfd the VMM is pointed
// at the page server's socket, once the page server has made it, and hands the
// page server its userfaultfd. The snapshot's network interface is attached to
// the tap the Machine was given, and the guest keeps the MAC the snapshot
// recorded. Firecracker takes a load on a fresh process only, so after a
// failed one the lifecycle ends the VMM and a repeat is made on a new process.
func (d *Driver) Restore(ctx context.Context, id machine.MachineID, spec machine.BootSpec) error {
	c, err := d.started(ctx, id, cmp.Or(spec.VMMVersion, Version))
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
		if err := d.recordLazyRestore(statedir.Of(filepath.Dir(sock)), id); err != nil {
			return err
		}
	}
	load := map[string]any{
		"snapshot_path": inSnapshot(inStateName),
		"mem_backend":   backend,
		"resume_vm":     false,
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
