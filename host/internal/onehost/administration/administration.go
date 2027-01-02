// Package administration serves mica-host's administration socket, the calls
// of lib/hostapi over the Sandboxes and the client sockets (ADR 0265 item 9).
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
	"github.com/garamsh/mica/host/internal/onehost/clientsocket"
	"github.com/garamsh/mica/host/internal/onehost/signatures"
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
	Store   *store.Store
	Sockets *clientsocket.Sockets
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
		hostapi.CallPutSocket:     s.putSocket,
		hostapi.CallGetSocket:     s.getSocket,
		hostapi.CallDeleteSocket:  s.deleteSocket,
		hostapi.CallListSockets:   s.listSockets,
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
	var invalid *clientsocket.InvalidError
	switch {
	case errors.As(err, &problem):
	case errors.As(err, &refused):
		problem = hostapi.NewProblem(hostapi.ProblemSandboxRefused, "")
		for _, refusal := range refused.Refusals {
			problem.Refusals = append(problem.Refusals, hostapi.Refusal{Field: refusal.Field, Reason: refusal.Reason})
		}
	case errors.As(err, &invalid):
		problem = hostapi.NewProblem(hostapi.ProblemInvalidRequest, invalid.Error())
	case errors.Is(err, clientsocket.ErrNotFound):
		problem = hostapi.NewProblem(hostapi.ProblemSocketNotFound, r.PathValue("name"))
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
	return answer(w, putCode(made), kept)
}

func putCode(made bool) int {
	if made {
		return http.StatusCreated
	}
	return http.StatusOK
}

func invalid(detail string) error { return hostapi.NewProblem(hostapi.ProblemInvalidRequest, detail) }

// decode reads a put's body into object, which what names.
func decode(w http.ResponseWriter, r *http.Request, object any, what string) error {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, hostapi.MaxBodyBytes))
	if large := (*http.MaxBytesError)(nil); errors.As(err, &large) {
		return hostapi.NewProblem(hostapi.ProblemBodyTooLarge, fmt.Sprintf("the largest has %d bytes", large.Limit))
	} else if err != nil {
		return invalid("the body was not read: " + err.Error())
	}
	strict, err := strictjson.UnmarshalStrict(raw, object)
	if err := errors.Join(append(strict, err)...); err != nil {
		return invalid("the body is not " + what + ": " + err.Error())
	}
	return nil
}

// named gives an object's field the name that the path has, which a body may
// leave out and not contradict.
func named(field string, body *string, path string) error {
	if *body == "" {
		*body = path
	}
	if *body != path {
		return invalid(fmt.Sprintf("%s: the body has %q and the path %q", field, *body, path))
	}
	return nil
}

// read answers the Sandbox of a put's body, by the name its path has.
func read(w http.ResponseWriter, r *http.Request) (*v1beta1.Sandbox, error) {
	sandbox := &v1beta1.Sandbox{}
	if err := decode(w, r, sandbox, "a Sandbox"); err != nil {
		return nil, err
	}
	if err := named("metadata.namespace", &sandbox.Namespace, r.PathValue("namespace")); err != nil {
		return nil, err
	}
	if err := named("metadata.name", &sandbox.Name, r.PathValue("name")); err != nil {
		return nil, err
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
	if missing, ok := errors.AsType[*signatures.MissingError](err); ok {
		refusals, err = missing.Missing, nil
	}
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
	return answerList(w, s.Store.List(r.PathValue("namespace")))
}

func answerList[T any](w http.ResponseWriter, objects []T) error {
	list := hostapi.List{Items: []json.RawMessage{}}
	for _, object := range objects {
		raw, err := json.Marshal(object)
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

func (s server) putSocket(w http.ResponseWriter, r *http.Request) error {
	var asked hostapi.Socket
	if err := decode(w, r, &asked, "a client socket"); err != nil {
		return err
	}
	if err := named("name", &asked.Name, r.PathValue("name")); err != nil {
		return err
	}
	kept, made, err := s.Sockets.Put(asked)
	if err != nil {
		return err
	}
	return answer(w, putCode(made), kept)
}

func (s server) getSocket(w http.ResponseWriter, r *http.Request) error {
	socket, err := s.Sockets.Get(r.PathValue("name"))
	if err != nil {
		return err
	}
	return answer(w, http.StatusOK, socket)
}

func (s server) listSockets(w http.ResponseWriter, _ *http.Request) error {
	return answerList(w, s.Sockets.List())
}

func (s server) deleteSocket(w http.ResponseWriter, r *http.Request) error {
	if err := s.Sockets.Delete(r.PathValue("name")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
