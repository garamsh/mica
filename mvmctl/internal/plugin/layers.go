package plugin

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"strings"
	"time"
)

// Split writes the entries of the builder's tar r to usr (those under usr/ and opt/) and etc (those
// under etc/), refusing an entry the diff did not keep, and ends etc with env as
// /etc/profile.d/<profile>, so a new shell of the workspace sees it (ADR 0122 item 4). It reports
// whether etc holds anything.
func Split(r io.Reader, keptPaths []string, env map[string]string, profile string, usr, etc io.Writer) (bool, error) {
	allowed := map[string]bool{}
	for _, p := range keptPaths {
		allowed[p] = true
	}
	tr := tar.NewReader(r)
	uw, ew := tar.NewWriter(usr), tar.NewWriter(etc)
	etcHolds, profileDir := false, false
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return false, fmt.Errorf("the builder's tar: %w", err)
		}
		name := strings.TrimSuffix(h.Name, "/")
		if !allowed[name] {
			return false, fmt.Errorf("the builder's tar holds %q, which the diff did not keep", h.Name)
		}
		if h.Typeflag == tar.TypeLink && !allowed[h.Linkname] {
			return false, fmt.Errorf("the builder's tar links %q to %q, which the diff did not keep", h.Name, h.Linkname)
		}
		w := uw
		if under(name, []string{"etc"}) {
			w, etcHolds = ew, true
			if h.Typeflag == tar.TypeLink {
				if !under(h.Linkname, []string{"etc"}) {
					return false, fmt.Errorf("the builder's tar links %q across layers to %q", h.Name, h.Linkname)
				}
			}
			profileDir = profileDir || name == "etc/profile.d"
		} else if h.Typeflag == tar.TypeLink && under(h.Linkname, []string{"etc"}) {
			return false, fmt.Errorf("the builder's tar links %q across layers to %q", h.Name, h.Linkname)
		}
		h.Name = name
		if h.Typeflag == tar.TypeDir {
			h.Name += "/"
		}
		if err := w.WriteHeader(h); err != nil {
			return false, err
		}
		if _, err := io.Copy(w, tr); err != nil {
			return false, err
		}
	}
	if len(env) > 0 {
		etcHolds = true
		if err := writeProfile(ew, env, profile, profileDir); err != nil {
			return false, err
		}
	}
	if err := uw.Close(); err != nil {
		return false, err
	}
	return etcHolds, ew.Close()
}

// writeProfile adds env to tw as a script of /etc/profile.d, making the directories above it when
// the tar does not hold them.
func writeProfile(tw *tar.Writer, env map[string]string, profile string, haveDir bool) error {
	var b bytes.Buffer
	b.WriteString("# The environment of a workspace plugin, from its Features' containerEnv.\n")
	if err := writeExports(&b, env); err != nil {
		return err
	}
	epoch := time.Unix(0, 0)
	if !haveDir {
		for _, d := range []string{"etc/", "etc/profile.d/"} {
			if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: d, Mode: 0o755, ModTime: epoch, Format: tar.FormatPAX}); err != nil {
				return err
			}
		}
	}
	h := &tar.Header{Typeflag: tar.TypeReg, Name: path.Join("etc/profile.d", profile), Mode: 0o644, Size: int64(b.Len()), ModTime: epoch, Format: tar.FormatPAX}
	if err := tw.WriteHeader(h); err != nil {
		return err
	}
	_, err := tw.Write(b.Bytes())
	return err
}

// MergeEnv is the Features' containerEnv merged in install order, a later Feature's value winning.
func MergeEnv(steps []Step) map[string]string {
	env := map[string]string{}
	for _, s := range steps {
		maps.Copy(env, s.Feature.Metadata.ContainerEnv)
	}
	return env
}

// MkfsArgs are mkfs.erofs's arguments for a tar on standard input, those of the image converter's
// one run (converter/crates/converter/src/mkfs.rs), so a plugin's layer is built as an image's is:
// fixed build time, file times kept, the given UUID.
func MkfsArgs(uuid, output string) []string {
	return []string{"--quiet", "-T0", "--mkfs-time", "--tar=f", "--aufs", "--ovlfs-strip=1", "-U" + uuid, output}
}

// LayerUUID is the filesystem UUID of the EROFS made from a tar whose SHA-256 is sum: its first
// sixteen bytes, marked as a version 4 UUID, so the same tar gives the same image.
func LayerUUID(sum [sha256.Size]byte) string {
	u := sum[:16]
	u[6] = u[6]&0x0f | 0x40
	u[8] = u[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

// Mkfs makes the EROFS output from the tar file input with the mkfs.erofs at program.
func Mkfs(ctx context.Context, program, input, output string) error {
	f, err := os.Open(input)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, program, MkfsArgs(LayerUUID([sha256.Size]byte(h.Sum(nil))), output)...)
	var stderr bytes.Buffer
	cmd.Stdin, cmd.Stderr = f, &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w: %s", program, err, tail(stderr.Bytes()))
	}
	return nil
}

// tail is the end of b, at most 4 KiB, as the converter keeps of mkfs.erofs's standard error.
func tail(b []byte) string {
	return strings.TrimSpace(string(b[max(0, len(b)-4096):]))
}
