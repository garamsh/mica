package nodeapi_test

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/garamsh/mvmd/lib/nodeapi"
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
		{nodeapi.ProblemUnauthenticated, false, 401, "WWW-Authenticate", `Bearer realm="mvm-node"`},
		{nodeapi.ProblemUnauthenticated, true, 401, "WWW-Authenticate", `Bearer realm="mvm-node", error="invalid_token"`},
		{nodeapi.ProblemForbidden, false, 403, "", ""},
		{nodeapi.ProblemAuthorizationUnavailable, false, 503, "Retry-After", "1"},
		{nodeapi.ProblemSandboxNotFound, false, 404, "", ""},
	} {
		rec := httptest.NewRecorder()
		nodeapi.WriteProblem(rec, nodeapi.NewProblem(tc.name, "detail", "req-1"), tc.tokenGiven)
		if rec.Code != tc.status {
			t.Errorf("%s: status %d, want %d", tc.name, rec.Code, tc.status)
		}
		if got := rec.Header().Get("Content-Type"); got != nodeapi.ProblemContentType {
			t.Errorf("%s: content type %q", tc.name, got)
		}
		if tc.header != "" && rec.Header().Get(tc.header) != tc.value {
			t.Errorf("%s: %s is %q, want %q", tc.name, tc.header, rec.Header().Get(tc.header), tc.value)
		}
		var p nodeapi.Problem
		if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
			t.Fatalf("%s: body: %v", tc.name, err)
		}
		if p.Type != "tag:mvmd.garam.sh,2026:node-api/"+string(tc.name) || p.Status != tc.status || p.Instance != "req-1" || p.Title == "" {
			t.Errorf("%s: problem %+v", tc.name, p)
		}
	}
}
