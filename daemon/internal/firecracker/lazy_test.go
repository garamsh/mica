package firecracker_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/firecracker"
	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/snapshotstore"
)

// lazyNode is a node with a userfaultfd device; /dev/null stands in, as any
// character device does for New.
func lazyNode(t *testing.T) *node {
	t.Helper()
	n := newNode(t)
	n.cfg.Userfaultfd = "/dev/null"
	d, err := firecracker.New(n.cfg)
	require.NoError(t, err)
	n.driver = d
	return n
}

// indexedFiles writes a memory file's index as the store gives it, at the
// memory file's path with the index suffix, and returns the state file and the
// memory file, with the host paths of the chunks.
func indexedFiles(t *testing.T) ([]string, []string) {
	t.Helper()
	dir := t.TempDir()
	chunks := []string{filepath.Join("/store/blobs/sha256", strings.Repeat("a", 64)), filepath.Join("/store/blobs/sha256", strings.Repeat("b", 64))}
	raw, err := json.Marshal(machine.StateIndex{SizeBytes: 8 << 20, Chunks: []machine.StateChunk{
		{Offset: 0, SizeBytes: 4 << 20, SHA256: strings.Repeat("a", 64), Path: chunks[0]},
		{Offset: 4 << 20, SizeBytes: 4 << 20, SHA256: strings.Repeat("b", 64), Path: chunks[1]},
	}})
	require.NoError(t, err)
	memory := filepath.Join(dir, "snapshot.mem")
	require.NoError(t, os.WriteFile(memory+machine.StateIndexSuffix, raw, 0o444))
	return []string{"/store/s1/state/snapshot.state", memory}, chunks
}

func TestInfo_IndexesTheMemoryFileOnlyWithUserfaultfd(t *testing.T) {
	assert.Empty(t, newNode(t).driver.Info().IndexedState)
	assert.Equal(t, []string{"snapshot.mem"}, lazyNode(t).driver.Info().IndexedState)
}

func TestNew_RefusesAUserfaultfdThatIsNoDevice(t *testing.T) {
	n := newNode(t)
	n.cfg.Userfaultfd = n.cfg.Binary
	_, err := firecracker.New(n.cfg)
	assert.Error(t, err)
}

func TestDescribeRestore_ServesAnIndexedMemoryFileThroughThePageServer(t *testing.T) {
	n := lazyNode(t)
	files, chunks := indexedFiles(t)
	spec := n.restoreSpec("tap-m2")
	p, err := n.driver.DescribeRestore(context.Background(), "m2", spec, files)
	require.NoError(t, err)

	assert.Equal(t, []machine.File{
		{Host: "/store/s1/state/snapshot.state", In: "/snapshot/state", ReadOnly: true},
		{Host: "/images/erofs", In: machine.InDisk(0), ReadOnly: true},
		{Host: "/disks/restored-root.img", In: machine.InDisk(1)},
	}, p.BootFiles, "the VMM is given no memory file")
	assert.Equal(t, &machine.PageServer{Index: files[1] + machine.StateIndexSuffix, Chunks: chunks, Limits: machine.ProcessOverhead{Tasks: 16, MemoryBytes: 64<<20 + spec.Resources.MemoryBytes/512, CPUs: 1}}, p.PageServer)
	assert.Equal(t, []string{"/dev/kvm", "/dev/net/tun", "/dev/null"}, p.DeviceNodes, "the VMM makes its userfaultfd from the device")

	whole, err := newNode(t).driver.DescribeRestore(context.Background(), "m2", spec, snapshotFiles())
	require.NoError(t, err)
	assert.Nil(t, whole.PageServer)
	assert.Equal(t, whole.Overhead, p.Overhead, "the page server is not in the VMM's cgroup")
}

func TestDescribeRestore_RefusesAMemoryFileWithNoIndexOnANodeWithUserfaultfd(t *testing.T) {
	_, err := lazyNode(t).driver.DescribeRestore(context.Background(), "m2", newNode(t).restoreSpec("tap-m2"), snapshotFiles())
	assert.Error(t, err, "a node with userfaultfd restores from the index")
}

