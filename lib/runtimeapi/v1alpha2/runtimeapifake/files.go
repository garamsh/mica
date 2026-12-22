package runtimeapifake

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"path"
	"slices"
	"strings"

	"google.golang.org/grpc"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// guestFiles is a Machine's in-memory filesystem: the content of each regular file and the
// directories, by absolute clean path. The root directory is always there.
type guestFiles struct {
	files map[string][]byte
	dirs  map[string]bool
}

func newGuestFiles() *guestFiles {
	return &guestFiles{files: map[string][]byte{}, dirs: map[string]bool{"/": true}}
}

// chunkBytes is the size of the chunks a read sends, small enough that a file of a few KiB
// moves in more than one.
const chunkBytes = 1024

// entriesPerMessage is how many entries or matches one message of a listing or a search holds.
const entriesPerMessage = 64

// noOwnerID is the uid or gid chown reads as no change, which an owner may not name.
const noOwnerID = 4294967295

// fileDigest is a content digest as Patch file names one.
func fileDigest(content []byte) string {
	sum := sha256.Sum256(content)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// guestPath checks a guest path as runtime-api.md, Calling rules, says, and returns it cleaned.
// A path that names a file must have a component and no "..".
func guestPath(p string, namesFile bool) (string, error) {
	if !strings.HasPrefix(p, "/") {
		return "", invalid("the guest path " + p + " is not absolute")
	}
	if namesFile {
		if slices.Contains(strings.Split(p, "/"), "..") {
			return "", invalid("the guest path " + p + " has a \"..\" component")
		}
		if path.Clean(p) == "/" {
			return "", invalid("the guest path " + p + " names no file")
		}
	}
	return path.Clean(p), nil
}

// guest returns the filesystem of a Running Machine's root a call names: the guest's or a
// running container's. s.mu is held.
func (s *Server) guest(id, container string) (*guestFiles, error) {
	_, sc, err := s.runningGuest(id, container)
	if err != nil {
		return nil, err
	}
	return sc.files, nil
}

// checkOwner refuses an owner chown would read as no change, and one on a Machine that reports no
// entrypoint user. s.mu is held.
func (s *Server) checkOwner(id string, owner *v1alpha2.FileOwner) error {
	if owner == nil {
		return nil
	}
	if owner.GetUid() == noOwnerID || owner.GetGid() == noOwnerID {
		return invalid("the owner names 4294967295, which chown reads as no change")
	}
	if m, err := s.lookup(id); err == nil && m.pb.EntrypointUid == nil && m.pb.GetPod() == nil {
		return fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "Machine "+id+" reports no entrypoint user")
	}
	return nil
}

// put commits a file's whole content, creating the directories on its way.
func (g *guestFiles) put(p string, content []byte) error {
	if g.dirs[p] {
		return invalid(p + " is a directory")
	}
	for dir := path.Dir(p); ; dir = path.Dir(dir) {
		if _, isFile := g.files[dir]; isFile {
			return invalid(dir + " is not a directory")
		}
		if dir == "/" {
			break
		}
	}
	for dir := path.Dir(p); !g.dirs[dir]; dir = path.Dir(dir) {
		g.dirs[dir] = true
	}
	g.files[p] = content
	return nil
}

// ReadFile implements v1alpha2.RuntimeServiceServer.
func (s *Server) ReadFile(req *v1alpha2.ReadFileRequest, stream grpc.ServerStreamingServer[v1alpha2.ReadFileResponse]) error {
	p, err := guestPath(req.GetPath(), true)
	if err != nil {
		return err
	}
	s.mu.Lock()
	g, err := s.guest(req.GetMachineId(), req.GetContainer())
	var content []byte
	if err == nil {
		content, err = g.read(p)
	}
	s.mu.Unlock()
	if err != nil {
		return err
	}
	for len(content) > 0 {
		n := min(chunkBytes, len(content))
		if err := stream.Send(&v1alpha2.ReadFileResponse{Chunk: content[:n]}); err != nil {
			return err
		}
		content = content[n:]
	}
	return nil
}

func (g *guestFiles) read(p string) ([]byte, error) {
	content, ok := g.files[p]
	switch {
	case ok:
		return bytes.Clone(content), nil
	case g.dirs[p]:
		return nil, invalid(p + " is not a regular file")
	}
	return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "no file "+p)
}

// WriteFile implements v1alpha2.RuntimeServiceServer. The content is committed whole at the
// stream's clean end, and a stream that breaks leaves the old content.
func (s *Server) WriteFile(stream grpc.ClientStreamingServer[v1alpha2.WriteFileRequest, v1alpha2.WriteFileResponse]) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	start := first.GetStart()
	if start == nil {
		return invalid("the first message of a write names no file")
	}
	p, err := guestPath(start.GetPath(), true)
	if err != nil {
		return err
	}
	s.mu.Lock()
	_, err = s.guest(start.GetMachineId(), start.GetContainer())
	if err == nil {
		err = s.checkOwner(start.GetMachineId(), start.GetOwner())
	}
	s.mu.Unlock()
	if err != nil {
		return err
	}
	var content []byte
	for {
		msg, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if msg.GetStart() != nil {
			return invalid("a write names its file once")
		}
		content = append(content, msg.GetChunk()...)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	g, err := s.guest(start.GetMachineId(), start.GetContainer())
	if err != nil {
		return err
	}
	if err := g.put(p, content); err != nil {
		return err
	}
	return stream.SendAndClose(&v1alpha2.WriteFileResponse{})
}

