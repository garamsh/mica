package ociregistry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/garamsh/mica/daemon/internal/image"
)

// localLayer is the layer as the node's layer directory holds it, or nil when
// it is to be fetched (ADR 0241): the image's registry is one the directory
// is read for, and it is asked first, with the pull's
// credentials, whether the repository holds the blob: a manifest can name the
// digest of a layer the pull has no right to. What the file holds is checked as
// a fetched layer is.
func (r *Registry) localLayer(ctx context.Context, ref image.Reference, sources []source, desc ocispec.Descriptor) io.ReadCloser {
	registry, _, _ := strings.Cut(ref.Repository, "/")
	listed := slices.ContainsFunc(r.layerRegistries, func(name string) bool { return image.HostMatches(name, registry) })
	if r.layerDirectory == "" || !listed || !image.OtherSourcesAllowed(ctx) {
		return nil
	}
	path := filepath.Join(r.layerDirectory, "blobs", string(desc.Digest.Algorithm()), desc.Digest.Encoded())
	// Without O_NONBLOCK, opening a FIFO waits for a writer.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != desc.Size {
		slog.WarnContext(ctx, "a layer of the layer directory is not the blob the manifest names; fetching it", "path", path)
		_ = f.Close()
		return nil
	}
	if !originHolds(ctx, sources[len(sources)-1].repo, desc, isBlob) {
		_ = f.Close()
		return nil
	}
	return f
}

// fromNode marks a read of the layer directory that failed, as of a bad disk,
// with image.ErrNotFromRegistry, so that the layer is fetched instead.
type fromNode struct{ io.ReadCloser }

// Read implements io.Reader.
func (n fromNode) Read(p []byte) (int, error) {
	read, err := n.ReadCloser.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		err = fmt.Errorf("read the layer directory: %w: %w", err, image.ErrNotFromRegistry)
	}
	return read, err
}
