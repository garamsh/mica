// Command mica-ociimage writes the directory tree <root> as an OCI image of one
// layer for linux/<arch>, in an OCI image layout tar at <out> whose index
// names the image <ref>; every entry is dated SOURCE_DATE_EPOCH, which the
// environment must set. packaging/talos/build.sh runs it to ship the shim's
// Talos system extension (ADR 0154 item 5). It prints the manifest's digest.
//
// Usage: mica-ociimage <root> <ref> <arch> <out>
package main

import (
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/garamsh/mica/tooling/packages/internal/ociimage"
)

func main() {
	if len(os.Args) != 5 {
		fmt.Fprintln(os.Stderr, "usage: mica-ociimage <root> <ref> <arch> <out>")
		os.Exit(2)
	}
	if err := run(os.Args[1], os.Args[2], os.Args[3], os.Args[4]); err != nil {
		fmt.Fprintln(os.Stderr, "mica-ociimage:", err)
		os.Exit(1)
	}
}

func run(root, ref, arch, out string) error {
	epoch, err := strconv.ParseInt(os.Getenv("SOURCE_DATE_EPOCH"), 10, 64)
	if err != nil {
		return fmt.Errorf("SOURCE_DATE_EPOCH: %w", err)
	}
	f, err := os.Create(out)
	if err != nil {
		return err
	}
	desc, err := ociimage.Write(f, ociimage.Image{Root: root, Ref: ref, Created: time.Unix(epoch, 0).UTC(), OS: "linux", Architecture: arch})
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(out)
		return err
	}
	fmt.Printf("mica-ociimage: %s: %s %s for linux/%s\n", out, ref, desc.Digest, arch)
	return nil
}
