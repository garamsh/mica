package hostapi_test

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/garamsh/mica/lib/hostapi"
)

func TestEveryCallIsListedOnceUnderTheVersion(t *testing.T) {
	seen := map[hostapi.Call]bool{}
	for _, c := range hostapi.Calls() {
		if seen[c] {
			t.Errorf("call %s %s is listed twice", c.Method, c.Pattern)
		}
		seen[c] = true
		if c.Method == "" || !strings.HasPrefix(c.Pattern, "/"+hostapi.Version+"/") {
			t.Errorf("call %q %q has no method or is not under /%s/", c.Method, c.Pattern, hostapi.Version)
		}
	}
}

func TestEveryProblemHasAnErrorStatusAndIsRead(t *testing.T) {
	titles := map[string]hostapi.ProblemName{}
	for _, name := range hostapi.Problems() {
		p := hostapi.NewProblem(name, "why")
		if p.Status < 400 || p.Title == "" {
			t.Errorf("problem %s has the status %d and the title %q", name, p.Status, p.Title)
		}
		if other, ok := titles[p.Title]; ok {
			t.Errorf("problems %s and %s have one title", name, other)
		}
		titles[p.Title] = name

		w := httptest.NewRecorder()
		hostapi.WriteProblem(w, p)
		var read hostapi.Problem
		if err := json.Unmarshal(w.Body.Bytes(), &read); err != nil {
			t.Fatal(err)
		}
		if w.Code != p.Status || read.Name() != name || read.Detail != "why" {
			t.Errorf("problem %s is answered as %d %+v", name, w.Code, read)
		}
		if got := w.Header().Get("Content-Type"); got != hostapi.ProblemContentType {
			t.Errorf("problem %s has the media type %q", name, got)
		}
		if got, want := w.Header().Get("Retry-After") != "", name == hostapi.ProblemStateUnavailable; got != want {
			t.Errorf("problem %s says to retry: %v", name, got)
		}
	}
}

func TestAProblemOfAnotherContractHasNoName(t *testing.T) {
	if name := (hostapi.Problem{Type: "about:blank"}).Name(); name != "" {
		t.Errorf("about:blank is read as %q", name)
	}
}

func TestARefusalIsSaidWithItsFields(t *testing.T) {
	p := hostapi.NewProblem(hostapi.ProblemSandboxRefused, "")
	p.Refusals = []hostapi.Refusal{{Field: "spec.service", Reason: "no Service"}, {Field: "spec.shutdownTime", Reason: "no clock"}}
	want := "The Sandbox has fields this host does not serve; spec.service: no Service; spec.shutdownTime: no clock"
	if got := p.Error(); got != want {
		t.Errorf("said %q, not %q", got, want)
	}
}
