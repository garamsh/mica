package computerfake

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/computer/v1alpha1/internal/baseapi"
)

// base are the capabilities whose calls are those of the node API, version v1.
var base = []string{
	computerapi.CapabilityExec, computerapi.CapabilityTerminal, computerapi.CapabilityFiles, computerapi.CapabilityPorts,
	computerapi.CapabilitySleep,
}

// call is an exec or a terminal that runs.
type call struct {
	caller Caller
	prog   *program
}

type file struct {
	dir  bool
	data []byte
}

func (c *Computer) baseRoutes(handle func(string, computerapi.Action, func(http.ResponseWriter, *http.Request, Caller))) {
	has := func(name string) bool { return !slices.Contains(c.opts.Without, name) }
	if has("sleep/v1") {
		handle("POST /wake", "sandbox.wake", func(w http.ResponseWriter, _ *http.Request, _ Caller) {
			c.locked(c.wake)
			writeJSON(w, map[string]string{"state": "Running"})
		})
		handle("POST /pause", "sandbox.pause", func(w http.ResponseWriter, _ *http.Request, _ Caller) {
			c.locked(c.sleep)
			writeJSON(w, map[string]string{"state": "Paused"})
		})
	}
	if has("exec/v1") {
		handle("POST /exec", "sandbox.exec", c.exec)
	}
	if has("terminal/v1") {
		handle("POST /terminal", "sandbox.terminal", c.terminal)
	}
	if has("files/v1") {
		c.fileRoutes(handle)
	}
	if has("ports/v1") {
		c.portRoutes(handle)
	}
}

