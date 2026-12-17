package runtimeapitest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// Files checks the file calls on a Running Machine's guest: a path that is not absolute, or that
// names no file to write, is refused; a write moves its content in chunks and a read returns it
// whole; a repeated write succeeds; an owner chown reads as no change is refused; a patch answers
// by its digests and applies its diff at the base digest; a listing and a search are sorted streams,
// and a path that names nothing is not found; and a Machine that is not Running
// refuses them.
func Files(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	r.arm()
	id := r.name("conf-files")
	r.create(id)
	dir := "/tmp/" + r.name("conformance")
	_, err := r.readFile(id, dir+"/a.txt")
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "read a file on a Created Machine")
	r.start(id)

	for _, p := range []string{"", "tmp/a.txt", "/", dir + "/../a.txt"} {
		r.kind(r.writeFile(id, p, []byte("x"), nil), v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "write the path "+p)
		_, err := r.readFile(id, p)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "read the path "+p)
	}
	_, err = r.listFiles(id, "tmp")
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "list a relative path")

	a := []byte(strings.Repeat("conformance\n", 300))
	require.NoError(t, r.writeFile(id, dir+"/a.txt", a, nil), "write a file and its missing directories")
	require.NoError(t, r.writeFile(id, dir+"/a.txt", a, nil), "write the same content again")
	require.NoError(t, r.writeFile(id, dir+"/sub/b.log", []byte("b\n"), nil))
	got, err := r.readFile(id, dir+"/a.txt")
	require.NoError(t, err)
	assert.Equal(t, a, got, "a read returns what was written, whole")
	_, err = r.readFile(id, dir+"/missing")
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "read a file that is not there")
	r.kind(r.writeFile(id, dir+"/c", []byte("c"), &v1alpha2.FileOwner{Uid: 4294967295, Gid: 0}), v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "write with the owner 4294967295")

	_, err = r.c.PatchFile(r.ctx(), &v1alpha2.PatchFileRequest{MachineId: id, Path: dir + "/a.txt", BaseDigest: contentDigest([]byte("other")), ExpectedDigest: contentDigest(a), Patch: []byte("@@ -1 +1 @@\n-other\n+conformance\n")})
	require.NoError(t, err, "a patch that finds the file at its expected digest succeeds")
	got, err = r.readFile(id, dir+"/a.txt")
	require.NoError(t, err)
	assert.Equal(t, a, got, "a patch that finds the file at its expected digest changes nothing")
	_, err = r.c.PatchFile(r.ctx(), &v1alpha2.PatchFileRequest{MachineId: id, Path: dir + "/a.txt", BaseDigest: contentDigest([]byte("x")), ExpectedDigest: contentDigest([]byte("y")), Patch: []byte("@@ -1 +1 @@\n-x\n+y\n")})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "patch a file at neither digest")
	p, before, after := dir+".patch", []byte("one\ntwo\nthree\n"), []byte("one\n2\nthree\n")
	require.NoError(t, r.writeFile(id, p, before, nil))
	_, err = r.c.PatchFile(r.ctx(), &v1alpha2.PatchFileRequest{MachineId: id, Path: p, BaseDigest: contentDigest(before), ExpectedDigest: contentDigest(after), Patch: []byte("@@ -1,3 +1,3 @@\n one\n-two\n+2\n three\n")})
	require.NoError(t, err, "a patch that finds the file at its base digest succeeds")
	got, err = r.readFile(id, p)
	require.NoError(t, err)
	assert.Equal(t, string(after), string(got), "the diff applied")

	entries, err := r.listFiles(id, dir)
	require.NoError(t, err)
	require.Len(t, entries, 2, "the directory's direct entries")
	assert.Equal(t, dir+"/a.txt", entries[0].GetPath())
	assert.Equal(t, v1alpha2.EntryKind_ENTRY_KIND_FILE.String(), entries[0].GetKind().String())
	assert.Equal(t, uint64(len(a)), entries[0].GetSize(), "a file's size in bytes")
	assert.Equal(t, dir+"/sub", entries[1].GetPath())
	assert.Equal(t, v1alpha2.EntryKind_ENTRY_KIND_DIRECTORY.String(), entries[1].GetKind().String())
	_, err = r.listFiles(id, dir+"/missing")
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "list a path that names nothing")
	_, err = r.listFiles(id, dir+"/a.txt")
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "list a file")

	for pattern, want := range map[string][]string{
		"*.txt":          {dir + "/a.txt"},
		"**/*.log":       {dir + "/sub/b.log"},
		"*.log":          nil,
		"**/*.{txt,log}": {dir + "/a.txt", dir + "/sub/b.log"},
	} {
		got, err := r.searchFiles(id, dir, pattern)
		require.NoError(t, err, "search %s", pattern)
		assert.Equal(t, want, got, "the paths under the directory that match %s, sorted", pattern)
	}
	_, err = r.searchFiles(id, dir+"/missing", "*")
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "search a path that names nothing")
	_, err = r.searchFiles(id, dir, "{a")
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "search with a pattern that is not a glob")

	r.stop(id)
	_, err = r.listFiles(id, dir)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "list on a Stopped Machine")
}

// contentDigest is a content digest as Patch file names one.
func contentDigest(content []byte) string {
	sum := sha256.Sum256(content)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// writeChunk is the size of the chunks the scenarios write in, so a file of a few KiB moves in
// more than one.
const writeChunk = 1000

func (r *run) writeFile(id, path string, content []byte, owner *v1alpha2.FileOwner) error {
	stream, err := r.c.WriteFile(r.ctx())
	if err != nil {
		return err
	}
	if err := stream.Send(&v1alpha2.WriteFileRequest{Part: &v1alpha2.WriteFileRequest_Start{Start: &v1alpha2.WriteFileStart{MachineId: id, Path: path, Owner: owner}}}); err != nil {
		_, err = stream.CloseAndRecv()
		return err
	}
	for len(content) > 0 {
		n := min(writeChunk, len(content))
		if err := stream.Send(&v1alpha2.WriteFileRequest{Part: &v1alpha2.WriteFileRequest_Chunk{Chunk: content[:n]}}); err != nil {
			_, err = stream.CloseAndRecv()
			return err
		}
		content = content[n:]
	}
	_, err = stream.CloseAndRecv()
	return err
}

func (r *run) readFile(id, path string) ([]byte, error) {
	stream, err := r.c.ReadFile(r.ctx(), &v1alpha2.ReadFileRequest{MachineId: id, Path: path})
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	for {
		msg, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return out.Bytes(), nil
		}
		if err != nil {
			return nil, err
		}
		out.Write(msg.GetChunk())
	}
}

func (r *run) listFiles(id, path string) ([]*v1alpha2.FileEntry, error) {
	stream, err := r.c.ListFiles(r.ctx(), &v1alpha2.ListFilesRequest{MachineId: id, Path: path})
	if err != nil {
		return nil, err
	}
	var out []*v1alpha2.FileEntry
	for {
		msg, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		out = append(out, msg.GetEntries()...)
	}
}

func (r *run) searchFiles(id, path, pattern string) ([]string, error) {
	stream, err := r.c.SearchFiles(r.ctx(), &v1alpha2.SearchFilesRequest{MachineId: id, Path: path, Pattern: pattern})
	if err != nil {
		return nil, err
	}
	var out []string
	for {
		msg, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		out = append(out, msg.GetMatches()...)
	}
}
