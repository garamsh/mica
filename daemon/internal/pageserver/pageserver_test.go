package pageserver

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/daemon/internal/machine"
)

const page = 4 << 10

// chunkFile writes content as a chunk file in dir, named by its digest.
func chunkFile(t *testing.T, dir string, off int64, content []byte) Chunk {
	t.Helper()
	sum := sha256.Sum256(content)
	h := hex.EncodeToString(sum[:])
	path := filepath.Join(dir, h)
	require.NoError(t, os.WriteFile(path, content, 0o444))
	return Chunk{Offset: off, Size: int64(len(content)), SHA256: h, Path: path}
}

func filled(n int, b byte) []byte { return bytes.Repeat([]byte{b}, n) }

func TestMemory_ReadsChunksAndZerosWhereNoneIsStored(t *testing.T) {
	dir := t.TempDir()
	a := chunkFile(t, dir, 0, filled(2*page, 'a'))
	b := chunkFile(t, dir, 3*page, filled(page, 'b'))
	m, err := NewMemory(5*page, []Chunk{a, b})
	require.NoError(t, err)
	defer m.Close()

	p := make([]byte, page)
	zero, err := m.Page(page, p)
	require.NoError(t, err)
	assert.False(t, zero)
	assert.Equal(t, filled(page, 'a'), p)

	zero, err = m.Page(2*page, p)
	require.NoError(t, err)
	assert.True(t, zero, "a page no chunk covers is the zero page")
	assert.Equal(t, make([]byte, page), p)

	two := make([]byte, 2*page)
	zero, err = m.Page(2*page, two)
	require.NoError(t, err)
	assert.False(t, zero)
	assert.Equal(t, append(make([]byte, page), filled(page, 'b')...), two, "a page across a hole and a chunk")

	_, err = m.Page(5*page, p)
	assert.Error(t, err, "past the file")
}

func TestMemory_RefusesADamagedChunkAndReadsNoneUntouched(t *testing.T) {
	dir := t.TempDir()
	good := chunkFile(t, dir, 0, filled(page, 'g'))
	bad := chunkFile(t, dir, page, filled(page, 'x'))
	require.NoError(t, os.Chmod(bad.Path, 0o644))
	require.NoError(t, os.WriteFile(bad.Path, filled(page, 'y'), 0o644))
	gone := Chunk{Offset: 2 * page, Size: page, SHA256: good.SHA256, Path: filepath.Join(dir, "absent")}
	m, err := NewMemory(3*page, []Chunk{good, bad, gone})
	require.NoError(t, err, "no chunk is opened before a fault reaches it")
	defer m.Close()

	p := make([]byte, page)
	_, err = m.Page(0, p)
	require.NoError(t, err)
	_, err = m.Page(page, p)
	assert.ErrorContains(t, err, "does not match its digest")
	_, err = m.Page(2*page, p)
	assert.ErrorContains(t, err, "open chunk")
}

func TestNewMemory_RefusesChunksOutOfOrderOrOutside(t *testing.T) {
	dir := t.TempDir()
	a := chunkFile(t, dir, page, filled(page, 'a'))
	b := chunkFile(t, dir, 0, filled(page, 'b'))
	for name, chunks := range map[string][]Chunk{
		"out of order": {a, b},
		"past the end": {{Offset: 2 * page, Size: page, SHA256: a.SHA256, Path: a.Path}},
		"not a digest": {{Offset: 0, Size: page, SHA256: "sha256:x", Path: a.Path}},
		"no file":      {{Offset: 0, Size: page, SHA256: a.SHA256}},
	} {
		_, err := NewMemory(2*page, chunks)
		assert.Error(t, err, name)
	}
	_, err := NewMemory(0, nil)
	assert.Error(t, err)
}

func TestLoadIndex_FindsEachChunkByItsDigest(t *testing.T) {
	stored, served := t.TempDir(), t.TempDir()
	c := chunkFile(t, served, page, filled(page, 'c'))
	raw, err := json.Marshal(machine.StateIndex{SizeBytes: 2 * page, Chunks: []machine.StateChunk{
		{Offset: page, SizeBytes: page, SHA256: c.SHA256, Path: filepath.Join(stored, "host-path")},
	}})
	require.NoError(t, err)
	index := filepath.Join(stored, "memory.chunks")
	require.NoError(t, os.WriteFile(index, raw, 0o444))

	m, err := LoadIndex(index, served)
	require.NoError(t, err)
	defer m.Close()
	assert.Equal(t, int64(2*page), m.Size())
	p := make([]byte, page)
	_, err = m.Page(page, p)
	require.NoError(t, err)
	assert.Equal(t, filled(page, 'c'), p, "the chunk is read from the served directory, not the host path")
}

