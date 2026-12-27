package snapshotstore_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/snapshotstore"
)

var ctx = context.Background()

// diskSize spans three chunks, so a disk with data in the first and the last
// has a hole of a whole chunk between them.
const diskSize = 3 * snapshotstore.ChunkBytes

type fixture struct{ root string }

func newFixture(t *testing.T) fixture { return fixture{root: t.TempDir()} }

func (f fixture) dir() string { return filepath.Join(f.root, "snapshots") }

func (f fixture) open(t *testing.T) *snapshotstore.Store {
	t.Helper()
	s, err := snapshotstore.New(f.dir())
	require.NoError(t, err)
	return s
}

// files writes a Machine's files: a root disk with head at its start and tail
// in its last chunk, and two state files whose content is tagged.
func (f fixture) files(t *testing.T, name, head, tail, tag string) machine.SnapshotFiles {
	t.Helper()
	run := filepath.Join(f.root, "run-"+name)
	require.NoError(t, os.MkdirAll(run, 0o700))
	disk := filepath.Join(f.root, "disk-"+name)
	d, err := os.Create(disk)
	require.NoError(t, err)
	require.NoError(t, d.Truncate(diskSize))
	_, err = d.WriteAt([]byte(head), 0)
	require.NoError(t, err)
	_, err = d.WriteAt([]byte(tail), diskSize-int64(len(tail)))
	require.NoError(t, err)
	require.NoError(t, d.Close())
	files := machine.SnapshotFiles{State: []string{filepath.Join(run, "mem.snap"), filepath.Join(run, "vm.state")}, RootDisk: disk}
	for _, p := range files.State {
		require.NoError(t, os.WriteFile(p, []byte(filepath.Base(p)+"-"+tag), 0o600))
	}
	return files
}

// snapshot is a record with every field set.
func snapshot(id string) machine.Snapshot {
	return machine.Snapshot{
		ID:      machine.SnapshotID(id),
		Machine: "machine-of-" + machine.MachineID(id),
		Request: "request-of-" + machine.RequestID(id),
		Spec: machine.SnapshotSpec{
			Image:           "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			Resources:       machine.Resources{VCPUs: 3, MemoryBytes: 512 << 20},
			Ceiling:         machine.Resources{VCPUs: 6, MemoryBytes: 1 << 30},
			BootMemoryBytes: 256 << 20,
			RootDiskBytes:   diskSize,
			Command:         []string{"/bin/app"},
			Env:             []machine.EnvVar{{Name: "MODE", Value: "x"}},
			Files:           []machine.PlacedFile{{Path: "/etc/a", Content: []byte("a"), Mode: 0o640}},
			Annotations:     map[string]string{"k": "v"},
			Probes:          []machine.Probe{{Name: "ready", Kind: machine.ProbeTCP, Port: 5432}},
		},
		RootDiskUUID: "uuid-of-" + id,
		CreatedAt:    time.Unix(1700000200, 987654321),
		MAC:          "02:00:00:00:00:01",
		Entrypoint:   &machine.IDs{UID: 1000, GID: 2000},
		Agent:        &machine.GuestAgent{Version: "0.1.0-dev.3", Features: []string{machine.FeatureTerminal}},
		Compat:       machine.SnapshotCompat{Driver: "firecracker", Version: "1.17.0", CPUModel: "model-x", KernelDigest: "sha256:kernel", KernelName: "next"},
		Disks:        []machine.SnapshotDisk{{Disk: "data", SizeBytes: 1 << 20, ModTime: time.Unix(1700000000, 123456789)}},
		Layers:       []machine.Layer{{Digest: "sha256:" + strings.Repeat("a", 64), SizeBytes: 4096, UUID: "0b8f6a4e-3c1d-4f2a-9e7b-5d6c8a1f2e3d"}},
		Claims:       []machine.SnapshotClaim{{Volume: "data", Mark: machine.ClaimMark{Disk: "5d6c8a1f-3c1d-4f2a-9e7b-0b8f6a4e2e3d", Generation: "0f1e2d3c4b5a69788796a5b4c3d2e1f0"}}},
	}
}

