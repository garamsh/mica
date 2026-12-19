package snapshotstore_test

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/daemon/internal/machine"
	"github.com/garamsh/mvmd/daemon/internal/snapshotstore"
)

// previousRelease names the fixture of the format the previous minor release
// wrote, under testdata (ADR 0188 item 7). Its layout was written by that
// release's store, through TestWritePreviousFormatFixture run with
// MVMD_WRITE_SNAPSHOT_FIXTURE=1 at that release's tag.
const previousRelease = "v0.1.0-dev.6"

// The fixture's snapshot: a root disk smaller than a chunk, so the layout stays
// small, with data at its start and end, and two state files.
const (
	fixtureID        = "fixture"
	fixtureDiskBytes = 8192
	fixtureHead      = "head-of-the-disk"
	fixtureTail      = "tail-of-the-disk"
)

func fixtureSnapshot() machine.Snapshot {
	s := snapshot(fixtureID)
	s.Spec.RootDiskBytes = fixtureDiskBytes
	return s
}

// TestWritePreviousFormatFixture writes testdata/<previousRelease> with this
// release's store. It runs only when asked, at the tag of the release the
// fixture is named by, so the layout is what that release wrote.
func TestWritePreviousFormatFixture(t *testing.T) {
	if os.Getenv("MVMD_WRITE_SNAPSHOT_FIXTURE") != "1" {
		t.Skip("writes the fixture only when MVMD_WRITE_SNAPSHOT_FIXTURE=1")
	}
	out := filepath.Join("testdata", previousRelease)
	require.NoError(t, os.RemoveAll(out))
	s, err := snapshotstore.New(out)
	require.NoError(t, err)

	run := t.TempDir()
	disk := filepath.Join(run, "disk")
	d, err := os.Create(disk)
	require.NoError(t, err)
	require.NoError(t, d.Truncate(fixtureDiskBytes))
	_, err = d.WriteAt([]byte(fixtureHead), 0)
	require.NoError(t, err)
	_, err = d.WriteAt([]byte(fixtureTail), fixtureDiskBytes-int64(len(fixtureTail)))
	require.NoError(t, err)
	require.NoError(t, d.Close())
	files := machine.SnapshotFiles{RootDisk: disk, State: []string{filepath.Join(run, "mem.snap"), filepath.Join(run, "vm.state")}}
	for _, p := range files.State {
		require.NoError(t, os.WriteFile(p, []byte(filepath.Base(p)+"-fixture"), 0o600))
	}
	require.NoError(t, s.Put(ctx, fixtureSnapshot(), files))
	require.NoError(t, os.RemoveAll(filepath.Join(out, "unpacked")))
}

// copyLayout copies a layout under testdata into a directory of the test's, so
// the store's writes leave the fixture as it is.
func copyLayout(t *testing.T, from string) string {
	t.Helper()
	to := filepath.Join(t.TempDir(), "snapshots")
	require.NoError(t, os.CopyFS(to, os.DirFS(from)))
	require.NoError(t, filepath.WalkDir(to, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() {
			return os.Chmod(p, 0o700)
		}
		return os.Chmod(p, 0o600)
	}))
	return to
}

func TestGet_RestoresASnapshotThePreviousMinorReleaseWrote(t *testing.T) {
	s, err := snapshotstore.New(copyLayout(t, filepath.Join("testdata", previousRelease)))
	require.NoError(t, err)

	rec, err := s.Record(ctx, fixtureID)
	require.NoError(t, err)
	want := fixtureSnapshot()
	want.Digest = rec.Digest
	assert.Equal(t, want, rec, "every field of the previous release's record reads back")

	got, files, err := s.Get(ctx, fixtureID)
	require.NoError(t, err)
	assert.Equal(t, rec, got)
	require.Len(t, files.State, 2)
	assert.Equal(t, "mem.snap-fixture", string(read(t, files.State[0])))
	assert.Equal(t, "vm.state-fixture", string(read(t, files.State[1])))
	disk := read(t, files.RootDisk)
	require.Len(t, disk, fixtureDiskBytes)
	assert.Equal(t, fixtureHead, string(disk[:len(fixtureHead)]))
	assert.Equal(t, fixtureTail, string(disk[fixtureDiskBytes-len(fixtureTail):]))
}

// retype rewrites the manifest of id as of another artifact type, and the
// layout's index to name the rewritten manifest, as a store of another format
// would have written it.
func retype(t *testing.T, f fixture, id, artifactType string) {
	t.Helper()
	indexPath := filepath.Join(f.dir(), "index.json")
	var idx map[string]any
	require.NoError(t, json.Unmarshal(read(t, indexPath), &idx))
	for _, e := range idx["manifests"].([]any) {
		d := e.(map[string]any)
		if d["annotations"].(map[string]any)["org.opencontainers.image.ref.name"] != id {
			continue
		}
		var m map[string]any
		require.NoError(t, json.Unmarshal(read(t, blobPath(f, d["digest"].(string))), &m))
		m["artifactType"] = artifactType
		raw, err := json.Marshal(m)
		require.NoError(t, err)
		digest := snapshotstore.Digest(raw)
		require.NoError(t, os.WriteFile(blobPath(f, digest), raw, 0o600))
		d["digest"], d["size"], d["artifactType"] = digest, len(raw), artifactType
	}
	raw, err := json.Marshal(idx)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(indexPath, raw, 0o600))
}

func TestGet_RefusesAFormatOutsideTheReadableOnes(t *testing.T) {
	f := newFixture(t)
	s := f.open(t)
	require.NoError(t, s.Put(ctx, snapshot("kept"), f.files(t, "kept", "head-k", "tail-k", "k")))
	require.NoError(t, s.Put(ctx, snapshot("later"), f.files(t, "later", "head-l", "tail-l", "l")))
	retype(t, f, "later", "application/vnd.garam.mvmd.snapshot.v2")
	s = f.open(t)

	_, files, err := s.Get(ctx, "kept")
	require.NoError(t, err, "a snapshot of the format the store writes is read")
	requireFiles(t, files, "head-k", "tail-k", "k")

	_, _, err = s.Get(ctx, "later")
	require.ErrorContains(t, err, `artifact type "application/vnd.garam.mvmd.snapshot.v2"`)
	require.ErrorContains(t, err, "this store reads "+snapshotstore.ArtifactType, "the refusal names the formats the store reads")
}
