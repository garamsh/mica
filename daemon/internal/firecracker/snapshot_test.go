package firecracker_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/diskdevice"
	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/pageserver"
	"github.com/garamsh/mica/daemon/internal/statedir"
)

// snapshotFiles are the two files Snapshot returns, as the Snapshot Store hands
// them back: somewhere else, under the same names.
func snapshotFiles() []string {
	return []string{"/store/s1/state/snapshot.state", "/store/s1/state/snapshot.mem"}
}

// restoreSpec is a restored Machine's boot description: its image, its own root
// disk at a new path, and the tap it was given.
func (n *node) restoreSpec(tap string) machine.BootSpec {
	spec := n.spec()
	spec.Devices[1].Path = "/disks/restored-root.img"
	spec.Network.Tap = tap
	return spec
}

func TestSnapshot_WritesTheSnapshotThroughTheAPIIntoTheRunDirectory(t *testing.T) {
	n := newNode(t)
	f := &fakeAPI{}
	n.booted(f)
	before := len(f.seen())

	taken, err := n.driver.Snapshot(context.Background(), "m1")
	require.NoError(t, err)

	seen := f.seen()[before:]
	require.Len(t, seen, 1, "one request, and no other call the lifecycle did not ask for")
	assert.Equal(t, "PUT", seen[0].Method)
	assert.Equal(t, "/snapshot/create", seen[0].Path)
	assert.JSONEq(t, `{"snapshot_type":"Full","snapshot_path":"/run/snapshot.state","mem_file_path":"/run/snapshot.mem"}`, seen[0].Body,
		"the VMM is given paths in its root, and no host path")
	assert.Equal(t, []string{filepath.Join(n.run, "snapshot.state"), filepath.Join(n.run, "snapshot.mem")}, taken.Files,
		"the files are the run directory's, at its host path")
}

func TestSnapshot_NamesItsFilesTheSameOnEverySnapshotOfAMachine(t *testing.T) {
	n := newNode(t)
	f := &fakeAPI{}
	n.booted(f)

	first, err := n.driver.Snapshot(context.Background(), "m1")
	require.NoError(t, err)
	second, err := n.driver.Snapshot(context.Background(), "m1")
	require.NoError(t, err)

	assert.Equal(t, first.Files, second.Files, "two snapshots of one Machine overwrite one pair of files")
	require.Len(t, first.Files, 2)
	assert.NotEqual(t, first.Files[0], first.Files[1], "control: the two files are distinct, so equal slices are not one name twice")
	seen := f.seen()
	assert.Equal(t, seen[len(seen)-2].Body, seen[len(seen)-1].Body, "the VMM is asked for the same paths both times")
}

func TestSnapshot_ReturnsTheVMMsRefusalAndNoFiles(t *testing.T) {
	n := newNode(t)
	f := &fakeAPI{}
	n.booted(f)

	taken, err := n.driver.Snapshot(context.Background(), "m1")
	require.NoError(t, err, "control: the same call succeeds when the VMM accepts it")
	assert.NotEmpty(t, taken.Files)

	f.mu.Lock()
	f.answer = func(r request) (int, string) {
		if r.Path == "/snapshot/create" {
			return http.StatusBadRequest, `{"fault_message":"Cannot create a snapshot of a running microVM"}`
		}
		return http.StatusNoContent, ""
	}
	f.mu.Unlock()
	taken, err = n.driver.Snapshot(context.Background(), "m1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Cannot create a snapshot of a running microVM")
	assert.Empty(t, taken.Files, "a refused snapshot names no file")
}