// PatchFile implements v1alpha2.RuntimeServiceServer: a file at the expected digest is left as
// it is, one at the base digest gets the unified diff applied, and one at neither is a failed
// precondition.
func (s *Server) PatchFile(_ context.Context, req *v1alpha2.PatchFileRequest) (*v1alpha2.PatchFileResponse, error) {
	p, err := guestPath(req.GetPath(), true)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	g, err := s.guest(req.GetMachineId(), req.GetContainer())
	if err != nil {
		return nil, err
	}
	if err := s.checkOwner(req.GetMachineId(), req.GetOwner()); err != nil {
		return nil, err
	}
	current, err := g.read(p)
	if err != nil {
		return nil, err
	}
	switch fileDigest(current) {
	case req.GetExpectedDigest():
		return &v1alpha2.PatchFileResponse{}, nil
	case req.GetBaseDigest():
	default:
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, p+" is at neither the base nor the expected digest")
	}
	patched, err := applyUnifiedDiff(current, req.GetPatch())
	if err != nil {
		return nil, invalid("the patch: " + err.Error())
	}
	if fileDigest(patched) != req.GetExpectedDigest() {
		return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "the patched content of "+p+" is not at the expected digest")
	}
	g.files[p] = patched
	return &v1alpha2.PatchFileResponse{}, nil
}

// RemoveFile implements v1alpha2.RuntimeServiceServer: a file is removed, and a directory only
// when nothing is below it. A path that names nothing succeeds, and one below a file is refused, as
// a component that is no directory.
func (s *Server) RemoveFile(_ context.Context, req *v1alpha2.RemoveFileRequest) (*v1alpha2.RemoveFileResponse, error) {
	p, err := guestPath(req.GetPath(), true)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	g, err := s.guest(req.GetMachineId(), req.GetContainer())
	if err != nil {
		return nil, err
	}
	for dir := path.Dir(p); dir != "/"; dir = path.Dir(dir) {
		if _, isFile := g.files[dir]; isFile {
			return nil, invalid(dir + " is not a directory")
		}
	}
	switch {
	case g.dirs[p]:
		if len(g.under(p)) > 0 {
			return nil, fail(v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, p+" is a directory that is not empty")
		}
		delete(g.dirs, p)
	default:
		delete(g.files, p)
	}
	return &v1alpha2.RemoveFileResponse{}, nil
}

// ListFiles implements v1alpha2.RuntimeServiceServer.
func (s *Server) ListFiles(req *v1alpha2.ListFilesRequest, stream grpc.ServerStreamingServer[v1alpha2.ListFilesResponse]) error {
	dir, err := guestPath(req.GetPath(), false)
	if err != nil {
		return err
	}
	s.mu.Lock()
	g, err := s.guest(req.GetMachineId(), req.GetContainer())
	var entries []*v1alpha2.FileEntry
	if err == nil {
		err = g.directory(dir)
	}
	if err == nil {
		for _, p := range g.under(dir) {
			if path.Dir(p) != dir {
				continue
			}
			if content, isFile := g.files[p]; isFile {
				entries = append(entries, &v1alpha2.FileEntry{Path: p, Kind: v1alpha2.EntryKind_ENTRY_KIND_FILE, Size: uint64(len(content))})
			} else {
				entries = append(entries, &v1alpha2.FileEntry{Path: p, Kind: v1alpha2.EntryKind_ENTRY_KIND_DIRECTORY})
			}
		}
	}
	s.mu.Unlock()
	if err != nil {
		return err
	}
	for len(entries) > 0 {
		n := min(entriesPerMessage, len(entries))
		if err := stream.Send(&v1alpha2.ListFilesResponse{Entries: entries[:n]}); err != nil {
			return err
		}
		entries = entries[n:]
	}
	return nil
}

// SearchFiles implements v1alpha2.RuntimeServiceServer: the paths under the directory, files and
// directories, whose path relative to it matches the glob.
func (s *Server) SearchFiles(req *v1alpha2.SearchFilesRequest, stream grpc.ServerStreamingServer[v1alpha2.SearchFilesResponse]) error {
	dir, err := guestPath(req.GetPath(), false)
	if err != nil {
		return err
	}
	glob, err := compileGlob(req.GetPattern())
	if err != nil {
		return invalid("the pattern " + req.GetPattern() + ": " + err.Error())
	}
	s.mu.Lock()
	g, err := s.guest(req.GetMachineId(), req.GetContainer())
	var matches []string
	if err == nil {
		err = g.directory(dir)
	}
	if err == nil {
		for _, p := range g.under(dir) {
			if rel := strings.TrimPrefix(strings.TrimPrefix(p, dir), "/"); glob.MatchString(rel) {
				matches = append(matches, p)
			}
		}
	}
	s.mu.Unlock()
	if err != nil {
		return err
	}
	for len(matches) > 0 {
		n := min(entriesPerMessage, len(matches))
		if err := stream.Send(&v1alpha2.SearchFilesResponse{Matches: matches[:n]}); err != nil {
			return err
		}
		matches = matches[n:]
	}
	return nil
}

// directory refuses a path that names nothing, as not found, or no directory, as invalid.
func (g *guestFiles) directory(p string) error {
	if _, isFile := g.files[p]; isFile {
		return invalid(p + " is not a directory")
	}
	if !g.dirs[p] {
		return fail(v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "no directory "+p)
	}
	return nil
}

// under is every file and directory below dir, sorted.
func (g *guestFiles) under(dir string) []string {
	prefix := strings.TrimSuffix(dir, "/") + "/"
	var out []string
	for _, p := range slices.Concat(slices.Collect(maps.Keys(g.files)), slices.Collect(maps.Keys(g.dirs))) {
		if strings.HasPrefix(p, prefix) {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}
