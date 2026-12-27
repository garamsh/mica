package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// ImageStore is the store the node's kubelet takes a container's image from,
// which a preparation fills so that the kubelet fetches nothing.
type ImageStore interface {
	PullImage(ctx context.Context, image, handler string, cred *v1alpha2.RegistryCredential) error
}

// SetImageStore sets the store prepare fills; with none, prepare is refused.
func (s *Shim) SetImageStore(images ImageStore) { s.images = images }

const (
	// defaultPrepareWait lets an image the node already holds answer Ready in
	// the first call.
	defaultPrepareWait = 5 * time.Second
	// prepareTimeout ends a preparation whose registry never answers.
	prepareTimeout = 30 * time.Minute
)

// preparation is one Sandbox's fetch of image. err is read after done closes.
type preparation struct {
	image  string
	cancel context.CancelFunc
	done   chan struct{}
	err    error
}

// prepare starts the fetch of the body's image on this node, or finds the one
// that runs, and answers Ready or that it goes on. The fetch outlives the
// call.
func (a *NodeAPI) prepare(w http.ResponseWriter, r *http.Request, t *callTarget) {
	problem := func(name nodeapi.ProblemName, detail string) {
		nodeapi.WriteProblem(w, nodeapi.NewProblem(name, detail, t.id), false)
	}
	var req nodeapi.PrepareRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		problem(nodeapi.ProblemInvalidRequest, "the body is not a prepare request: "+err.Error())
		return
	}
	repository, digest, err := splitImage(req.Image)
	if err != nil {
		problem(nodeapi.ProblemInvalidRequest, err.Error())
		return
	}
	if a.shim.images == nil {
		problem(nodeapi.ProblemRuntimeUnavailable, "the node agent is given no CRI socket, so it prepares no image")
		return
	}
	p := a.shim.preparationOf(t.sandbox, req.Image, &v1alpha2.ImageRef{Repository: repository, Digest: digest})
	if p == nil {
		problem(nodeapi.ProblemSandboxNotRunning, fmt.Sprintf("this node runs no VM for %s/%s", t.sandbox.Namespace, t.sandbox.Name))
		return
	}
	wait := time.NewTimer(a.shim.prepareWait)
	defer wait.Stop()
	select {
	case <-p.done:
	case <-wait.C:
		writeJSON(w, nodeapi.PrepareResponse{Image: req.Image, State: nodeapi.PreparePreparing})
		return
	case <-r.Context().Done():
		return
	}
	a.shim.answered(t.sandbox, p)
	if p.err != nil {
		problem(nodeapi.ProblemRuntimeFailed, "prepare "+req.Image+": "+p.err.Error())
		return
	}
	writeJSON(w, nodeapi.PrepareResponse{Image: req.Image, State: nodeapi.PrepareReady})
}

// preparationOf answers the Sandbox's preparation of image: the one it holds,
// or a new one, which ends the Sandbox's preparation of another image. It
// answers nil when the node holds no Pod for the Sandbox or is closing.
func (s *Shim) preparationOf(sandbox nodeapi.Sandbox, image string, ref *v1alpha2.ImageRef) *preparation {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := s.recs.byPod(sandbox.Namespace, sandbox.Name)
	if rec == nil || s.ctx.Err() != nil {
		return nil
	}
	if p := s.preparing[sandbox]; p != nil {
		if p.image == image {
			return p
		}
		p.cancel()
	}
	// A preparation nobody asked about again is dropped with its Sandbox.
	for other := range s.preparing {
		if s.recs.byPod(other.Namespace, other.Name) == nil {
			s.preparing[other].cancel()
			delete(s.preparing, other)
		}
	}
	ctx, cancel := context.WithTimeout(s.ctx, prepareTimeout)
	p := &preparation{image: image, cancel: cancel, done: make(chan struct{})}
	s.preparing[sandbox] = p
	handler, of := rec.Handler, rec.Pod
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		defer close(p.done)
		p.err = s.fetch(ctx, handler, of, image, ref)
		if p.err != nil {
			s.log.Info("image not prepared", "namespace", of.Namespace, "pod", of.Name, "image", image, "error", p.err)
		}
	}()
	return p
}

// answered forgets p, whose end a caller has been told, so that the next call
// for its image fetches again.
func (s *Shim) answered(sandbox nodeapi.Sandbox, p *preparation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.preparing[sandbox] == p {
		delete(s.preparing, sandbox)
	}
}

// fetch puts image in containerd's store and then on the handler's micad,
// each with the credential the Pod of holds for it. containerd goes first, so
// that micad can read the layers from its store (ADR 0241).
func (s *Shim) fetch(ctx context.Context, handler string, of pod, image string, ref *v1alpha2.ImageRef) error {
	runtime, ok := s.runtimes[handler]
	if !ok {
		return errors.New("runtime handler " + handler + " is not served on this node")
	}
	req, err := s.pullRequest(ctx, of, ref)
	if err != nil {
		return err
	}
	var cred *v1alpha2.RegistryCredential
	for _, c := range req.GetRegistryCredentials() {
		cred = c
	}
	if err := s.images.PullImage(ctx, image, handler, cred); err != nil {
		return fmt.Errorf("containerd: %w", err)
	}
	if _, err := runtime.PullImage(ctx, req); err != nil {
		return fmt.Errorf("micad: %w", err)
	}
	return nil
}