func read(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return b
}

// blobs returns the names of the blobs the store holds.
func blobs(t *testing.T, f fixture) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(f.dir(), "blobs", "sha256"))
	require.NoError(t, err)
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

type layout struct {
	Manifests []struct {
		Digest       string            `json:"digest"`
		ArtifactType string            `json:"artifactType"`
		Annotations  map[string]string `json:"annotations"`
	} `json:"manifests"`
}

type ociManifest struct {
	ArtifactType string `json:"artifactType"`
	Config       struct {
		MediaType string `json:"mediaType"`
		Digest    string `json:"digest"`
	} `json:"config"`
	Layers []struct {
		MediaType   string            `json:"mediaType"`
		Digest      string            `json:"digest"`
		Annotations map[string]string `json:"annotations"`
	} `json:"layers"`
}

func blobPath(f fixture, digest string) string {
	return filepath.Join(f.dir(), "blobs", "sha256", digest[len("sha256:"):])
}

// manifestOf reads the manifest the layout's index names for id, as any OCI
// tool reads it.
func manifestOf(t *testing.T, f fixture, id string) ociManifest {
	t.Helper()
	var idx layout
	require.NoError(t, json.Unmarshal(read(t, filepath.Join(f.dir(), "index.json")), &idx))
	for _, m := range idx.Manifests {
		if m.Annotations["org.opencontainers.image.ref.name"] == id {
			assert.Equal(t, snapshotstore.ArtifactType, m.ArtifactType)
			var out ociManifest
			require.NoError(t, json.Unmarshal(read(t, blobPath(f, m.Digest)), &out))
			return out
		}
	}
	t.Fatalf("the index names no snapshot %q", id)
	return ociManifest{}
}

func requireFiles(t *testing.T, files machine.SnapshotFiles, head, tail, tag string) {
	t.Helper()
	require.Len(t, files.State, 2)
	assert.Equal(t, "mem.snap-"+tag, string(read(t, files.State[0])))
	assert.Equal(t, "vm.state-"+tag, string(read(t, files.State[1])))
	disk := read(t, files.RootDisk)
	require.Len(t, disk, diskSize)
	assert.Equal(t, head, string(disk[:len(head)]))
	assert.Equal(t, tail, string(disk[diskSize-len(tail):]))
	assert.Equal(t, make([]byte, snapshotstore.ChunkBytes), disk[snapshotstore.ChunkBytes:2*snapshotstore.ChunkBytes], "the hole reads as zeros")
}

func TestStore_SnapshotListRestoreDelete(t *testing.T) {
	f := newFixture(t)
	s := f.open(t)
	files := f.files(t, "a", "head-a", "tail-a", "a")
	require.NoError(t, s.Put(ctx, snapshot("a"), files))
	for _, p := range files.State {
		assert.NoFileExists(t, p, "the Driver's state file is taken in")
	}
	assert.FileExists(t, files.RootDisk, "the root disk is read, never moved")

	listed, err := s.List(ctx)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	want := snapshot("a")
	want.Digest = listed[0].Digest
	assert.Equal(t, want, listed[0].Snapshot, "every field of the record reads back")
	assert.Positive(t, listed[0].SizeBytes)

	m := manifestOf(t, f, "a")
	assert.Equal(t, snapshotstore.ConfigMediaType, m.Config.MediaType)
	var disk, state int
	for _, l := range m.Layers {
		switch l.MediaType {
		case snapshotstore.DiskMediaType:
			disk++
		case snapshotstore.StateMediaType:
			state++
		}
	}
	assert.Equal(t, 2, disk, "the hole between the disk's first and last chunk is not stored")
	assert.Equal(t, 2, state)

	id, err := s.Resolve(ctx, listed[0].Digest)
	require.NoError(t, err)
	assert.Equal(t, machine.SnapshotID("a"), id)

	got, restore, err := s.Get(ctx, "a")
	require.NoError(t, err)
	assert.Equal(t, listed[0].Snapshot, got)
	requireFiles(t, restore, "head-a", "tail-a", "a")
	info, err := os.Stat(restore.State[0])
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o444), info.Mode().Perm(), "a restoring VMM's user reads the state files")

	_, again, err := s.Get(ctx, "a")
	require.NoError(t, err)
	assert.Equal(t, restore, again, "a snapshot is unpacked once")

	require.NoError(t, s.Remove(ctx, "a"))
	none, err := s.List(ctx)
	require.NoError(t, err)
	assert.Empty(t, none)
	assert.Empty(t, blobs(t, f), "no blob outlives the last snapshot holding it")
	assert.NoDirExists(t, filepath.Dir(filepath.Dir(restore.State[0])), "the unpacked files go with the snapshot")
	_, _, err = s.Get(ctx, "a")
	require.ErrorIs(t, err, machine.ErrSnapshotAbsent)
	_, err = s.Resolve(ctx, listed[0].Digest)
	require.ErrorIs(t, err, machine.ErrSnapshotAbsent)
	require.NoError(t, s.Remove(ctx, "a"), "removing an absent snapshot succeeds")
}

