package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"

	"google.golang.org/grpc/status"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// fileChunkBytes is the size of a chunk a file write sends micad.
const fileChunkBytes = 64 << 10

// removeFileRelease is the release of the runtime API that added Remove file
// (runtime-api.md, RA-169).
const removeFileRelease = 4

// removeServed holds each handler's runtime whose micad was found to serve
// Remove file, so a removal reads its release once rather than at every
// call. One that later answers the call unsupported, as a micad rolled back
// does, is forgotten.
type removeServed struct {
	mu     sync.Mutex
	served map[v1alpha2.RuntimeServiceClient]bool
}

// serves answers whether runtime serves Remove file, reading its release
// while it is not known to.
func (r *removeServed) serves(ctx context.Context, runtime v1alpha2.RuntimeServiceClient) (uint32, bool, error) {
	r.mu.Lock()
	known := r.served[runtime]
	r.mu.Unlock()
	if known {
		return 0, true, nil
	}
	info, err := runtime.GetRuntimeInfo(ctx, &v1alpha2.GetRuntimeInfoRequest{})
	if err != nil {
		return 0, false, err
	}
	if info.GetRelease() < removeFileRelease {
		return info.GetRelease(), false, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.served == nil {
		r.served = map[v1alpha2.RuntimeServiceClient]bool{}
	}
	r.served[runtime] = true
	return info.GetRelease(), true, nil
}

// forget drops what is known of runtime.
func (r *removeServed) forget(runtime v1alpha2.RuntimeServiceClient) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.served, runtime)
}

// fileProblem writes the problem a runtime API failure of a file call
// answers: a path that names nothing is file-not-found.
func fileProblem(w http.ResponseWriter, t *callTarget, op string, err error) {
	writeRuntimeProblem(w, t.id, op+" "+string(t.path), err, nodeapi.ProblemFileNotFound)
}

// ownerOf answers the owner a write's query names, or nil for none.
func ownerOf(r *http.Request) (*v1alpha2.FileOwner, error) {
	raw := r.URL.Query().Get(nodeapi.QueryOwner)
	if raw == "" {
		return nil, nil
	}
	o, err := nodeapi.ParseOwner(raw)
	if err != nil {
		return nil, err
	}
	return &v1alpha2.FileOwner{Uid: o.UID, Gid: o.GID}, nil
}

// readFile answers the file's bytes, waking the VM first. The first chunk
// is read before the answer begins, so a file that cannot be read, or that
// changed by then, is answered as a problem; a failure after it, a change
// included, ends the answer short.
func (a *NodeAPI) readFile(w http.ResponseWriter, r *http.Request, t *callTarget) {
	if !ensureRunning(r.Context(), w, t.vm, t.id) {
		return
	}
	stream, err := t.runtime.ReadFile(r.Context(), &v1alpha2.ReadFileRequest{MachineId: t.machineID, Container: t.container, Path: string(t.path)})
	if err != nil {
		fileProblem(w, t, "read", err)
		return
	}
	first, err := stream.Recv()
	if v1alpha2.FileChanged(err) {
		detail := "read " + string(t.path) + ": " + status.Convert(err).Message()
		nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemFileChanged, detail, t.id), false)
		return
	}
	if err != nil && !errors.Is(err, io.EOF) {
		fileProblem(w, t, "read", err)
		return
	}
	w.Header().Set("Content-Type", nodeapi.FileContentType)
	w.WriteHeader(http.StatusOK)
	if errors.Is(err, io.EOF) {
		return
	}
	if _, err := w.Write(first.GetChunk()); err != nil {
		return
	}
	for {
		part, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			a.log.Warn("node API file read", "request_id", t.id, "error", err)
			panic(http.ErrAbortHandler)
		}
		if _, err := w.Write(part.GetChunk()); err != nil {
			return
		}
	}
}