func TestDescribeRestore_MountsTheSnapshotAndTheMachinesOwnFilesAtFixedPaths(t *testing.T) {
	n := newNode(t)
	spec := n.restoreSpec("tap-m2")
	p, err := n.driver.DescribeRestore(context.Background(), "m2", spec, snapshotFiles())
	require.NoError(t, err)

	assert.Equal(t, []machine.File{
		{Host: "/store/s1/state/snapshot.state", In: "/snapshot/state", ReadOnly: true},
		{Host: "/store/s1/state/snapshot.mem", In: "/snapshot/memory", ReadOnly: true},
		{Host: "/images/erofs", In: machine.InDisk(0), ReadOnly: true},
		{Host: "/disks/restored-root.img", In: machine.InDisk(1)},
	}, p.BootFiles, "the Machine's own files are bound where the snapshot recorded them (ADR 0019); no kernel and no initrd")

	booted, err := n.driver.Describe(context.Background(), "m2", spec)
	require.NoError(t, err)
	assert.Equal(t, booted.Executable, p.Executable)
	assert.Equal(t, booted.ExecutableSHA256, p.ExecutableSHA256, "the VMM binary is the pinned one, as it is for a boot")
	assert.Equal(t, booted.Args, p.Args)
	assert.Equal(t, booted.DeviceNodes, p.DeviceNodes, "a Machine with a tap needs /dev/net/tun")
	assert.Equal(t, booted.Overhead, p.Overhead)
	assert.Contains(t, p.DeviceNodes, "/dev/net/tun")
}

func TestDescribeRestore_ListsEachRecordedDiskAsARunFileAndBindsNone(t *testing.T) {
	n := newNode(t)
	own, err := n.driver.DescribeRestore(context.Background(), "m2", n.restoreSpec("tap-m2"), snapshotFiles())
	require.NoError(t, err)
	assert.Empty(t, own.RunFiles, "control: a restore of a Machine with no recorded disk lists none")

	spec := n.restoreSpec("tap-m2")
	spec.RecordedDisks = append(spec.RecordedDisks,
		machine.BlockDevice{Disk: "data", Path: "/disks/data.img"},
		machine.BlockDevice{Disk: "data2", Path: "/disks/data2.img", ReadOnly: true})
	p, err := n.driver.DescribeRestore(context.Background(), "m2", spec, snapshotFiles())
	require.NoError(t, err)

	assert.Equal(t, []machine.RunFile{
		{Name: dataDrive, Path: "/disks/data.img"},
		{Name: diskdevice.Name(0, "data2"), Path: "/disks/data2.img"},
	}, p.RunFiles, "each recorded disk is linked in the run directory under its drive's name, at its host path")
	assert.NotEqual(t, p.RunFiles[0].Name, p.RunFiles[1].Name)
	assert.Equal(t, own.BootFiles, p.BootFiles, "the image and the root disk stay bound at /disk/0 and /disk/1, and a recorded disk is not bound at /disk/2")
}

func TestDescribeRestore_RefusesWhatIsNotTheSnapshotsOwnPairOfFiles(t *testing.T) {
	n := newNode(t)
	_, err := n.driver.DescribeRestore(context.Background(), "m2", n.restoreSpec("tap-m2"), snapshotFiles())
	require.NoError(t, err, "control: the pair a Snapshot returns is accepted")

	tests := []struct {
		name  string
		files []string
	}{
		{"no file", nil},
		{"the state file alone", snapshotFiles()[:1]},
		{"the memory file alone", snapshotFiles()[1:]},
		{"two state files", []string{"/a/snapshot.state", "/b/snapshot.state"}},
		{"a third file", append(snapshotFiles(), "/store/s1/state/other")},
		{"files under other names", []string{"/store/state", "/store/mem"}},
		{"a relative path", []string{"snapshot.state", "/store/snapshot.mem"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := n.driver.DescribeRestore(context.Background(), "m2", n.restoreSpec("tap-m2"), tt.files)
			require.Error(t, err)
		})
	}
}

func TestDescribeRestore_RefusesABootDescriptionDescribeRefuses(t *testing.T) {
	n := newNode(t)
	spec := n.restoreSpec("tap-m2")
	_, err := n.driver.DescribeRestore(context.Background(), "m2", spec, snapshotFiles())
	require.NoError(t, err, "control: the description is otherwise accepted")

	spec.Network.Tap = "a-tap-name-over-fifteen"
	_, err = n.driver.DescribeRestore(context.Background(), "m2", spec, snapshotFiles())
	assert.Error(t, err)
}

