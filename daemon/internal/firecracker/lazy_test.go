package firecracker_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/daemon/internal/firecracker"
	"github.com/garamsh/mvmd/daemon/internal/machine"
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

// indexedFiles writes a memory file's index as the store gives it and returns
// the state file and the index, with the host paths of the chunks.
func indexedFiles(t *testing.T) ([]string, []string) {
	t.Helper()
	dir := t.TempDir()
	chunks := []string{filepath.Join("/store/blobs/sha256", strings.Repeat("a", 64)), filepath.Join("/store/blobs/sha256", strings.Repeat("b", 64))}
	raw, err := json.Marshal(machine.StateIndex{SizeBytes: 8 << 20, Chunks: []machine.StateChunk{
		{Offset: 0, SizeBytes: 4 << 20, SHA256: strings.Repeat("a", 64), Path: chunks[0]},
		{Offset: 4 << 20, SizeBytes: 4 << 20, SHA256: strings.Repeat("b", 64), Path: chunks[1]},
	}})
	require.NoError(t, err)
	index := filepath.Join(dir, "snapshot.mem"+machine.StateIndexSuffix)
	require.NoError(t, os.WriteFile(index, raw, 0o444))
	return []string{"/store/s1/state/snapshot.state", index}, chunks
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
	assert.Equal(t, &machine.PageServer{Index: files[1], Chunks: chunks}, p.PageServer)
	assert.Equal(t, []string{"/dev/kvm", "/dev/net/tun", "/dev/null"}, p.DeviceNodes, "the VMM makes its userfaultfd from the device")

	whole, err := newNode(t).driver.DescribeRestore(context.Background(), "m2", spec, snapshotFiles())
	require.NoError(t, err)
	assert.Nil(t, whole.PageServer)
	assert.Greater(t, p.Overhead.Tasks, whole.Overhead.Tasks, "the page server runs in the VMM's cgroup")
	assert.Greater(t, p.Overhead.MemoryBytes, whole.Overhead.MemoryBytes)
}

func TestDescribeRestore_RefusesTheOtherFormOfTheMemoryFile(t *testing.T) {
	files, _ := indexedFiles(t)
	_, err := lazyNode(t).driver.DescribeRestore(context.Background(), "m2", newNode(t).restoreSpec("tap-m2"), snapshotFiles())
	assert.Error(t, err, "a node with userfaultfd restores from the index")
	_, err = newNode(t).driver.DescribeRestore(context.Background(), "m2", newNode(t).restoreSpec("tap-m2"), files)
	assert.Error(t, err, "a node without it is given the whole file")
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
		"resume_vm": true,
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