// writeFile replaces the file with the request's body, whole, waking the VM
// first. A body above nodeapi.MaxFileBytes, or one that breaks off, writes
// nothing: micad keeps the old content when the stream does not end cleanly.
func (a *NodeAPI) writeFile(w http.ResponseWriter, r *http.Request, t *callTarget) {
	owner, err := ownerOf(r)
	if err != nil {
		nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemInvalidRequest, err.Error(), t.id), false)
		return
	}
	if r.ContentLength > nodeapi.MaxFileBytes {
		nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemFileTooLarge, "the body is above the largest a write takes", t.id), false)
		return
	}
	if !ensureRunning(r.Context(), w, t.vm, t.id) {
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stream, err := t.runtime.WriteFile(ctx)
	if err != nil {
		fileProblem(w, t, "write", err)
		return
	}
	start := &v1alpha2.WriteFileRequest{Part: &v1alpha2.WriteFileRequest_Start{Start: &v1alpha2.WriteFileStart{MachineId: t.machineID, Container: t.container, Path: string(t.path), Owner: owner}}}
	if err := stream.Send(start); err != nil {
		_, err = stream.CloseAndRecv()
		fileProblem(w, t, "write", err)
		return
	}
	body := http.MaxBytesReader(w, r.Body, nodeapi.MaxFileBytes)
	buf := make([]byte, fileChunkBytes)
	for {
		n, readErr := fillChunk(body, buf)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			// Only io.EOF ends the body cleanly: net/http answers
			// io.ErrUnexpectedEOF for a body cut short of its Content-Length
			// or its last chunk. Ending the call before the stream is closed
			// leaves the old content.
			cancel()
			if _, ok := errors.AsType[*http.MaxBytesError](readErr); ok {
				nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemFileTooLarge, "the body is above the largest a write takes", t.id), false)
				return
			}
			nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemInvalidRequest, "the body broke off: "+readErr.Error(), t.id), false)
			return
		}
		if n > 0 {
			chunk := &v1alpha2.WriteFileRequest{Part: &v1alpha2.WriteFileRequest_Chunk{Chunk: append([]byte(nil), buf[:n]...)}}
			if err := stream.Send(chunk); err != nil {
				_, err = stream.CloseAndRecv()
				fileProblem(w, t, "write", err)
				return
			}
		}
		if readErr != nil {
			break
		}
	}
	if _, err := stream.CloseAndRecv(); err != nil {
		fileProblem(w, t, "write", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// fillChunk reads r into buf until buf is full or r fails, answering the
// bytes read and r's own error: unlike io.ReadFull it never turns a clean
// io.EOF into io.ErrUnexpectedEOF, so the two stay apart.
func fillChunk(r io.Reader, buf []byte) (int, error) {
	n := 0
	for n < len(buf) {
		m, err := r.Read(buf[n:])
		n += m
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// patchFile applies a patch to the file, waking the VM first.
func (a *NodeAPI) patchFile(w http.ResponseWriter, r *http.Request, t *callTarget) {
	tooLarge := nodeapi.NewProblem(nodeapi.ProblemFileTooLarge, "the body is above the largest a patch takes", t.id)
	if r.ContentLength > nodeapi.MaxPatchBytes {
		nodeapi.WriteProblem(w, tooLarge, false)
		return
	}
	var req nodeapi.FilePatchRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, nodeapi.MaxPatchBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			nodeapi.WriteProblem(w, tooLarge, false)
			return
		}
		nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemInvalidRequest, "the body is not a file patch: "+err.Error(), t.id), false)
		return
	}
	if err := req.Validate(); err != nil {
		nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemInvalidRequest, err.Error(), t.id), false)
		return
	}
	if !ensureRunning(r.Context(), w, t.vm, t.id) {
		return
	}
	patch := &v1alpha2.PatchFileRequest{
		MachineId:      t.machineID,
		Container:      t.container,
		Path:           string(t.path),
		BaseDigest:     req.BaseDigest,
		ExpectedDigest: req.ExpectedDigest,
		Patch:          req.Patch,
	}
	if req.Owner != nil {
		patch.Owner = &v1alpha2.FileOwner{Uid: req.Owner.UID, Gid: req.Owner.GID}
	}
	if _, err := t.runtime.PatchFile(r.Context(), patch); err != nil {
		if v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED && machineRuns(r.Context(), t) {
			detail := "patch " + string(t.path) + ": " + status.Convert(err).Message()
			nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemFileConflict, detail, t.id), false)
			return
		}
		fileProblem(w, t, "patch", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// removeFile removes the file, or the directory when it is empty, waking the
// VM first. A path that names nothing is the success a repeat answers. A
// handler whose micad serves a release before the call is answered
// runtime-failed, without waking the VM. A removal micad refuses is
// sandbox-not-running when the VM no longer runs, and file-not-removable
// otherwise.
func (a *NodeAPI) removeFile(w http.ResponseWriter, r *http.Request, t *callTarget) {
	release, served, err := a.removes.serves(r.Context(), t.runtime)
	if err != nil {
		writeRuntimeProblem(w, t.id, "read runtime info", err, nodeapi.ProblemRuntimeFailed)
		return
	}
	if !served {
		detail := fmt.Sprintf("the handler's micad serves release %d of the runtime API, and removing a file needs release %d", release, removeFileRelease)
		nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemRuntimeFailed, detail, t.id), false)
		return
	}
	if !ensureRunning(r.Context(), w, t.vm, t.id) {
		return
	}
	_, err = t.runtime.RemoveFile(r.Context(), &v1alpha2.RemoveFileRequest{MachineId: t.machineID, Container: t.container, Path: string(t.path)})
	if v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_UNSUPPORTED {
		a.removes.forget(t.runtime)
	}
	if v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED && !machineRuns(r.Context(), t) {
		writeRuntimeProblem(w, t.id, "remove "+string(t.path), err, nodeapi.ProblemFileNotFound)
		return
	}
	if v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED {
		detail := "remove " + string(t.path) + ": " + status.Convert(err).Message()
		nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemFileNotRemovable, detail, t.id), false)
		return
	}
	if err != nil {
		fileProblem(w, t, "remove", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// machineRuns answers whether t's Machine runs, as micad answers it; one
// that cannot be inspected counts as running, so the refusal stands as the
// guest's.
func machineRuns(ctx context.Context, t *callTarget) bool {
	resp, err := t.runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: t.machineID})
	return err != nil || resp.GetMachine().GetState() == v1alpha2.MachineState_MACHINE_STATE_RUNNING
}