func TestRestore_LoadsTheSnapshotOntoTheNewMachinesTapAndLeavesItPaused(t *testing.T) {
	n := newNode(t)
	f := &fakeAPI{}
	f.listen(t, n.apiSocket())
	ctx := context.Background()
	require.NoError(t, n.driver.Restore(ctx, "m2", n.restoreSpec("tap-m2")), "no description precedes the call: Restore is given the boot description")

	seen := f.seen()
	require.Len(t, seen, 2)
	assert.Equal(t, "GET", seen[0].Method)
	assert.Equal(t, "/version", seen[0].Path)
	assert.Equal(t, "PUT", seen[1].Method)
	assert.Equal(t, "/snapshot/load", seen[1].Path)
	// The interface is the one Boot named, now on the new Machine's tap; the
	// MAC is left to the snapshot, which records it, and no interface is
	// configured beside the load, which Firecracker refuses after one.
	assert.JSONEq(t, `{
		"snapshot_path": "/snapshot/state",
		"mem_backend": {"backend_type": "File", "backend_path": "/snapshot/memory"},
		"resume_vm": false,
		"network_overrides": [{"iface_id": "eth0", "host_dev_name": "tap-m2"}]
	}`, seen[1].Body)
}

func TestRestore_NamesTheTapOfTheBootDescriptionItIsGiven(t *testing.T) {
	n := newNode(t)
	f := &fakeAPI{}
	f.listen(t, n.apiSocket())
	ctx := context.Background()

	require.NoError(t, n.driver.Restore(ctx, "m2", n.restoreSpec("tap-m2")))
	seen := f.seen()
	assert.Contains(t, seen[len(seen)-1].Body, `"host_dev_name":"tap-m2"`)

	require.NoError(t, n.driver.Restore(ctx, "m2", n.restoreSpec("tap-m3")))
	seen = f.seen()
	assert.Contains(t, seen[len(seen)-1].Body, `"host_dev_name":"tap-m3"`, "control: another description names another tap")
	assert.NotContains(t, seen[len(seen)-1].Body, "tap-m2")
}

func TestRestore_AMachineWithNoTapOverridesNothing(t *testing.T) {
	n := newNode(t)
	f := &fakeAPI{}
	f.listen(t, n.apiSocket())
	ctx := context.Background()
	require.NoError(t, n.driver.Restore(ctx, "m2", n.restoreSpec("")))
	seen := f.seen()
	assert.JSONEq(t, `{"snapshot_path":"/snapshot/state","mem_backend":{"backend_type":"File","backend_path":"/snapshot/memory"},"resume_vm":false}`, seen[len(seen)-1].Body)
}

func TestRestore_NamesOnlyPathsTheDescriptionMounts(t *testing.T) {
	n := newNode(t)
	f := &fakeAPI{}
	f.listen(t, n.apiSocket())
	ctx := context.Background()
	p, err := n.driver.DescribeRestore(ctx, "m2", n.restoreSpec("tap-m2"), snapshotFiles())
	require.NoError(t, err)
	require.NoError(t, n.driver.Restore(ctx, "m2", n.restoreSpec("tap-m2")))

	mounted := map[string]bool{}
	for _, bf := range p.BootFiles {
		mounted[bf.In] = true
	}
	for _, in := range []string{"/snapshot/state", "/snapshot/memory"} {
		assert.True(t, mounted[in], "%s is in the VMM's request and mounted", in)
	}
	body := f.seen()[1].Body
	assert.Contains(t, body, `"snapshot_path":"/snapshot/state"`)
	assert.Contains(t, body, `"backend_path":"/snapshot/memory"`)
	for _, bf := range p.BootFiles {
		assert.NotContains(t, body, bf.Host, "the request names no host path")
	}
}