func (c *Computer) locked(f func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f()
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func invalidRequest(w http.ResponseWriter, detail string) {
	refuseHTTP(w, http.StatusBadRequest, "invalid-request", detail)
}

// isPerson answers what a base call of caller counts as while the computer is halted.
func (c *Computer) isPerson(caller Caller) bool {
	return caller.Actor == "" && c.ask(Ask{Caller: caller, Action: computerapi.ActionRoleAssume, Role: person}) == Allow
}

// callsOfPeople answers which of the running calls are a person's, for a halt of the computer.
func (c *Computer) callsOfPeople(req *computerv1alpha1.ControlRequest) map[*call]bool {
	if req.GetHalt().GetScope() != computerv1alpha1.Scope_SCOPE_COMPUTER {
		return nil
	}
	c.mu.Lock()
	running := slices.Collect(maps.Keys(c.calls))
	c.mu.Unlock()
	people := map[*call]bool{}
	for _, call := range running {
		people[call] = c.isPerson(call.caller)
	}
	return people
}

// running is a call and what it printed that was not sent.
type running struct {
	call
	c     *Computer
	out   []piece
	ended *computerv1alpha1.ProcessEnd
}

// begin starts a command for a base call, or answers that the halt refuses it.
func (c *Computer) begin(w http.ResponseWriter, caller Caller, tty bool, req baseapi.Exec) *running {
	asPerson := c.isPerson(caller)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.haltedBy != 0 && !asPerson {
		refuseHTTP(w, http.StatusConflict, computerapi.ProblemHalted, "the computer is halted")
		return nil
	}
	c.wake()
	r := &running{c: c, call: call{caller: caller}}
	r.prog = &program{
		tty: tty,
		write: func(output computerv1alpha1.Output, data []byte) {
			r.out = append(r.out, piece{output: output, data: data})
			c.changed.Broadcast()
		},
		done: func(end *computerv1alpha1.ProcessEnd) {
			r.ended = end
			delete(c.calls, &r.call)
			c.changed.Broadcast()
		},
	}
	c.calls[&r.call] = struct{}{}
	r.prog.start(req.Command, req.Env)
	return r
}

// relay sends what the command prints until it ends, and ends it when the client goes.
func (r *running) relay(ctx context.Context, w http.ResponseWriter, event func(piece) baseapi.Event) {
	c := r.c
	stop := context.AfterFunc(ctx, func() { c.locked(c.changed.Broadcast) })
	defer stop()
	w.Header().Set("Content-Type", baseapi.StreamContentType)
	w.WriteHeader(http.StatusOK)
	flush := func() {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	flush()
	enc := json.NewEncoder(w)
	for {
		c.mu.Lock()
		for len(r.out) == 0 && r.ended == nil && ctx.Err() == nil {
			c.changed.Wait()
		}
		if ctx.Err() != nil {
			r.prog.signal(sigKill)
			c.mu.Unlock()
			return
		}
		out, ended := r.out, r.ended
		r.out = nil
		c.mu.Unlock()
		for _, p := range out {
			_ = enc.Encode(event(p))
		}
		if ended != nil {
			_ = enc.Encode(baseapi.Event{Exit: &baseapi.Exit{Code: ended.GetCode(), Signal: ended.GetSignal(), Reason: ended.GetReason()}})
			return
		}
		flush()
	}
}

func decodeStrict(r io.Reader, v any) error {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

func (c *Computer) exec(w http.ResponseWriter, r *http.Request, caller Caller) {
	var req baseapi.Exec
	if err := decodeStrict(r.Body, &req); err != nil {
		invalidRequest(w, err.Error())
		return
	}
	if len(req.Command) == 0 || req.Command[0] == "" {
		invalidRequest(w, "command is required")
		return
	}
	run := c.begin(w, caller, false, req)
	if run == nil {
		return
	}
	c.locked(run.prog.eof)
	if req.TimeoutSeconds > 0 {
		t := time.AfterFunc(time.Duration(req.TimeoutSeconds)*time.Second, func() {
			c.locked(func() { run.prog.signal(sigKill) })
		})
		defer t.Stop()
	}
	run.relay(r.Context(), w, func(p piece) baseapi.Event {
		stream := "stdout"
		if p.output == computerv1alpha1.Output_OUTPUT_STDERR {
			stream = "stderr"
		}
		return baseapi.Event{Stream: stream, Data: p.data}
	})
}

func (c *Computer) terminal(w http.ResponseWriter, r *http.Request, caller Caller) {
	if r.ProtoMajor < 2 {
		invalidRequest(w, "a terminal is served over HTTP/2 only")
		return
	}
	lines := bufio.NewScanner(r.Body)
	lines.Buffer(nil, 1<<20)
	var start baseapi.TerminalStart
	if !lines.Scan() {
		invalidRequest(w, "the body has no start line")
		return
	}
	if err := decodeStrict(bytes.NewReader(lines.Bytes()), &start); err != nil {
		invalidRequest(w, err.Error())
		return
	}
	if len(start.Command) == 0 || start.Command[0] == "" || !start.Size.Valid() {
		invalidRequest(w, "command and size are required")
		return
	}
	run := c.begin(w, caller, true, baseapi.Exec{Command: start.Command, Env: start.Env})
	if run == nil {
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() {
		for lines.Scan() {
			var in baseapi.TerminalInput
			if decodeStrict(bytes.NewReader(lines.Bytes()), &in) != nil {
				return
			}
			c.locked(func() {
				if len(in.Data) > 0 {
					run.prog.input(in.Data)
				}
				if in.Close {
					run.prog.eof()
				}
			})
		}
	}()
	run.relay(ctx, w, func(p piece) baseapi.Event { return baseapi.Event{Data: p.data} })
}

// cleanPath answers whether p is a path a file call takes.
func cleanPath(p string) bool {
	return path.IsAbs(p) && path.Clean(p) == p && !strings.Contains(p, "\x00")
}

func (c *Computer) fileRoutes(handle func(string, computerapi.Action, func(http.ResponseWriter, *http.Request, Caller))) {
	on := func(pattern string, action computerapi.Action, namesFile bool, h func(http.ResponseWriter, *http.Request, string)) {
		handle(pattern, action, func(w http.ResponseWriter, r *http.Request, _ Caller) {
			p := r.URL.Query().Get("path")
			if !cleanPath(p) || (namesFile && p == "/") {
				invalidRequest(w, "path is not absolute and clean, or names no file")
				return
			}
			h(w, r, p)
		})
	}
	const read, write = "sandbox.file.read", "sandbox.file.write"
	on("GET /file", read, true, c.readFile)
	on("PUT /file", write, true, c.writeFile)
	on("PATCH /file", write, true, c.patchFile)
	on("DELETE /file", write, true, c.removeFile)
	on("GET /files", read, false, func(w http.ResponseWriter, _ *http.Request, dir string) {
		entries := []baseapi.Entry{}
		c.walk(w, dir, func(rel, p string, f *file) {
			if strings.Contains(rel, "/") {
				return
			}
			e := baseapi.Entry{Path: p, Kind: "file", Size: uint64(len(f.data))}
			if f.dir {
				e.Kind = "directory"
			}
			entries = append(entries, e)
		}, func() { writeJSON(w, map[string]any{"entries": entries}) })
	})
	on("GET /files/search", read, false, func(w http.ResponseWriter, r *http.Request, dir string) {
		glob, err := globOf(r.URL.Query().Get("pattern"))
		if err != nil {
			invalidRequest(w, err.Error())
			return
		}
		matches := []string{}
		c.walk(w, dir, func(rel, p string, _ *file) {
			if glob.MatchString(rel) {
				matches = append(matches, p)
			}
		}, func() { writeJSON(w, map[string]any{"matches": matches}) })
	})
}

// walk gives each what is below dir, in order, and then answers with done.
func (c *Computer) walk(w http.ResponseWriter, dir string, each func(rel, p string, f *file), done func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wake()
	f := c.files[dir]
	if f == nil {
		refuseHTTP(w, http.StatusNotFound, "file-not-found", dir)
		return
	}
	if !f.dir {
		invalidRequest(w, dir+" is not a directory")
		return
	}
	prefix := strings.TrimSuffix(dir, "/") + "/"
	for _, p := range slices.Sorted(maps.Keys(c.files)) {
		if rel, below := strings.CutPrefix(p, prefix); below && rel != "" {
			each(rel, p, c.files[p])
		}
	}
	done()
}

// globOf compiles a pattern of "*", "?" and "**", which alone crosses "/".
func globOf(pattern string) (*regexp.Regexp, error) {
	if pattern == "" {
		return nil, errors.New("pattern is required")
	}
	if strings.ContainsAny(pattern, `[]{}\`) {
		return nil, errors.New("the fake computer knows no pattern but *, ? and **")
	}
	text := regexp.QuoteMeta(pattern)
	return regexp.Compile("^" + strings.NewReplacer(`\*\*/`, "(?:.*/)?", `\*\*`, ".*", `\*`, "[^/]*", `\?`, "[^/]").Replace(text) + "$")
}

func (c *Computer) readFile(w http.ResponseWriter, _ *http.Request, p string) {
	c.mu.Lock()
	c.wake()
	f := c.files[p]
	c.mu.Unlock()
	switch {
	case f == nil:
		refuseHTTP(w, http.StatusNotFound, "file-not-found", p)
	case f.dir:
		invalidRequest(w, p+" is a directory")
	default:
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(f.data)
	}
}

func (c *Computer) writeFile(w http.ResponseWriter, r *http.Request, p string) {
	data, err := io.ReadAll(r.Body)
	if err != nil {
		invalidRequest(w, "the body broke off")
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wake()
	if f := c.files[p]; f != nil && f.dir {
		invalidRequest(w, p+" is a directory")
		return
	}
	for dir := path.Dir(p); ; dir = path.Dir(dir) {
		f := c.files[dir]
		if f != nil && !f.dir {
			invalidRequest(w, dir+" is not a directory")
			return
		}
		if dir == "/" {
			break
		}
	}
	for dir := path.Dir(p); c.files[dir] == nil; dir = path.Dir(dir) {
		c.files[dir] = &file{dir: true}
	}
	c.files[p] = &file{data: data}
	w.WriteHeader(http.StatusNoContent)
}

func digestOf(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (c *Computer) patchFile(w http.ResponseWriter, r *http.Request, p string) {
	var req baseapi.Patch
	if err := decodeStrict(r.Body, &req); err != nil {
		invalidRequest(w, err.Error())
		return
	}
	if req.BaseDigest == "" || req.ExpectedDigest == "" || len(req.Patch) == 0 {
		invalidRequest(w, "baseDigest, expectedDigest and patch are required")
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wake()
	f := c.files[p]
	if f == nil {
		refuseHTTP(w, http.StatusNotFound, "file-not-found", p)
		return
	}
	if f.dir {
		invalidRequest(w, p+" is a directory")
		return
	}
	now := digestOf(f.data)
	if now != req.ExpectedDigest {
		patched, err := applyDiff(f.data, req.Patch)
		if now != req.BaseDigest || err != nil || digestOf(patched) != req.ExpectedDigest {
			refuseHTTP(w, http.StatusConflict, "file-conflict", p)
			return
		}
		c.files[p] = &file{data: patched}
	}
	w.WriteHeader(http.StatusNoContent)
}

// applyDiff applies a unified diff whose hunks hold only whole lines.
func applyDiff(old, diff []byte) ([]byte, error) {
	lines := slices.Collect(bytes.Lines(old))
	var out [][]byte
	next := 0
	inHunk := false
	for line := range bytes.Lines(diff) {
		switch {
		case !inHunk && (bytes.HasPrefix(line, []byte("--- ")) || bytes.HasPrefix(line, []byte("+++ "))):
		case bytes.HasPrefix(line, []byte("@@ -")):
			first, _, _ := strings.Cut(strings.TrimPrefix(string(line), "@@ -"), " ")
			first, _, _ = strings.Cut(first, ",")
			n, err := strconv.Atoi(first)
			if err != nil || n-1 < next || n-1 > len(lines) {
				return nil, errors.New("a hunk is not in the file")
			}
			out = append(out, lines[next:n-1]...)
			next, inHunk = n-1, true
		case inHunk && (line[0] == ' ' || line[0] == '-'):
			if next == len(lines) || !bytes.Equal(lines[next], line[1:]) {
				return nil, errors.New("a line is not the file's")
			}
			if line[0] == ' ' {
				out = append(out, line[1:])
			}
			next++
		case inHunk && line[0] == '+':
			out = append(out, line[1:])
		default:
			return nil, errors.New("a line is of no kind")
		}
	}
	return bytes.Join(append(out, lines[next:]...), nil), nil
}

func (c *Computer) removeFile(w http.ResponseWriter, _ *http.Request, p string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wake()
	for other := range c.files {
		if strings.HasPrefix(other, p+"/") {
			refuseHTTP(w, http.StatusConflict, "file-not-removable", p+" is not empty")
			return
		}
	}
	delete(c.files, p)
	w.WriteHeader(http.StatusNoContent)
}

func (c *Computer) portRoutes(handle func(string, computerapi.Action, func(http.ResponseWriter, *http.Request, Caller))) {
	on := func(pattern string, action computerapi.Action, h func(http.ResponseWriter, int)) {
		handle(pattern, action, func(w http.ResponseWriter, r *http.Request, _ Caller) {
			port, err := strconv.Atoi(r.PathValue("port"))
			if err != nil || port < 1 || port > 65535 {
				invalidRequest(w, "the port is not a number from 1 to 65535")
				return
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			h(w, port)
		})
	}
	on("PUT /ports/{port}", "sandbox.port.expose", func(w http.ResponseWriter, port int) {
		c.ports[port] = struct{}{}
		writeJSON(w, baseapi.Port{Port: port})
	})
	on("DELETE /ports/{port}", "sandbox.port.close", func(w http.ResponseWriter, port int) {
		delete(c.ports, port)
		w.WriteHeader(http.StatusNoContent)
	})
	on("/ports/{port}/proxy/{path...}", "sandbox.port.proxy", func(w http.ResponseWriter, port int) {
		if _, exposed := c.ports[port]; !exposed {
			refuseHTTP(w, http.StatusNotFound, "port-not-exposed", "")
			return
		}
		c.wake()
		// No command of this computer listens on a port.
		refuseHTTP(w, http.StatusBadGateway, "port-unreachable", "")
	})
	handle("GET /ports", "sandbox.port.list", func(w http.ResponseWriter, _ *http.Request, _ Caller) {
		list := []baseapi.Port{}
		c.locked(func() {
			for _, port := range slices.Sorted(maps.Keys(c.ports)) {
				list = append(list, baseapi.Port{Port: port})
			}
		})
		writeJSON(w, map[string]any{"ports": list})
	})
}
