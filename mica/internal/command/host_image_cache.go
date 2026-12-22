package command

import (
	"context"
	"fmt"
	"io"

	"github.com/spf13/pflag"

	"github.com/garamsh/mvmd/mvmctl/internal/hostcheck/linux"
	"github.com/garamsh/mvmd/mvmctl/internal/imagecache"
	"github.com/garamsh/mvmd/mvmctl/internal/system"
)

// hostImageCache is host image-cache: the image cache of the packages' state directory on an ext4
// with the verity feature in a file, where the host's own file system takes no fs-verity
// (ADR 0087 item 1).
func hostImageCache(fs *pflag.FlagSet) runner {
	sizeGiB := fs.Int64("size-gib", 64, "the size of the file system, in GiB, made sparse so that the host's file system holds only what is written to it; at least 8")
	return func(args []string, stdout, _ io.Writer) error {
		if err := positional(args, 0); err != nil {
			return err
		}
		h := imagecache.Host{Root: "/", Kernel: linux.Kernel{}, Commands: system.Exec{}}
		said, err := h.Ensure(context.Background(), *sizeGiB<<30)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, said)
		return err
	}
}
