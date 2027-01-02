package nodeapi_test

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/garamsh/mica/lib/nodeapi"
)

func TestEveryCallHasOneAction(t *testing.T) {
	seen := map[string]bool{}
	for _, c := range nodeapi.Calls() {
		if c.Action == "" {
			t.Errorf("call %s %s has no action", c.Method, c.Pattern)
		}
		key := c.Method + " " + c.Pattern
		if seen[key] {
			t.Errorf("call %s is listed twice", key)
		}
		seen[key] = true
	}
}

func TestSandboxValidate(t *testing.T) {
	if err := (nodeapi.Sandbox{Namespace: "team-a", Name: "ws.one"}).Validate(); err != nil {
		t.Errorf("valid sandbox refused: %v", err)
	}
	for _, s := range []nodeapi.Sandbox{{Namespace: "Team", Name: "a"}, {Namespace: "a", Name: ""}, {Namespace: "a", Name: "-x"}} {
		if err := s.Validate(); err == nil {
			t.Errorf("sandbox %+v accepted", s)
		}
	}
}

func TestExecRequestValidate(t *testing.T) {
	if err := (nodeapi.ExecRequest{Command: []string{"ls"}, WorkingDir: "/w"}).Validate(); err != nil {
		t.Errorf("valid exec refused: %v", err)
	}
	for name, r := range map[string]nodeapi.ExecRequest{
		"no command":    {},
		"empty program": {Command: []string{""}},
		"env with =":    {Command: []string{"ls"}, Env: map[string]string{"A=B": "c"}},
		"relative dir":  {Command: []string{"ls"}, WorkingDir: "w"},
		"long timeout":  {Command: []string{"ls"}, TimeoutSeconds: nodeapi.MaxTimeoutSeconds + 1},
	} {
		if err := r.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestWriteProblem(t *testing.T) {
	for _, tc := range []struct {
		name       nodeapi.ProblemName
		tokenGiven bool
		status     int
		header     string
		value      string
	}{
		{nodeapi.ProblemUnauthenticated, false, 401, "WWW-Authenticate", `Bearer realm="mica-node"`},
		{nodeapi.ProblemUnauthenticated, true, 401, "WWW-Authenticate", `Bearer realm="mica-node", error="invalid_token"`},
		{nodeapi.ProblemForbidden, false, 403, "", ""},
		{nodeapi.ProblemAuthorizationUnavailable, false, 503, "Retry-After", "1"},
		{nodeapi.ProblemSandboxNotFound, false, 404, "", ""},
		{nodeapi.ProblemContainerNotFound, false, 404, "", ""},
		{nodeapi.ProblemFileConflict, false, 409, "", ""},
		{nodeapi.ProblemFileChanged, false, 409, "", ""},
		{nodeapi.ProblemFileNotRemovable, false, 409, "", ""},
	} {
		rec := httptest.NewRecorder()
		nodeapi.WriteProblem(rec, nodeapi.NewProblem(tc.name, "detail", "req-1"), tc.tokenGiven)
		if rec.Code != tc.status {
			t.Errorf("%s: status %d, want %d", tc.name, rec.Code, tc.status)
		}
		if got := rec.Header().Get("Content-Type"); got != nodeapi.ProblemContentType {
			t.Errorf("%s: content type %q", tc.name, got)
		}
		if bound := rec.Header().Values("WWW-Authenticate"); tc.name == nodeapi.ProblemUnauthenticated &&
			(len(bound) != 2 || bound[1] != strings.Replace(tc.value, "Bearer", "DPoP", 1)+`, algs="ES256"`) {
			t.Errorf("%s: the challenges are %q", tc.name, bound)
		}
		if tc.header != "" && rec.Header().Get(tc.header) != tc.value {
			t.Errorf("%s: %s is %q, want %q", tc.name, tc.header, rec.Header().Get(tc.header), tc.value)
		}
		var p nodeapi.Problem
		if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
			t.Fatalf("%s: body: %v", tc.name, err)
		}
		if p.Type != "tag:sandbox.garam.sh,2026:node-api/"+string(tc.name) || p.Status != tc.status || p.Instance != "req-1" || p.Title == "" {
			t.Errorf("%s: problem %+v", tc.name, p)
		}
	}
}

func TestParseGuestPath(t *testing.T) {
	for _, p := range []string{"/", "/home/dev/a.txt", "/a b/c"} {
		if _, err := nodeapi.ParseGuestPath(p); err != nil {
			t.Errorf("%q refused: %v", p, err)
		}
	}
	for _, p := range []string{"", "a", "/a/../b", "/a/./b", "/a//b", "/a/", "/a\x00b"} {
		if _, err := nodeapi.ParseGuestPath(p); err == nil {
			t.Errorf("%q accepted", p)
		}
	}
	if _, err := nodeapi.ParseFilePath("/"); err == nil {
		t.Error("the root accepted as a file")
	}
	if _, err := nodeapi.ParseFilePath("/etc/hosts"); err != nil {
		t.Errorf("a file refused: %v", err)
	}
}

func TestParseOwner(t *testing.T) {
	o, err := nodeapi.ParseOwner("1000:100")
	if err != nil || o != (nodeapi.Owner{UID: 1000, GID: 100}) {
		t.Errorf("1000:100 parsed as %+v, %v", o, err)
	}
	for _, s := range []string{"", "1000", "a:b", "-1:2", "1:4294967295", "1:2:3", "4294967296:1"} {
		if _, err := nodeapi.ParseOwner(s); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}

func TestFilePatchRequestValidate(t *testing.T) {
	d := "sha256:" + strings.Repeat("a", 64)
	if err := (nodeapi.FilePatchRequest{BaseDigest: d, ExpectedDigest: d, Patch: []byte("p")}).Validate(); err != nil {
		t.Errorf("valid patch refused: %v", err)
	}
	for name, r := range map[string]nodeapi.FilePatchRequest{
		"bad base":     {BaseDigest: "sha256:AB", ExpectedDigest: d, Patch: []byte("p")},
		"bad expected": {BaseDigest: d, ExpectedDigest: "md5:x", Patch: []byte("p")},
		"no patch":     {BaseDigest: d, ExpectedDigest: d},
		"no owner":     {BaseDigest: d, ExpectedDigest: d, Patch: []byte("p"), Owner: &nodeapi.Owner{UID: 1<<32 - 1}},
	} {
		if err := r.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestTerminalStartValidate(t *testing.T) {
	if err := (nodeapi.TerminalStart{Command: []string{"bash"}, Size: nodeapi.TerminalSize{Rows: 24, Columns: 80}}).Validate(); err != nil {
		t.Errorf("valid start refused: %v", err)
	}
	for name, s := range map[string]nodeapi.TerminalStart{
		"no command": {Size: nodeapi.TerminalSize{Rows: 24, Columns: 80}},
		"no size":    {Command: []string{"bash"}},
		"too wide":   {Command: []string{"bash"}, Size: nodeapi.TerminalSize{Rows: 24, Columns: 65536}},
	} {
		if err := s.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
