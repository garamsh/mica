package snapshotstore

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// The media types of a snapshot (ADR 0118 item 8). The format's version is in
// ArtifactType: a store reads only the version it writes, and a later format is
// a new artifact type.
const (
	ArtifactType    = "application/vnd.garam.mvmd.snapshot.v1"
	ConfigMediaType = "application/vnd.garam.mvmd.snapshot.config.v1+json"
	// StateMediaType is a chunk of one of the Driver's state files, the
	// guest's memory among them.
	StateMediaType = "application/vnd.garam.mvmd.snapshot.state.chunk.v1"
	// DiskMediaType is a chunk of the root disk.
	DiskMediaType = "application/vnd.garam.mvmd.snapshot.disk.chunk.v1"

	manifestMediaType = "application/vnd.oci.image.manifest.v1+json"
	indexMediaType    = "application/vnd.oci.image.index.v1+json"
	layoutVersion     = "1.0.0"
)

// The annotations of a chunk: the file it is part of and where in it.
const (
	annotationFile   = "sh.garam.mvmd.snapshot.file"
	annotationOffset = "sh.garam.mvmd.snapshot.offset"
	// annotationRefName names a snapshot in the layout's index by its
	// identifier, as OCI Image Layout names a manifest.
	annotationRefName = "org.opencontainers.image.ref.name"
)

// ChunkBytes is the size of every chunk but a file's last. A chunk whose bytes
// are all zero is not stored: the file has a hole there.
const ChunkBytes = 4 << 20

// descriptor is an OCI content descriptor.
type descriptor struct {
	MediaType    string            `json:"mediaType"`
	Digest       string            `json:"digest"`
	Size         int64             `json:"size"`
	ArtifactType string            `json:"artifactType,omitempty"`
	Annotations  map[string]string `json:"annotations,omitempty"`
}

// manifest is an OCI image manifest carrying an artifact.
type manifest struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	ArtifactType  string       `json:"artifactType"`
	Config        descriptor   `json:"config"`
	Layers        []descriptor `json:"layers"`
}

// index is the OCI Image Layout's index.json.
type index struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	Manifests     []descriptor `json:"manifests"`
}

// digestOf returns the OCI digest of b.
func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// digestHex returns the hex of an OCI SHA-256 digest, or refuses anything
// else, so no digest leads a path out of the blobs directory.
func digestHex(digest string) (string, error) {
	h, ok := strings.CutPrefix(digest, "sha256:")
	if !ok || len(h) != sha256.Size*2 || strings.ToLower(h) != h {
		return "", fmt.Errorf("%q is not a sha256 digest", digest)
	}
	if _, err := hex.DecodeString(h); err != nil {
		return "", fmt.Errorf("%q is not a sha256 digest", digest)
	}
	return h, nil
}
