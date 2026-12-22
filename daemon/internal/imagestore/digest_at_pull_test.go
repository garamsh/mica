package imagestore_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/imagestore"
)

// newDigestStore opens a cache under digest-at-pull on a plain directory: no
// fs-verity is needed there.
func newDigestStore(t *testing.T, options ...imagestore.Option) (*imagestore.Store, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "images")
	require.NoError(t, os.Mkdir(dir, 0o700))
	s, err := imagestore.New(dir, testClock, append([]imagestore.Option{imagestore.WithIntegrity(imagestore.DigestAtPull)}, options...)...)
	require.NoError(t, err)
	return s, dir
}

func TestDigestAtPull_PullsAndLocatesAnImageOnAFileSystemWithoutVerity(t *testing.T) {
	s, _ := newDigestStore(t)
	data := content("a")

	record := pull(t, s, imageA, data)

	assert.Equal(t, "sha256:"+sha256Hex(data), record.Verity, "the digest taken at pull stands in for the fs-verity digest")
	located, err := s.Locate(ctx, imageA)
	require.NoError(t, err)
	onDisk, err := os.ReadFile(located.Path)
	require.NoError(t, err)
	assert.Equal(t, data, onDisk)
	uid, _, mode := ownerOf(t, located.Path)
	assert.Equal(t, os.FileMode(0o444), mode)
	assert.Equal(t, uint32(os.Geteuid()), uid)
}

func TestDigestAtPull_LocateRefusesAFileWhoseRecordedFactsDiffer(t *testing.T) {
	tamper := map[string]struct {
		change func(t *testing.T, path string)
		reason string
	}{
		"mode": {func(t *testing.T, path string) { require.NoError(t, os.Chmod(path, 0o644)) }, "has the mode"},
		"size": {func(t *testing.T, path string) {
			require.NoError(t, os.Chmod(path, 0o644))
			require.NoError(t, os.Truncate(path, 100))
			require.NoError(t, os.Chmod(path, 0o444))
		}, "has the size 100"},
		"modification time": {func(t *testing.T, path string) {
			require.NoError(t, os.Chtimes(path, time.Now(), time.Now().Add(time.Hour)))
		}, "has the modification time"},
		"link": {func(t *testing.T, path string) {
			other := path + ".other"
			require.NoError(t, os.Rename(path, other))
			require.NoError(t, os.Symlink(other, path))
		}, "is not a regular file"},
	}
	for name, c := range tamper {
		t.Run(name, func(t *testing.T) {
			s, _ := newDigestStore(t)
			pull(t, s, imageA, content("a"))
			located, err := s.Locate(ctx, imageA)
			require.NoError(t, err, "control: the untouched file is located")

			c.change(t, located.Path)

			_, err = s.Locate(ctx, imageA)
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.reason)
			assert.Contains(t, err.Error(), "remove the image and pull it again")
			assert.FileExists(t, located.Path, "nothing is removed")
		})
	}
}

func TestDigestAtPull_LocateRefusesAFileAnotherUserOwns(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("changing a file's owner needs root")
	}
	s, _ := newDigestStore(t)
	pull(t, s, imageA, content("a"))
	located, err := s.Locate(ctx, imageA)
	require.NoError(t, err)

	require.NoError(t, os.Chown(located.Path, 65534, 65534))

	_, err = s.Locate(ctx, imageA)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is owned by user 65534")
}

// changeContentKeepingFacts rewrites the file's bytes in place with its size,
// mode and modification time as they were.
func changeContentKeepingFacts(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.NoError(t, os.Chmod(path, 0o644))
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	b[0] ^= 0xff
	require.NoError(t, os.WriteFile(path, b, 0o644))
	require.NoError(t, os.Chmod(path, 0o444))
	require.NoError(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
}

func TestDigestAtPull_RehashOnBootRefusesChangedContentWithTheModificationTimeRestored(t *testing.T) {
	t.Run("rehash on", func(t *testing.T) {
		s, _ := newDigestStore(t, imagestore.WithRehashOnBoot(true))
		pull(t, s, imageA, content("a"))
		located, err := s.Locate(ctx, imageA)
		require.NoError(t, err, "control: the untouched file is located")

		changeContentKeepingFacts(t, located.Path)

		_, err = s.Locate(ctx, imageA)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "has the SHA-256")
	})
	t.Run("rehash off", func(t *testing.T) {
		s, _ := newDigestStore(t)
		pull(t, s, imageA, content("a"))
		located, err := s.Locate(ctx, imageA)
		require.NoError(t, err)

		changeContentKeepingFacts(t, located.Path)

		_, err = s.Locate(ctx, imageA)
		assert.NoError(t, err, "the cheap check does not read the file; the mode's stated limit (ADR 0171 item 4)")
	})
}

