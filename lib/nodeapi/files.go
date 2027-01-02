package nodeapi

import (
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// QueryPath is the query parameter a file call names its guest path in.
const QueryPath = "path"

// QueryPattern is the query parameter a search names its glob in.
const QueryPattern = "pattern"

// PropertyPath is the action property a file call is authorized with: the
// guest path it acts on (ADR 0125 item 6).
const PropertyPath = "path"

// GuestPath is a path in a Sandbox's VM, absolute and clean: a call that
// takes one has parsed it at the boundary.
type GuestPath string

// ParseGuestPath answers p as a guest path, refusing one that is empty, not
// absolute, or not in its clean form (a ".." or "." component, a doubled or
// trailing "/"), and one holding a NUL byte.
func ParseGuestPath(p string) (GuestPath, error) {
	switch {
	case p == "":
		return "", fmt.Errorf("path is required")
	case p[0] != '/':
		return "", fmt.Errorf("path %q is not absolute", p)
	case strings.IndexByte(p, 0) >= 0:
		return "", fmt.Errorf("path holds a NUL byte")
	case path.Clean(p) != p:
		return "", fmt.Errorf("path %q is not clean; it would be %q", p, path.Clean(p))
	}
	return GuestPath(p), nil
}

// ParseFilePath answers p as the path of a file to read, write, patch or
// remove: a guest path that names more than the root.
func ParseFilePath(p string) (GuestPath, error) {
	g, err := ParseGuestPath(p)
	if err != nil {
		return "", err
	}
	if g == "/" {
		return "", fmt.Errorf("path / names no file")
	}
	return g, nil
}

// FileContentType is the media type of a file read's answer and a file
// write's body: the file's bytes, whole.
const FileContentType = "application/octet-stream"

// MaxFileBytes bounds a file write's body.
const MaxFileBytes = 1 << 30

// MaxPatchBytes bounds a file patch's body.
const MaxPatchBytes = 8 << 20

// QueryOwner is the optional query parameter of a write and a patch that
// names the owner and group of the file written, as "uid:gid".
const QueryOwner = "owner"

// Owner is the owner and group a written file is given.
type Owner struct {
	UID uint32 `json:"uid"`
	GID uint32 `json:"gid"`
}

// noChangeID is the id chown reads as "no change", which names no owner.
const noChangeID = 1<<32 - 1

// Validate refuses an owner whose uid or gid is 4294967295, which chown
// reads as "no change".
func (o Owner) Validate() error {
	if o.UID == noChangeID || o.GID == noChangeID {
		return fmt.Errorf("owner %d:%d names no owner", o.UID, o.GID)
	}
	return nil
}

// ParseOwner answers "uid:gid" as an owner.
func ParseOwner(s string) (Owner, error) {
	uid, gid, ok := strings.Cut(s, ":")
	u, uerr := strconv.ParseUint(uid, 10, 32)
	g, gerr := strconv.ParseUint(gid, 10, 32)
	if !ok || uerr != nil || gerr != nil {
		return Owner{}, fmt.Errorf("owner %q is not uid:gid", s)
	}
	o := Owner{UID: uint32(u), GID: uint32(g)}
	return o, o.Validate()
}

// digest is a content digest as a patch names one.
var digest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// FilePatchRequest is a file patch's body: the patch applies to the file at
// BaseDigest and must leave it at ExpectedDigest. A file already at
// ExpectedDigest is left as it is.
type FilePatchRequest struct {
	BaseDigest     string `json:"baseDigest"`
	ExpectedDigest string `json:"expectedDigest"`
	// Patch is the Guest Agent's patch, base64 in JSON.
	Patch []byte `json:"patch"`
	// Owner is the owner and group the patched file is given; absent keeps
	// the file's.
	Owner *Owner `json:"owner,omitempty"`
}

// Validate refuses a patch whose digests are not "sha256:" and 64 lowercase
// hexadecimal digits, one with no patch, and one whose owner names none.
func (r FilePatchRequest) Validate() error {
	if !digest.MatchString(r.BaseDigest) {
		return fmt.Errorf("baseDigest %q is not sha256:<64 hex>", r.BaseDigest)
	}
	if !digest.MatchString(r.ExpectedDigest) {
		return fmt.Errorf("expectedDigest %q is not sha256:<64 hex>", r.ExpectedDigest)
	}
	if len(r.Patch) == 0 {
		return fmt.Errorf("patch is required")
	}
	if r.Owner != nil {
		return r.Owner.Validate()
	}
	return nil
}

// EntryKind is what a listed path is.
type EntryKind string

// The kinds a listing names.
const (
	EntryFile      EntryKind = "file"
	EntryDirectory EntryKind = "directory"
	EntrySymlink   EntryKind = "symlink"
	EntryOther     EntryKind = "other"
)

// FileEntry is one entry of a listing.
type FileEntry struct {
	Path string    `json:"path"`
	Kind EntryKind `json:"kind"`
	Size uint64    `json:"size"`
}

// FileListResponse answers a listing: the directory's entries, in the order
// the guest gave them.
type FileListResponse struct {
	Entries []FileEntry `json:"entries"`
}

// FileSearchResponse answers a search: the paths under the directory that
// match the glob, relative to it.
type FileSearchResponse struct {
	Matches []string `json:"matches"`
}
