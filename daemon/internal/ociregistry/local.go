package ociregistry

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/garamsh/mica/daemon/internal/image"
)

// localLayer is the layer as the node's layer directory holds it, or nil when
// it is to be fetched (ADR 0237). The registry is asked first, with the pull's
// credentials, whether the repository holds the blob: a manifest can name the
// digest of a layer the pull has no right to. What the file holds is checked as
// a fetched layer is.
func (r *Registry) localLayer(ctx context.Context, sources []source, desc ocispec.Descriptor) io.ReadCloser {
	if r.layerDirectory == "" || !image.OtherSourcesAllowed(ctx) {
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
	held, err := sources[len(sources)-1].repo.Blobs().Exists(ctx, desc)
	if err != nil || !held {
		_ = f.Close()
		return nil
	}
	return f
}