func TestDigestAtPull_NewRefusesAnImagesDirectoryAnotherUserCanWrite(t *testing.T) {
	for name, mode := range map[string]os.FileMode{"group": 0o770, "other": 0o707} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "images")
			require.NoError(t, os.Mkdir(dir, 0o700))
			require.NoError(t, os.Chmod(dir, mode))

			_, err := imagestore.New(dir, testClock, imagestore.WithIntegrity(imagestore.DigestAtPull))

			require.Error(t, err)
			assert.Contains(t, err.Error(), "lets a user other than micad's write it")
		})
	}
	t.Run("the blobs directory", func(t *testing.T) {
		s, dir := newDigestStore(t)
		_ = s
		require.NoError(t, os.Chmod(filepath.Join(dir, "blobs"), 0o777))

		_, err := imagestore.New(dir, testClock, imagestore.WithIntegrity(imagestore.DigestAtPull))

		require.Error(t, err)
	})
	t.Run("a readable one is fine", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "images")
		require.NoError(t, os.Mkdir(dir, 0o755))
		_, err := imagestore.New(dir, testClock, imagestore.WithIntegrity(imagestore.DigestAtPull))
		assert.NoError(t, err)
	})
}

func TestNew_RefusesAnIntegrityModeItDoesNotKnow(t *testing.T) {
	_, err := imagestore.New(t.TempDir(), testClock, imagestore.WithIntegrity("off"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), `"off"`)
}

func TestNew_DefaultModeStillRefusesAFileSystemWithoutVerity(t *testing.T) {
	if supportsVerity(os.TempDir()) == nil {
		t.Skip("the temporary directory holds fs-verity files")
	}
	_, err := imagestore.New(filepath.Join(t.TempDir(), "images"), testClock)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot hold fs-verity files")
	assert.Contains(t, err.Error(), "digest-at-pull", "the refusal names the operator's other choice")
}

func TestDigestAtPull_LocateRefusesAnImagePulledUnderTheOtherMode(t *testing.T) {
	t.Run("digest-at-pull image in an fs-verity cache", func(t *testing.T) {
		s, dir := newDigestStore(t)
		pull(t, s, imageA, content("a"))
		reopened, err := imagestore.OpenWithoutVerity(dir)
		require.NoError(t, err)

		_, err = reopened.Locate(ctx, imageA)

		require.Error(t, err)
		assert.Contains(t, err.Error(), `integrity mode "digest-at-pull"`)
		assert.Contains(t, err.Error(), "remove the image and pull it again")
		assert.FileExists(t, filepath.Join(dir, "index.json"), "nothing is removed")
	})
	t.Run("fs-verity image in a digest-at-pull cache", func(t *testing.T) {
		s, dir := newDigestStore(t)
		pull(t, s, imageA, content("a"))
		asPulledUnderFSVerity(t, dir)

		_, err := s.Locate(ctx, imageA)

		require.Error(t, err)
		assert.Contains(t, err.Error(), `integrity mode "fs-verity"`)
		assert.Contains(t, err.Error(), "remove the image and pull it again")
	})
}

// asPulledUnderFSVerity rewrites the only image's manifest so its layer
// carries an fs-verity digest and no integrity mode, as an image sealed under
// the default mode does.
func asPulledUnderFSVerity(t *testing.T, dir string) {
	t.Helper()
	var idx struct {
		SchemaVersion int              `json:"schemaVersion"`
		MediaType     string           `json:"mediaType"`
		Manifests     []map[string]any `json:"manifests"`
	}
	read := func(path string, v any) {
		b, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(b, v))
	}
	read(filepath.Join(dir, "index.json"), &idx)
	require.Len(t, idx.Manifests, 1)
	oldHex := idx.Manifests[0]["digest"].(string)[len("sha256:"):]
	var m struct {
		SchemaVersion int              `json:"schemaVersion"`
		MediaType     string           `json:"mediaType"`
		ArtifactType  string           `json:"artifactType"`
		Config        map[string]any   `json:"config"`
		Layers        []map[string]any `json:"layers"`
	}
	read(filepath.Join(dir, "blobs", "sha256", oldHex), &m)
	m.Layers[0]["annotations"] = map[string]string{"io.mica.fsverity.digest": "sha256:" + sha256Hex([]byte("v"))}
	b, err := json.Marshal(m)
	require.NoError(t, err)
	newHex := sha256Hex(b)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "blobs", "sha256", newHex), b, 0o644))
	idx.Manifests[0]["digest"] = "sha256:" + newHex
	idx.Manifests[0]["size"] = len(b)
	b, err = json.Marshal(idx)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "index.json"), b, 0o644))
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestDigestAtPull_TwoImagesOfOneFileAreBothLocated(t *testing.T) {
	s, _ := newDigestStore(t)
	data := content("same")
	pull(t, s, imageA, data)
	first, err := s.Locate(ctx, imageA)
	require.NoError(t, err)
	// A later pull's output is written later, so its own modification time
	// is not the kept blob's.
	time.Sleep(10 * time.Millisecond)

	pull(t, s, imageB, data)

	second, err := s.Locate(ctx, imageB)
	require.NoError(t, err, "the second record holds the time of the blob the layout kept")
	assert.Equal(t, first.Path, second.Path)
	_, err = s.Locate(ctx, imageA)
	assert.NoError(t, err, "the first image's file is unchanged")
}