// A restored Machine starts its containers from the snapshot's record of them,
// so each field of a container's create is kept there.
func TestPut_AContainerReadsBackAsItsCreateMadeIt(t *testing.T) {
	spec := machine.ContainerSpec{
		Name: "web", KubernetesName: "k-web", Image: "sha256:" + machine.ImageDigest(strings.Repeat("a", 64)),
		Command: []string{"serve"}, Args: []string{"--x"}, Env: []machine.EnvVar{{Name: "A", Value: "b"}},
		User: "1000:3000", AdditionalGIDs: []uint32{0, 2000},
		Files:      []machine.PlacedFile{{Path: "/etc/a", Content: []byte("a"), Mode: 0o640, UID: 1, GID: 2}},
		WorkingDir: "/srv", Probes: []machine.Probe{{Name: "ready", Kind: machine.ProbeTCP, Port: 5432}},
		Capabilities: []string{"CHOWN"}, CapabilitiesSet: true,
		CPUMillis: 500, MemoryBytes: 1 << 20, WritableLayerBytes: 2 << 20,
		Terminal: &machine.TerminalSize{Rows: 24, Columns: 80}, Stdin: true,
		Mounts:          []machine.ContainerMount{{Volume: "v", Path: "/data", SubPath: "s", ReadOnly: true}},
		NoNewPrivileges: true, ReadOnlyRoot: true,
	}
	for v, i := reflect.ValueOf(spec), 0; i < v.NumField(); i++ {
		require.False(t, v.Field(i).IsZero(), "the setup sets %s", v.Type().Field(i).Name)
	}
	want := snapshot("a")
	want.Containers = []machine.Container{{ContainerSpec: spec, Request: "r", State: machine.ContainerCreated}}
	f := newFixture(t)
	s := f.open(t)
	require.NoError(t, s.Put(ctx, want, f.files(t, "a", "head", "tail", "a")))

	got, _, err := s.Get(ctx, "a")
	require.NoError(t, err)
	assert.Equal(t, want.Containers, got.Containers)
}

func TestPut_AChunkTwoSnapshotsHoldIsStoredOnce(t *testing.T) {
	f := newFixture(t)
	s := f.open(t)
	require.NoError(t, s.Put(ctx, snapshot("a"), f.files(t, "a", "head", "tail-a", "a")))
	head := manifestOf(t, f, "a").Layers[2]
	require.Equal(t, snapshotstore.DiskMediaType, head.MediaType)
	before, err := os.Stat(blobPath(f, head.Digest))
	require.NoError(t, err)
	count := len(blobs(t, f))

	require.NoError(t, s.Put(ctx, snapshot("b"), f.files(t, "b", "head", "tail-b", "b")))
	assert.Equal(t, head.Digest, manifestOf(t, f, "b").Layers[2].Digest, "the same chunk has the same digest")
	// b adds its two state chunks, its last disk chunk, its config and its
	// manifest; its first disk chunk is a's.
	assert.Len(t, blobs(t, f), count+5)
	after, err := os.Stat(blobPath(f, head.Digest))
	require.NoError(t, err)
	assert.True(t, os.SameFile(before, after) && before.ModTime().Equal(after.ModTime()), "a blob that is there is not written again")
}