func TestRestore_ReturnsTheVMMsRefusalOfTheLoad(t *testing.T) {
	n := newNode(t)
	f := &fakeAPI{answer: func(r request) (int, string) {
		if r.Path == "/snapshot/load" {
			return http.StatusBadRequest, `{"fault_message":"Error manipulating the backing file: No such file or directory"}`
		}
		if r.Path == "/version" {
			return http.StatusOK, `{"firecracker_version":"1.17.0"}`
		}
		return http.StatusNoContent, ""
	}}
	f.listen(t, n.apiSocket())

	err := n.driver.Restore(context.Background(), "m2", n.restoreSpec("tap-m2"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Error manipulating the backing file")
	require.Equal(t, "/snapshot/load", f.seen()[len(f.seen())-1].Path, "control: the load was sent, so the refusal is the VMM's")
}

func TestRestore_RefusesAVMMOfAnotherVersionAndLoadsNothing(t *testing.T) {
	n := newNode(t)
	f := &fakeAPI{answer: func(r request) (int, string) {
		if r.Path == "/version" {
			return http.StatusOK, `{"firecracker_version":"1.16.0"}`
		}
		return http.StatusNoContent, ""
	}}
	f.listen(t, n.apiSocket())
	ctx := context.Background()
	err := n.driver.Restore(ctx, "m2", n.restoreSpec("tap-m2"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "1.16.0")
	for _, r := range f.seen() {
		assert.NotEqual(t, "/snapshot/load", r.Path, "no snapshot is loaded into another release")
	}
}

func writeList(t *testing.T, path string, pages ...int64) {
	t.Helper()
	f, err := os.Create(path)
	require.NoError(t, err)
	require.NoError(t, pageserver.WritePages(f, pages))
	require.NoError(t, f.Close())
}

// A snapshot carries the page list its Machine's restore was given, else the
// one its page server recorded when asked to, rewritten from its offsets; a
// list that is not one, or one behind a link, is not carried, and neither is
// a recording no restore asked for (ADR 0181).
func TestSnapshot_CarriesTheMachinesPageList(t *testing.T) {
	n := newNode(t)
	f := &fakeAPI{}
	n.booted(f)
	require.NoError(t, os.WriteFile(filepath.Join(n.run, "snapshot.mem"), make([]byte, 4*pageserver.MinPage), 0o600))
	list := filepath.Join(n.run, "snapshot.pages")
	carried := func() []int64 {
		t.Helper()
		taken, err := n.driver.Snapshot(context.Background(), "m1")
		require.NoError(t, err)
		if len(taken.Files) == 2 {
			return nil
		}
		require.Equal(t, []string{filepath.Join(n.run, "snapshot.state"), filepath.Join(n.run, "snapshot.mem"), list}, taken.Files)
		in, err := os.Open(list)
		require.NoError(t, err)
		defer in.Close()
		pages, err := pageserver.ReadPages(in, 4*pageserver.MinPage)
		require.NoError(t, err)
		return pages
	}

	writeList(t, filepath.Join(n.run, machine.TouchedPages), pageserver.MinPage)
	assert.Nil(t, carried(), "a recording no restore asked for is not carried")
	assert.NoFileExists(t, list)

	require.NoError(t, os.WriteFile(filepath.Join(n.run, machine.RecordPages), nil, 0o444))
	assert.Equal(t, []int64{pageserver.MinPage}, carried(), "the recorded list, when the restore asked for it")

	writeList(t, filepath.Join(n.run, machine.PrefetchPages), 3*pageserver.MinPage, 0)
	assert.Equal(t, []int64{3 * pageserver.MinPage, 0}, carried(), "the list the restore was given comes first")

	writeList(t, filepath.Join(n.run, machine.PrefetchPages), 4*pageserver.MinPage)
	assert.Nil(t, carried(), "a list past the memory file is not carried")

	require.NoError(t, os.Remove(filepath.Join(n.run, machine.PrefetchPages)))
	other := filepath.Join(t.TempDir(), "elsewhere")
	writeList(t, other, 0)
	require.NoError(t, os.Remove(filepath.Join(n.run, machine.TouchedPages)))
	require.NoError(t, os.Symlink(other, filepath.Join(n.run, machine.TouchedPages)))
	assert.Nil(t, carried(), "a list behind a link is not read")
}

func TestSnapshot_ALimitWithNoRoomRefusesItAndSendsNothing(t *testing.T) {
	n := newNode(t)
	f := &fakeAPI{}
	n.booted(f)
	state := filepath.Dir(n.run)
	vmm := filepath.Join(state, "vmm-cgroup")
	require.NoError(t, os.Mkdir(vmm, 0o700))
	for name, content := range map[string]string{"memory.max": "402653184", "memory.current": "398458880", "memory.stat": "anon 0\nfile 0\n"} {
		require.NoError(t, os.WriteFile(filepath.Join(vmm, name), []byte(content), 0o600))
	}
	require.NoError(t, os.WriteFile(statedir.VMMCgroup(state), []byte(vmm), 0o600))
	before := len(f.seen())

	_, err := n.driver.Snapshot(context.Background(), "m1")

	assert.ErrorIs(t, err, machine.ErrPreconditionFailed)
	assert.Empty(t, since(f, before), "the VMM is asked for nothing")
}

// A guest restored lazily has memory its snapshot's write reads in, so a limit
// with room for the write alone is not enough; a boot forgets the restore.
func TestSnapshot_ALazilyRestoredGuestNeedsItsUnreadMemoryToo(t *testing.T) {
	n := lazyNode(t)
	f := &fakeAPI{answer: func(r request) (int, string) {
		switch {
		case r.Path == "/version":
			return http.StatusOK, `{"firecracker_version":"1.17.0"}`
		case r.Method == "GET" && r.Path == "/machine-config":
			return http.StatusOK, `{"mem_size_mib":512}`
		}
		return http.StatusNoContent, ""
	}}
	f.listen(t, n.apiSocket())
	require.NoError(t, os.WriteFile(filepath.Join(n.run, machine.PageServerSocket), nil, 0o600))
	state := filepath.Dir(n.run)
	vmm := filepath.Join(state, "vmm-cgroup")
	require.NoError(t, os.Mkdir(vmm, 0o700))
	for name, content := range map[string]string{"memory.max": "402653184", "memory.current": "104857600", "memory.stat": "anon 0\nfile 0\n"} {
		require.NoError(t, os.WriteFile(filepath.Join(vmm, name), []byte(content), 0o600))
	}
	require.NoError(t, os.WriteFile(statedir.VMMCgroup(state), []byte(vmm), 0o600))
	require.NoError(t, n.driver.Restore(context.Background(), "m1", n.restoreSpec("tap-m1")))

	_, err := n.driver.Snapshot(context.Background(), "m1")
	assert.ErrorContains(t, err, "guest memory the write may still read")

	require.NoError(t, n.driver.Boot(context.Background(), "m1", n.spec()))
	_, err = n.driver.Snapshot(context.Background(), "m1")
	assert.NoError(t, err, "control: a booted guest has nothing to read in")
}

// What the snapshot a Machine was restored from stores bounds what its next
// write reads in, so a large guest that holds little is not refused.
func TestSnapshot_ALazilyRestoredGuestIsBoundedByWhatItsSnapshotStores(t *testing.T) {
	n := lazyNode(t)
	f := &fakeAPI{answer: func(r request) (int, string) {
		switch {
		case r.Path == "/version":
			return http.StatusOK, `{"firecracker_version":"1.17.0"}`
		case r.Method == "GET" && r.Path == "/machine-config":
			return http.StatusOK, `{"mem_size_mib":4096}`
		}
		return http.StatusNoContent, ""
	}}
	f.listen(t, n.apiSocket())
	require.NoError(t, os.WriteFile(filepath.Join(n.run, machine.PageServerSocket), nil, 0o600))
	state := filepath.Dir(n.run)
	vmm := filepath.Join(state, "vmm-cgroup")
	require.NoError(t, os.Mkdir(vmm, 0o700))
	for name, content := range map[string]string{"memory.max": "402653184", "memory.current": "104857600", "memory.stat": "anon 0\nfile 0\n"} {
		require.NoError(t, os.WriteFile(filepath.Join(vmm, name), []byte(content), 0o600))
	}
	require.NoError(t, os.WriteFile(statedir.VMMCgroup(state), []byte(vmm), 0o600))
	files, _ := indexedFiles(t)
	_, err := n.driver.DescribeRestore(context.Background(), "m1", n.restoreSpec("tap-m1"), files)
	require.NoError(t, err)
	require.NoError(t, n.driver.Restore(context.Background(), "m1", n.restoreSpec("tap-m1")))

	_, err = n.driver.Snapshot(context.Background(), "m1")

	assert.NoError(t, err)
}