// A restore is given the files the Snapshot Store gives for the Driver's
// IndexedState: with userfaultfd the memory file's path, whose index the store
// wrote beside it, and without it the whole memory file (ADR 0177).
func TestDescribeRestore_TakesTheFilesTheSnapshotStoreGives(t *testing.T) {
	root := t.TempDir()
	store, err := snapshotstore.New(filepath.Join(root, "snapshots"))
	require.NoError(t, err)
	run := filepath.Join(root, "run")
	require.NoError(t, os.Mkdir(run, 0o700))
	put := machine.SnapshotFiles{State: []string{filepath.Join(run, "snapshot.state"), filepath.Join(run, "snapshot.mem")}, RootDisk: filepath.Join(root, "root.img")}
	for _, p := range append(slices.Clone(put.State), put.RootDisk) {
		require.NoError(t, os.WriteFile(p, []byte(filepath.Base(p)), 0o600))
	}
	require.NoError(t, store.Put(context.Background(), machine.Snapshot{ID: "s1", Machine: "m1", Request: "r1", CreatedAt: time.Unix(1700000000, 0)}, put))

	for _, n := range []*node{lazyNode(t), newNode(t)} {
		_, files, err := store.Get(context.Background(), "s1", n.driver.Info().IndexedState...)
		require.NoError(t, err)
		p, err := n.driver.DescribeRestore(context.Background(), "m2", n.restoreSpec("tap-m2"), files.State)
		require.NoError(t, err, "the restore takes the store's layout (indexed: %v)", n.driver.Info().IndexedState)
		if n.driver.Info().IndexedState == nil {
			assert.Nil(t, p.PageServer)
			assert.Contains(t, p.BootFiles, machine.File{Host: files.State[1], In: "/snapshot/memory", ReadOnly: true})
			continue
		}
		require.NotNil(t, p.PageServer)
		assert.FileExists(t, p.PageServer.Index)
		require.Len(t, p.PageServer.Chunks, 1)
		assert.Equal(t, []byte("snapshot.mem"), readFile(t, p.PageServer.Chunks[0]), "the page server serves the stored chunk")
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return b
}

func TestRestore_LoadsFromThePageServerOnceItsSocketIsThere(t *testing.T) {
	n := lazyNode(t)
	f := &fakeAPI{}
	f.listen(t, n.apiSocket())
	go func() {
		time.Sleep(20 * time.Millisecond)
		assert.NoError(t, os.WriteFile(filepath.Join(n.run, machine.PageServerSocket), nil, 0o600))
	}()
	require.NoError(t, n.driver.Restore(context.Background(), "m2", n.restoreSpec("tap-m2")))

	seen := f.seen()
	require.Len(t, seen, 2)
	assert.JSONEq(t, `{
		"snapshot_path": "/snapshot/state",
		"mem_backend": {"backend_type": "Uffd", "backend_path": "/run/memory.sock"},
		"resume_vm": false,
		"network_overrides": [{"iface_id": "eth0", "host_dev_name": "tap-m2"}]
	}`, seen[1].Body)
}

func TestRestore_LoadsNothingWhileThePageServerIsAbsent(t *testing.T) {
	n := lazyNode(t)
	f := &fakeAPI{}
	f.listen(t, n.apiSocket())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	assert.Error(t, n.driver.Restore(ctx, "m2", n.restoreSpec("tap-m2")))
	for _, r := range f.seen() {
		assert.NotEqual(t, "/snapshot/load", r.Path)
	}
}

// A snapshot's page list is linked into the run directory for the page server
// to fetch ahead; without one, only a restore with a new identity links the
// index as the request to record (ADR 0181). A restore that is not lazy links
// neither.
func TestDescribeRestore_LinksThePageListOrAsksForARecording(t *testing.T) {
	n := lazyNode(t)
	files, _ := indexedFiles(t)
	index := files[1] + machine.StateIndexSuffix
	spec := n.restoreSpec("tap-m2")
	list := "/store/s1/state/snapshot.pages"
	runFile := func(p machine.ProcessDescription, name string) (string, bool) {
		for _, f := range p.RunFiles {
			if f.Name == name {
				return f.Path, true
			}
		}
		return "", false
	}

	p, err := n.driver.DescribeRestore(context.Background(), "m2", spec, append(slices.Clone(files), list))
	require.NoError(t, err)
	got, ok := runFile(p, machine.PrefetchPages)
	assert.True(t, ok)
	assert.Equal(t, list, got)
	_, ok = runFile(p, machine.RecordPages)
	assert.False(t, ok, "a restore given a list records none")

	spec.NewIdentity = true
	p, err = n.driver.DescribeRestore(context.Background(), "m2", spec, files)
	require.NoError(t, err)
	got, ok = runFile(p, machine.RecordPages)
	assert.True(t, ok, "a new identity without a list records")
	assert.Equal(t, index, got)

	spec.NewIdentity = false
	p, err = n.driver.DescribeRestore(context.Background(), "m2", spec, files)
	require.NoError(t, err)
	_, ok = runFile(p, machine.RecordPages)
	assert.False(t, ok, "a wake keeps its identity and records nothing")

	spec.NewIdentity = true
	whole, err := newNode(t).driver.DescribeRestore(context.Background(), "m2", spec, append(snapshotFiles(), list))
	require.NoError(t, err)
	_, ok = runFile(whole, machine.PrefetchPages)
	assert.False(t, ok, "a restore that is not lazy fetches nothing ahead")
	_, ok = runFile(whole, machine.RecordPages)
	assert.False(t, ok)

	_, err = n.driver.DescribeRestore(context.Background(), "m2", spec, append(slices.Clone(files), list, list))
	assert.Error(t, err, "one page list")
}