// entryKinds maps the runtime API's entry kinds to the node API's.
var entryKinds = map[v1alpha2.EntryKind]nodeapi.EntryKind{
	v1alpha2.EntryKind_ENTRY_KIND_FILE:      nodeapi.EntryFile,
	v1alpha2.EntryKind_ENTRY_KIND_DIRECTORY: nodeapi.EntryDirectory,
	v1alpha2.EntryKind_ENTRY_KIND_SYMLINK:   nodeapi.EntrySymlink,
}

// listFiles answers a directory's entries, waking the VM first.
func (a *NodeAPI) listFiles(w http.ResponseWriter, r *http.Request, t *callTarget) {
	if !ensureRunning(r.Context(), w, t.vm, t.id) {
		return
	}
	stream, err := t.runtime.ListFiles(r.Context(), &v1alpha2.ListFilesRequest{MachineId: t.machineID, Container: t.container, Path: string(t.path)})
	if err != nil {
		fileProblem(w, t, "list", err)
		return
	}
	out := nodeapi.FileListResponse{Entries: []nodeapi.FileEntry{}}
	for {
		part, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			fileProblem(w, t, "list", err)
			return
		}
		for _, e := range part.GetEntries() {
			kind, ok := entryKinds[e.GetKind()]
			if !ok {
				kind = nodeapi.EntryOther
			}
			out.Entries = append(out.Entries, nodeapi.FileEntry{Path: e.GetPath(), Kind: kind, Size: e.GetSize()})
		}
	}
	writeJSON(w, out)
}

// searchFiles answers the paths under a directory that match a glob, waking
// the VM first.
func (a *NodeAPI) searchFiles(w http.ResponseWriter, r *http.Request, t *callTarget) {
	pattern := r.URL.Query().Get(nodeapi.QueryPattern)
	if pattern == "" {
		nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemInvalidRequest, "pattern is required", t.id), false)
		return
	}
	if !ensureRunning(r.Context(), w, t.vm, t.id) {
		return
	}
	stream, err := t.runtime.SearchFiles(r.Context(), &v1alpha2.SearchFilesRequest{MachineId: t.machineID, Container: t.container, Path: string(t.path), Pattern: pattern})
	if err != nil {
		fileProblem(w, t, "search", err)
		return
	}
	out := nodeapi.FileSearchResponse{Matches: []string{}}
	for {
		part, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			fileProblem(w, t, "search", err)
			return
		}
		out.Matches = append(out.Matches, part.GetMatches()...)
	}
	writeJSON(w, out)
}