func TestRemove_KeepsTheBlobsAnotherSnapshotHolds(t *testing.T) {
	f := newFixture(t)
	s := f.open(t)
	require.NoError(t, s.Put(ctx, snapshot("a"), f.files(t, "a", "head", "tail-a", "a")))
	require.NoError(t, s.Put(ctx, snapshot("b"), f.files(t, "b", "head", "tail-b", "b")))
	shared := manifestOf(t, f, "b").Layers[2].Digest

	require.NoError(t, s.Remove(ctx, "a"))
	assert.FileExists(t, blobPath(f, shared))
	_, files, err := s.Get(ctx, "b")
	require.NoError(t, err)
	requireFiles(t, files, "head", "tail-b", "b")
}

func TestGet_RefusesADamagedBlob(t *testing.T) {
	f := newFixture(t)
	s := f.open(t)
	require.NoError(t, s.Put(ctx, snapshot("a"), f.files(t, "a", "head", "tail", "a")))
	m := manifestOf(t, f, "a")
	chunk := blobPath(f, m.Layers[0].Digest)
	require.NoError(t, os.Chmod(chunk, 0o600))
	require.NoError(t, os.WriteFile(chunk, []byte("mem.snap-b"), 0o600), "same length, other bytes")

	_, _, err := s.Get(ctx, "a")
	require.ErrorContains(t, err, "does not match its digest")
	entries, err := os.ReadDir(filepath.Join(f.dir(), "unpacked"))
	require.NoError(t, err)
	assert.Empty(t, entries, "nothing of a refused unpack is kept")

	require.NoError(t, os.WriteFile(blobPath(f, m.Config.Digest), []byte("{}"), 0o600))
	_, err = s.List(ctx)
	require.ErrorContains(t, err, "does not match its digest", "a damaged config fails the listing")
	_, err = s.Record(ctx, "a")
	require.Error(t, err)
}

func TestConfig_RecordsWhatARestoreIsCheckedAgainst(t *testing.T) {
	f := newFixture(t)
	s := f.open(t)
	require.NoError(t, s.Put(ctx, snapshot("a"), f.files(t, "a", "head", "tail", "a")))
	var config map[string]any
	require.NoError(t, json.Unmarshal(read(t, blobPath(f, manifestOf(t, f, "a").Config.Digest)), &config))
	assert.Equal(t, "firecracker", config["driver"])
	assert.Equal(t, "1.17.0", config["driver_version"])
	assert.Equal(t, "model-x", config["cpu_model"])
	assert.Len(t, config["disks"], 1)
	assert.Equal(t, map[string]any{"version": "0.1.0-dev.3", "features": []any{"terminal/v1"}}, config["guest_agent"], "ADR 0150: the Guest Agent's version and its features")
	got, err := s.Record(ctx, "a")
	require.NoError(t, err)
	assert.Equal(t, snapshot("a").Compat, got.Compat)
	assert.Equal(t, snapshot("a").Agent, got.Agent)

	// Control: a snapshot of a Machine whose agent said nothing records none,
	// and reads back none.
	none := snapshot("b")
	none.Agent = nil
	require.NoError(t, s.Put(ctx, none, f.files(t, "b", "head", "tail", "b")))
	config = nil
	require.NoError(t, json.Unmarshal(read(t, blobPath(f, manifestOf(t, f, "b").Config.Digest)), &config))
	assert.NotContains(t, config, "guest_agent")
	got, err = s.Record(ctx, "b")
	require.NoError(t, err)
	assert.Nil(t, got.Agent)
}

func TestPut_RefusesAnExistingIdentifier(t *testing.T) {
	f := newFixture(t)
	s := f.open(t)
	require.NoError(t, s.Put(ctx, snapshot("a"), f.files(t, "a", "head", "tail", "a")))
	files := f.files(t, "again", "other", "other", "again")
	require.ErrorIs(t, s.Put(ctx, snapshot("a"), files), machine.ErrSnapshotExists)
	for _, p := range files.State {
		assert.FileExists(t, p, "a refused Put leaves the state files")
	}
}