func TestParseRegions(t *testing.T) {
	regions, err := ParseRegions([]byte(`[{"base_host_virt_addr":1048576,"size":8192,"offset":0,"page_size":4096,"page_size_kib":4096},
		{"base_host_virt_addr":4194304,"size":2097152,"offset":8192,"page_size_kib":4096}]`), 8192+2097152)
	require.NoError(t, err)
	assert.Equal(t, []Region{{Base: 1 << 20, Size: 8192, Offset: 0, PageSize: page}, {Base: 4 << 20, Size: 2 << 20, Offset: 8192, PageSize: page}}, regions,
		"page_size_kib is in bytes, as v1.17.0 sends it")

	for name, raw := range map[string]string{
		"no region":       `[]`,
		"misaligned":      `[{"base_host_virt_addr":4097,"size":4096,"offset":0,"page_size":4096}]`,
		"small page":      `[{"base_host_virt_addr":0,"size":4096,"offset":0,"page_size":512}]`,
		"past the file":   `[{"base_host_virt_addr":0,"size":8192,"offset":4096,"page_size":4096}]`,
		"wraps":           `[{"base_host_virt_addr":18446744073709547520,"size":8192,"offset":0,"page_size":4096}]`,
		"not json at all": `{`,
	} {
		_, err := ParseRegions([]byte(raw), 8192)
		assert.Error(t, err, name)
	}
}

// fakeFaults replays events and records what each was answered with.
type fakeFaults struct {
	events []Event
	copied map[uint64][]byte
	zeroed map[uint64]uint64
}

func (f *fakeFaults) Next() (Event, error) {
	if len(f.events) == 0 {
		return Event{}, os.ErrClosed
	}
	ev := f.events[0]
	f.events = f.events[1:]
	return ev, nil
}

func (f *fakeFaults) Copy(dst uint64, src []byte) error {
	f.copied[dst] = bytes.Clone(src)
	return nil
}

func (f *fakeFaults) Zero(dst, length uint64) error {
	f.zeroed[dst] = length
	return nil
}

func TestServe_AnswersEachFaultWithItsWholePage(t *testing.T) {
	dir := t.TempDir()
	mem, err := NewMemory(4*page, []Chunk{chunkFile(t, dir, page, filled(page, 'm')), chunkFile(t, dir, 3*page, filled(page, 'n'))})
	require.NoError(t, err)
	defer mem.Close()
	// Two regions: the first maps the file's first two pages, the second its
	// last two at another address.
	regions := []Region{{Base: 0x10000, Size: 2 * page, Offset: 0, PageSize: page}, {Base: 0x40000, Size: 2 * page, Offset: 2 * page, PageSize: page}}
	f := &fakeFaults{
		events: []Event{
			{Kind: PageFault, Addr: 0x10000 + page + 17},
			{Kind: PageFault, Addr: 0x10000},
			{Kind: Other},
			{Kind: PageFault, Addr: 0x40000 + page},
			{Kind: Remove, Addr: 0x40000 + page, End: 0x40000 + 2*page},
			{Kind: PageFault, Addr: 0x40000 + page + 8},
		},
		copied: map[uint64][]byte{}, zeroed: map[uint64]uint64{},
	}
	err = Serve(f, mem, regions)
	require.ErrorIs(t, err, os.ErrClosed, "Serve returns what ended Next")
	assert.Equal(t, map[uint64][]byte{0x10000 + page: filled(page, 'm'), 0x40000 + page: filled(page, 'n')}, f.copied)
	assert.Equal(t, map[uint64]uint64{0x10000: page, 0x40000 + page: page}, f.zeroed,
		"a hole is the zero page, and so is a range the VMM removed, not the snapshot's again")
}

func TestServe_StopsAtAFaultItCannotAnswer(t *testing.T) {
	dir := t.TempDir()
	bad := chunkFile(t, dir, 0, filled(page, 'b'))
	bad.SHA256 = hex.EncodeToString(make([]byte, sha256.Size))
	mem, err := NewMemory(page, []Chunk{bad})
	require.NoError(t, err)
	defer mem.Close()
	regions := []Region{{Base: 0x10000, Size: page, PageSize: page}}

	f := &fakeFaults{events: []Event{{Kind: PageFault, Addr: 0x90000}}, copied: map[uint64][]byte{}, zeroed: map[uint64]uint64{}}
	assert.ErrorIs(t, Serve(f, mem, regions), errNoRegion)

	f.events = []Event{{Kind: PageFault, Addr: 0x10000}}
	err = Serve(f, mem, regions)
	require.Error(t, err)
	assert.False(t, errors.Is(err, io.EOF))
	assert.ErrorContains(t, err, "does not match its digest", "a damaged chunk reaches no guest")
	assert.Empty(t, f.copied)
	assert.Empty(t, f.zeroed)
}
