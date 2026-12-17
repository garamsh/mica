// Package ociimage writes an OCI image of one layer, a directory tree as it
// stands, as an OCI image layout in a tar file (an "oci-archive"): what the
// Talos system extension of the shim is shipped as (ADR 0154 item 5). Every
// entry is owned by root and dated by the caller, so the same tree gives the
// same image byte for byte.
package ociimage

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// The media types of the image's parts.
const (
	MediaTypeIndex    = "application/vnd.oci.image.index.v1+json"
	MediaTypeManifest = "application/vnd.oci.image.manifest.v1+json"
	MediaTypeConfig   = "application/vnd.oci.image.config.v1+json"
	MediaTypeLayer    = "application/vnd.oci.image.layer.v1.tar+gzip"
)

// RefNameAnnotation names an image in an image layout's index.
const RefNameAnnotation = "org.opencontainers.image.ref.name"

// Image is what to build.
type Image struct {
	// Root is the directory whose tree is the image's one layer.
	Root string
	// Ref is the name the layout's index gives the image, such as its version.
	Ref string
	// Created dates the image and every entry of its layer.
	Created time.Time
	// OS and Architecture are the platform the image is for.
	OS, Architecture string
}

// Descriptor names a blob by its media type, digest and size.
type Descriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type rootFS struct {
	Type    string   `json:"type"`
	DiffIDs []string `json:"diff_ids"`
}

type config struct {
	Created      string `json:"created"`
	Architecture string `json:"architecture"`
	OS           string `json:"os"`
	RootFS       rootFS `json:"rootfs"`
}

type manifest struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	Config        Descriptor   `json:"config"`
	Layers        []Descriptor `json:"layers"`
}

type index struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	Manifests     []Descriptor `json:"manifests"`
}

// Write builds img and writes its image layout as a tar to w, answering the
// manifest's descriptor.
func Write(w io.Writer, img Image) (Descriptor, error) {
	if img.Ref == "" || img.OS == "" || img.Architecture == "" {
		return Descriptor{}, fmt.Errorf("image: ref, os and architecture are all required")
	}
	layerTar, err := layer(img.Root, img.Created)
	if err != nil {
		return Descriptor{}, err
	}
	var gz bytes.Buffer
	zw, err := gzip.NewWriterLevel(&gz, gzip.BestCompression)
	if err != nil {
		return Descriptor{}, err
	}
	if _, err := zw.Write(layerTar); err != nil {
		return Descriptor{}, err
	}
	if err := zw.Close(); err != nil {
		return Descriptor{}, err
	}
	layerDesc := describe(MediaTypeLayer, gz.Bytes())
	cfg, err := json.Marshal(config{
		Created:      img.Created.UTC().Format(time.RFC3339),
		Architecture: img.Architecture,
		OS:           img.OS,
		RootFS:       rootFS{Type: "layers", DiffIDs: []string{digest(layerTar)}},
	})
	if err != nil {
		return Descriptor{}, err
	}
	cfgDesc := describe(MediaTypeConfig, cfg)
	man, err := json.Marshal(manifest{SchemaVersion: 2, MediaType: MediaTypeManifest, Config: cfgDesc, Layers: []Descriptor{layerDesc}})
	if err != nil {
		return Descriptor{}, err
	}
	manDesc := describe(MediaTypeManifest, man)
	manDesc.Annotations = map[string]string{RefNameAnnotation: img.Ref}
	idx, err := json.Marshal(index{SchemaVersion: 2, MediaType: MediaTypeIndex, Manifests: []Descriptor{manDesc}})
	if err != nil {
		return Descriptor{}, err
	}

	tw := tar.NewWriter(w)
	files := []struct {
		name string
		data []byte
	}{
		{"oci-layout", []byte(`{"imageLayoutVersion":"1.0.0"}`)},
		{"index.json", idx},
		{blobPath(manDesc), man},
		{blobPath(cfgDesc), cfg},
		{blobPath(layerDesc), gz.Bytes()},
	}
	for _, dir := range []string{"blobs/", "blobs/sha256/"} {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: dir, Mode: 0o755, ModTime: img.Created, Format: tar.FormatPAX}); err != nil {
			return Descriptor{}, err
		}
	}
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: f.name, Mode: 0o644, Size: int64(len(f.data)), ModTime: img.Created, Format: tar.FormatPAX}); err != nil {
			return Descriptor{}, err
		}
		if _, err := tw.Write(f.data); err != nil {
			return Descriptor{}, err
		}
	}
	if err := tw.Close(); err != nil {
		return Descriptor{}, err
	}
	manDesc.Annotations = nil
	return manDesc, nil
}

// layer tars the tree under root in lexical order, each entry owned by root
// and dated created. Only directories, regular files and symbolic links are
// taken; anything else is refused.
func layer(root string, created time.Time) ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == "." {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		hdr := &tar.Header{Name: filepath.ToSlash(rel), Mode: int64(info.Mode().Perm()), ModTime: created, Format: tar.FormatPAX}
		switch {
		case d.IsDir():
			hdr.Typeflag, hdr.Name = tar.TypeDir, hdr.Name+"/"
		case info.Mode().IsRegular():
			hdr.Typeflag, hdr.Size = tar.TypeReg, info.Size()
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			hdr.Typeflag, hdr.Linkname = tar.TypeSymlink, target
		default:
			return fmt.Errorf("image: %s is neither a directory, a regular file nor a symbolic link", path)
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeReg {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(tw, f)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("image layer from %s: %w", root, err)
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func describe(mediaType string, data []byte) Descriptor {
	return Descriptor{MediaType: mediaType, Digest: digest(data), Size: int64(len(data))}
}

func blobPath(d Descriptor) string {
	return "blobs/sha256/" + d.Digest[len("sha256:"):]
}
