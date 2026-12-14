package main

import (
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
)

// repoHead is the commit the advertised branch, main, points at. Nothing is fetched from it: the
// scenario lists the repository's refs, which is the whole of a request git makes over HTTPS.
const repoHead = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

// handler answers /echo, a repository's ref advertisement and a chat completion, and prints a line
// to log for each request.
func handler(log io.Writer) http.Handler {
	var mu sync.Mutex
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		fmt.Fprintf(log, "naru945-echo: %s %s %s authorization=%s\n", r.Host, r.Method, r.URL.Path, r.Header.Get("Authorization"))
		mu.Unlock()
		switch {
		case r.URL.Path == "/echo":
			echo(w, r)
		case r.URL.Path == "/v1/chat/completions" && r.Method == http.MethodPost:
			complete(w)
		case strings.HasSuffix(r.URL.Path, ".git/info/refs") && r.URL.Query().Get("service") == "git-upload-pack":
			advertise(w)
		default:
			http.NotFound(w, r)
		}
	})
}

// echo answers a line for each header received, sorted by name, the Host first.
func echo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	lines := []string{"Host: " + r.Host}
	for name, values := range r.Header {
		for _, v := range values {
			lines = append(lines, name+": "+v)
		}
	}
	slices.Sort(lines[1:])
	_, _ = io.WriteString(w, strings.Join(lines, "\n")+"\n")
}

// advertise answers the smart HTTP protocol's ref advertisement for git-upload-pack (gitprotocol-http
// "Smart Clients"): the service line, a flush, the refs with the capabilities after the first, and a
// flush.
func advertise(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = io.WriteString(w, pkt("# service=git-upload-pack\n")+"0000"+
		pkt(repoHead+" HEAD\x00symref=HEAD:refs/heads/main agent=naru-httpsecho\n")+
		pkt(repoHead+" refs/heads/main\n")+"0000")
}

// CompletionUsage is the usage a chat completion answers, as an OpenAI-shaped model API counts it.
const CompletionUsage = `{"prompt_tokens":11,"completion_tokens":13,"total_tokens":24}`

// complete answers a chat completion of an OpenAI-shaped model API, whatever was asked, with
// CompletionUsage.
func complete(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"naru945-completion"}}],"usage":`+CompletionUsage+"}\n")
}

// pkt is s as one pkt-line: its length, the four hex digits included, then s.
func pkt(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }
