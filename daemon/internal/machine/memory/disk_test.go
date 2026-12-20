package memory_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/daemon/internal/machine"
	"github.com/garamsh/mvmd/daemon/internal/machine/memory"
)

// extents is a machine.DiskExtents of fixed runs and a digest.
type extents struct {
	runs   []run
	digest string
}

type run struct {
	offset uint64
	data   []byte
}

func (e *extents) Next() (uint64, []byte, error) {
	if len(e.runs) == 0 {
		return 0, nil, io.EOF
	}
	r := e.runs[0]
	e.runs = e.runs[1:]
	return r.offset, r.data, nil
}

func (e *extents) Digest() string { return e.digest }

func hexSum(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// A disk made from a stream is held as the runs it was sent, not as its size, and reads back as
// the same runs with the digest of its whole size.
func TestDisk_CreateFromExtentsHoldsTheRunsNotTheSize(t *testing.T) {
	ctx := context.Background()
	d := memory.NewDisk()
	const size = 4096
	whole := make([]byte, size)
	copy(whole[100:], "head")
	copy(whole[3000:], "tail")

	digest, err := d.CreateFromExtents(ctx, machine.DiskEntry{ID: "d", SizeBytes: size}, &extents{
		runs:   []run{{100, []byte("head")}, {3000, []byte("tail")}},
		digest: hexSum(whole),
	})
	require.NoError(t, err)
	assert.Equal(t, hexSum(whole), digest)
	assert.Equal(t, whole, d.Bytes("/disks/d"))

	var read []run
	got, err := d.ReadExtents(ctx, "/disks/d", func(offset uint64, data []byte) error {
		read = append(read, run{offset, append([]byte(nil), data...)})
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, hexSum(whole), got, "the digest of the whole size")
	assert.Equal(t, []run{{100, []byte("head")}, {3000, []byte("tail")}}, read, "the runs alone, the zeros left out")
}

// A disk made with contents reads back as its contents, its size the entry's.
func TestDisk_CreateWithContentsReadsBackItsContentsAtItsSize(t *testing.T) {
	ctx := context.Background()
	d := memory.NewDisk()
	require.NoError(t, d.CreateWithContents(ctx, machine.DiskEntry{ID: "c", SizeBytes: 64}, []byte("contents")))

	whole := make([]byte, 64)
	copy(whole, "contents")
	assert.Equal(t, whole, d.Bytes("/disks/c"))
	got, err := d.ReadExtents(ctx, "/disks/c", func(uint64, []byte) error { return nil })
	require.NoError(t, err)
	assert.Equal(t, hexSum(whole), got)
}
