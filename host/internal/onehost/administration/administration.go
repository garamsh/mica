// Package administration serves mica-host's administration socket, the calls
// of lib/hostapi over the store of the Sandboxes (ADR 0264 item 9).
package administration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"sigs.k8s.io/agent-sandbox/api/v1beta1"
	strictjson "sigs.k8s.io/json"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/host/internal/onehost/admission"
	"github.com/garamsh/mica/host/internal/onehost/store"
	"github.com/garamsh/mica/lib/hostapi"
	"github.com/garamsh/mica/lib/nodeapi"
)

// Signatures answers the images of a Sandbox that the host's trust policy
// refuses, or an error when a registry did not say. It may take seconds.
type Signatures interface {
	Check(ctx context.Context, sandbox *v1beta1.Sandbox) ([]admission.Refusal, error)
}

// Options are what the socket's calls need.
type Options struct {
	Store *store.Store
	// Runtimes are the runtimeClassNames this host serves.
	Runtimes   []string
	Signatures Signatures
	// Changed is called after each change of a Sandbox.
	Changed func()
	Log     *slog.Logger
}

type server struct{ Options }

// New answers the handler of the administration socket.
func New(opts Options) http.Handler {
	s := server{opts}
	mux := http.NewServeMux()
	for call, serve := range map[hostapi.Call]func(http.ResponseWriter, *http.Request) error{
		hostapi.CallPutSandbox:    s.put,
		hostapi.CallGetSandbox:    s.get,
		hostapi.CallDeleteSandbox: s.delete,
		hostapi.CallListNamespace: s.list,
		hostapi.CallListSandboxes: s.list,
	} {
		mux.HandleFunc(call.Method+" "+call.Pattern, func(w http.ResponseWriter, r *http.Request) {
			if err := serve(w, r); err != nil {
				s.fail(w, r, err)
			}
		})
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		hostapi.WriteProblem(w, hostapi.NewProblem(hostapi.ProblemCallNotFound, r.Method+" "+r.URL.Path))
	})
	return mux
}

// fail answers err as the problem it is.
func (s server) fail(w http.ResponseWriter, r *http.Request, err error) {
	var problem hostapi.Problem
	var refused *store.RefusedError
	switch {
	case errors.As(err, &problem):
	case errors.As(err, &refused):
		problem = hostapi.NewProblem(hostapi.ProblemSandboxRefused, "")
		for _, refusal := range refused.Refusals {
			problem.Refusals = append(problem.Refusals, hostapi.Refusal{Field: refusal.Field, Reason: refusal.Reason})
		}
	case errors.Is(err, node.ErrSandboxNotFound):
		problem = hostapi.NewProblem(hostapi.ProblemSandboxNotFound, r.PathValue("namespace")+"/"+r.PathValue("name"))
	case errors.Is(err, node.ErrSandboxConflict):
		problem = hostapi.NewProblem(hostapi.ProblemSandboxConflict, "the metadata.uid or metadata.resourceVersion is not the kept one's")
	case errors.Is(err, store.ErrDeleting):
		problem = hostapi.NewProblem(hostapi.ProblemSandboxDeleting, "put it again once it is gone")
	default:
		problem = hostapi.NewProblem(hostapi.ProblemStateUnavailable, err.Error())
		s.Log.Error("a call of the administration socket failed", "method", r.Method, "path", r.URL.Path, "error", err)
	}
	hostapi.WriteProblem(w, problem)
}

func answer(w http.ResponseWriter, code int, body any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(raw)
	return nil
}

func refOf(r *http.Request) nodeapi.Sandbox {
	return nodeapi.Sandbox{Namespace: r.PathValue("namespace"), Name: r.PathValue("name")}
}

func (s server) put(w http.ResponseWriter, r *http.Request) error {
	asked, err := read(w, r)
	if err != nil {
		return err
	}
	kept, made, err := s.keep(r.Context(), asked)
	if err != nil {
		return err
	}
	s.Changed()
	code := http.StatusOK
	if made {
		code = http.StatusCreated
	}
	return answer(w, code, kept)
}

// read answers the Sandbox of a put's body, by the name its path has.
func read(w http.ResponseWriter, r *http.Request) (*v1beta1.Sandbox, error) {
	invalid := func(detail string) error { return hostapi.NewProblem(hostapi.ProblemInvalidRequest, detail) }
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, hostapi.MaxBodyBytes))
	if large := (*http.MaxBytesError)(nil); errors.As(err, &large) {
		return nil, hostapi.NewProblem(hostapi.ProblemBodyTooLarge, fmt.Sprintf("the largest has %d bytes", large.Limit))
	} else if err != nil {
		return nil, invalid("the body was not read: " + err.Error())
	}
	sandbox := &v1beta1.Sandbox{}
	strict, err := strictjson.UnmarshalStrict(raw, sandbox)
	if err := errors.Join(append(strict, err)...); err != nil {
		return nil, invalid("the body is not a Sandbox: " + err.Error())
	}
	ref := refOf(r)
	for _, part := range []struct {
		field, of string
		body      *string
	}{{"metadata.namespace", ref.Namespace, &sandbox.Namespace}, {"metadata.name", ref.Name, &sandbox.Name}} {
		if *part.body == "" {
			*part.body = part.of
		}
		if *part.body != part.of {
			return nil, invalid(fmt.Sprintf("%s: the body has %q and the path %q", part.field, *part.body, part.of))
		}
	}
	return sandbox, nil
}

// errUnread stops a put that would make a computer whose signatures are not
// read.
var errUnread = errors.New("the signatures are not read")

// keep puts the Sandbox in the store. The images of one that is made are
// checked first, outside the store's lock: a registry answers in its own time.
// Those of one that is there do not change, and no registry is asked again.
func (s server) keep(ctx context.Context, asked *v1beta1.Sandbox) (*v1beta1.Sandbox, bool, error) {
	read := false
	check := func(sandbox *v1beta1.Sandbox, there bool) error {
		if refusals := admission.Check(sandbox, s.Runtimes); len(refusals) > 0 {
			return &store.RefusedError{Refusals: refusals}
		}
		if !there && !read {
			return errUnread
		}
		return nil
	}
	kept, made, err := s.Store.Put(asked, check)
	if !errors.Is(err, errUnread) {
		return kept, made, err
	}
	refusals, err := s.Signatures.Check(ctx, asked)
	if err != nil {
		return nil, false, hostapi.NewProblem(hostapi.ProblemSignaturesUnavailable, err.Error())
	}
	if len(refusals) > 0 {
		return nil, false, &store.RefusedError{Refusals: refusals}
	}
	read = true
	return s.Store.Put(asked, check)
}

func (s server) get(w http.ResponseWriter, r *http.Request) error {
	sandbox, err := s.Store.Get(refOf(r))
	if err != nil {
		return err
	}
	return answer(w, http.StatusOK, sandbox)
}

func (s server) list(w http.ResponseWriter, r *http.Request) error {
	list := hostapi.List{Items: []json.RawMessage{}}
	for _, sandbox := range s.Store.List(r.PathValue("namespace")) {
		raw, err := json.Marshal(sandbox)
		if err != nil {
			return err
		}
		list.Items = append(list.Items, raw)
	}
	return answer(w, http.StatusOK, list)
}

func (s server) delete(w http.ResponseWriter, r *http.Request) error {
	sandbox, err := s.Store.Delete(refOf(r))
	if err != nil {
		return err
	}
	s.Changed()
	return answer(w, http.StatusAccepted, sandbox)
}
