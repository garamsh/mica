package snapshotstore

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// The media types of a snapshot (ADR 0118 item 8). The format's version is in
// ArtifactType: a later format is a new artifact type, and a store reads the
// formats in readFormats.
const (
	ArtifactType    = "application/vnd.garam.mica.snapshot.v1"
	ConfigMediaType = "application/vnd.garam.mica.snapshot.config.v1+json"
	// StateMediaType is a chunk of one of the Driver's state files, the
	// guest's memory among them.
	StateMediaType = "application/vnd.garam.mica.snapshot.state.chunk.v1"
	// DiskMediaType is a chunk of the root disk.
	DiskMediaType = "application/vnd.garam.mica.snapshot.disk.chunk.v1"

	manifestMediaType = "application/vnd.oci.image.manifest.v1+json"
	indexMediaType    = "application/vnd.oci.image.index.v1+json"
	layoutVersion     = "1.0.0"
)

// format is one version of the snapshot format: the artifact type of its
// manifest, the media type of its config and the form of the record in it.
type format struct {
	artifactType    string
	configMediaType string
	recordVersion   int
}

// readFormats are the formats a store reads: the one it writes, and the one the
// previous minor release wrote (ADR 0188 item 7), so a node upgraded one minor
// restores what it held before. A change of format adds its predecessor here
// beside a fixture of it in testdata, named by the format, and drops the entry
// two minor releases old. The releases v0.1.x wrote the same record under the
// project's old name, which no store reads (ADR 0212 item 3).
var readFormats = []format{
	{artifactType: ArtifactType, configMediaType: ConfigMediaType, recordVersion: recordVersion},
}

// formatOf returns the format of a manifest, or refuses one this store does
// not read, naming those it does.
func formatOf(m manifest) (format, error) {
	for _, f := range readFormats {
		if m.ArtifactType == f.artifactType && m.Config.MediaType == f.configMediaType {
			return f, nil
		}
	}
	read := make([]string, 0, len(readFormats))
	for _, f := range readFormats {
		read = append(read, f.artifactType)
	}
	return format{}, fmt.Errorf("the manifest is of artifact type %q with a config of %q, this store reads %s", m.ArtifactType, m.Config.MediaType, strings.Join(read, ", "))
}

// The annotations of a chunk: the file it is part of and where in it.
const (
	annotationFile   = "sh.garam.mica.snapshot.file"
	annotationOffset = "sh.garam.mica.snapshot.offset"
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