func TestPut_AFailureLeavesNoBlobAndTheStateFiles(t *testing.T) {
	for _, at := range []string{"write-blob", "publish"} {
		t.Run(at, func(t *testing.T) {
			f := newFixture(t)
			s := f.open(t)
			require.NoError(t, s.Put(ctx, snapshot("kept"), f.files(t, "kept", "head", "tail-k", "k")))
			count := len(blobs(t, f))
			s.SetFault(func(step string) error {
				if step == at {
					return assert.AnError
				}
				return nil
			})
			files := f.files(t, "a", "head", "tail-a", "a")
			require.ErrorIs(t, s.Put(ctx, snapshot("a"), files), assert.AnError)
			assert.Len(t, blobs(t, f), count, "the blobs of a failed Put are deleted, and the ones it shared are kept")
			for _, p := range files.State {
				assert.FileExists(t, p)
			}
			_, _, err := s.Get(ctx, "kept")
			require.NoError(t, err)
		})
	}
}

func TestNew_DeletesTheBlobsACrashLeft(t *testing.T) {
	f := newFixture(t)
	s := f.open(t)
	require.NoError(t, s.Put(ctx, snapshot("a"), f.files(t, "a", "head", "tail", "a")))
	count := len(blobs(t, f))
	orphan := filepath.Join(f.dir(), "blobs", "sha256", "0000000000000000000000000000000000000000000000000000000000000000")
	require.NoError(t, os.WriteFile(orphan, []byte("left"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(f.dir(), "staging", "blob-left"), []byte("left"), 0o600))

	s = f.open(t)
	assert.NoFileExists(t, orphan)
	assert.Len(t, blobs(t, f), count)
	entries, err := os.ReadDir(filepath.Join(f.dir(), "staging"))
	require.NoError(t, err)
	assert.Empty(t, entries)
	_, files, err := s.Get(ctx, "a")
	require.NoError(t, err)
	requireFiles(t, files, "head", "tail", "a")
}

// A snapshot directory from before the layout, as the store wrote it then.
func TestNew_TakesInASnapshotFromBeforeTheLayout(t *testing.T) {
	f := newFixture(t)
	legacy := filepath.Join(f.dir(), "8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4")
	require.NoError(t, os.MkdirAll(filepath.Join(legacy, "state"), 0o700))
	files := f.files(t, "old", "head", "tail", "old")
	require.NoError(t, os.Rename(files.RootDisk, filepath.Join(legacy, "root.disk")))
	for _, p := range files.State {
		require.NoError(t, os.Rename(p, filepath.Join(legacy, "state", filepath.Base(p))))
	}
	record := `{"version":1,"id":"old","machine":"m","request":"r","image":"sha256:aa","vcpus":1,"memory_bytes":1048576,` +
		`"driver":"firecracker","driver_version":"1.17.0","cpu_model":"model-x","kernel_digest":"k","state":["mem.snap","vm.state"]}`
	require.NoError(t, os.WriteFile(filepath.Join(legacy, "record.json"), []byte(record), 0o600))

	s := f.open(t)
	assert.NoDirExists(t, legacy)
	got, files, err := s.Get(ctx, "old")
	require.NoError(t, err)
	assert.Equal(t, machine.SnapshotCompat{Driver: "firecracker", Version: "1.17.0", CPUModel: "model-x", KernelDigest: "k"}, got.Compat)
	requireFiles(t, files, "head", "tail", "old")
}

func TestStore_EndedContextAnswersNothing(t *testing.T) {
	f := newFixture(t)
	s := f.open(t)
	ended, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, s.Put(ended, snapshot("a"), f.files(t, "a", "h", "t", "a")), context.Canceled)
	_, _, err := s.Get(ended, "a")
	require.ErrorIs(t, err, context.Canceled)
	_, err = s.List(ended)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, s.Remove(ended, "a"), context.Canceled)
	assert.Empty(t, blobs(t, f))
}
