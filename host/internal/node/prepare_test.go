package node

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	corev1 "k8s.io/api/core/v1"
	criv1 "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

const (
	preparedImage = "registry.example/ws/prepared@" + testDigest
	preparePath   = sandboxPath + "/prepare"
)

// fakeImageStore is containerd's store: it holds each pull while hold is open,
// and fails it with err.
type fakeImageStore struct {
	mu            sync.Mutex
	pulls, ended  []string
	users         []string
	hold          chan struct{}
	err           error
	micadAtPull   []string
	micadCallsNow func() []string
}

func (f *fakeImageStore) PullImage(ctx context.Context, image, handler string, cred *v1alpha2.RegistryCredential) error {
	f.mu.Lock()
	f.pulls = append(f.pulls, handler+" "+image)
	f.users = append(f.users, cred.GetUsername())
	f.micadAtPull = f.micadCallsNow()
	hold, err := f.hold, f.err
	f.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			f.mu.Lock()
			defer f.mu.Unlock()
			f.ended = append(f.ended, image)
			return ctx.Err()
		}
	}
	return err
}

func (f *fakeImageStore) seen() (pulls, ended []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.pulls), slices.Clone(f.ended)
}

// prepareNode is a node API over one Pod whose pull secret holds a credential
// of registry.example, with images as containerd's store.
func prepareNode(t *testing.T) (*httptest.Server, *fakeRuntime, *fakeImageStore, *Shim) {
	t.Helper()
	srv, rt, authz, shim := newNodeAPIWith(t, cleanPods())
	authz.allowed["alice"] = append(authz.allowed["alice"], nodeapi.ActionPrepare)
	images := &fakeImageStore{micadCallsNow: rt.callsMade}
	shim.SetImageStore(images)
	shim.pods = &fakePods{pods: map[string]Pod{"team-a/ws-1": {UID: "uid-1", Spec: corev1.PodSpec{ImagePullSecrets: []corev1.LocalObjectReference{{Name: "own"}}}}}}
	shim.pullSecrets = &fakePullSecrets{secrets: map[string]PullSecret{"team-a/own": dockerConfigJSON(`{"registry.example":{"username":"puller","password":"p"}}`)}}
	return srv, rt, images, shim
}

func prepare(t *testing.T, srv *httptest.Server, image string) *http.Response {
	t.Helper()
	return call(t, srv, "alice", preparePath, `{"image":"`+image+`"}`)
}

func prepared(t *testing.T, resp *http.Response) nodeapi.PrepareState {
	t.Helper()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var out nodeapi.PrepareResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	return out.State
}

func micadPulls(rt *fakeRuntime, image string) int {
	n := 0
	for _, c := range rt.callsMade() {
		if c == "PullImage "+image {
			n++
		}
	}
	return n
}

func TestPrepareFetchesTheImageIntoContainerdAndThenMicad(t *testing.T) {
	srv, rt, images, _ := prepareNode(t)
	before := len(rt.callsMade())

	assert.Equal(t, nodeapi.PrepareReady, prepared(t, prepare(t, srv, preparedImage)))

	pulls, _ := images.seen()
	assert.Equal(t, []string{"mica-light " + preparedImage}, pulls)
	assert.Equal(t, []string{"puller"}, images.users)
	assert.NotContains(t, images.micadAtPull[before:], "PullImage "+preparedImage, "containerd is asked first")
	assert.Equal(t, 1, micadPulls(rt, preparedImage))
	rt.mu.Lock()
	defer rt.mu.Unlock()
	assert.Equal(t, "puller", rt.pullCreds[len(rt.pullCreds)-1]["registry.example"].GetUsername())
}

func TestPrepareOfARunningFetchAnswersPreparingAndJoinsIt(t *testing.T) {
	srv, _, images, shim := prepareNode(t)
	shim.prepareWait = 10 * time.Millisecond
	images.hold = make(chan struct{})

	assert.Equal(t, nodeapi.PreparePreparing, prepared(t, prepare(t, srv, preparedImage)))
	assert.Equal(t, nodeapi.PreparePreparing, prepared(t, prepare(t, srv, preparedImage)))
	close(images.hold)

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var out nodeapi.PrepareResponse
		require.NoError(c, json.NewDecoder(prepare(t, srv, preparedImage).Body).Decode(&out))
		assert.Equal(c, nodeapi.PrepareReady, out.State)
	}, 10*time.Second, 10*time.Millisecond)
	pulls, _ := images.seen()
	assert.Len(t, pulls, 1)
}

func TestPrepareOfAnotherImageEndsTheFetchThatRuns(t *testing.T) {
	srv, _, images, shim := prepareNode(t)
	shim.prepareWait = 10 * time.Millisecond
	images.hold = make(chan struct{})
	other := "registry.example/ws/next@" + testDigest

	prepared(t, prepare(t, srv, preparedImage))
	prepared(t, prepare(t, srv, other))

	assert.Eventually(t, func() bool {
		_, ended := images.seen()
		return slices.Equal(ended, []string{preparedImage})
	}, 10*time.Second, time.Millisecond)
}

func TestPrepareAnswersAFailedFetchAndTheNextCallFetchesAgain(t *testing.T) {
	srv, rt, images, _ := prepareNode(t)
	images.err = errors.New("manifest unknown")

	p := problemOf(t, prepare(t, srv, preparedImage))

	assert.Equal(t, nodeapi.NewProblem(nodeapi.ProblemRuntimeFailed, "", "").Type, p.Type)
	assert.Contains(t, p.Detail, "containerd: manifest unknown")
	assert.Zero(t, micadPulls(rt, preparedImage))
	images.mu.Lock()
	images.err = nil
	images.mu.Unlock()
	assert.Equal(t, nodeapi.PrepareReady, prepared(t, prepare(t, srv, preparedImage)))
	pulls, _ := images.seen()
	assert.Len(t, pulls, 2)
}

func TestPrepareRefuses(t *testing.T) {
	srv, _, images, shim := prepareNode(t)
	assert.Equal(t, http.StatusForbidden, call(t, srv, "bob", preparePath, `{"image":"`+preparedImage+`"}`).StatusCode)
	for _, image := range []string{"", "registry.example/ws/base:latest"} {
		assert.Equal(t, http.StatusBadRequest, prepare(t, srv, image).StatusCode, image)
	}
	shim.SetImageStore(nil)
	assert.Equal(t, http.StatusServiceUnavailable, prepare(t, srv, preparedImage).StatusCode)
	pulls, _ := images.seen()
	assert.Empty(t, pulls)
}

type fakeCRI struct {
	criv1.UnimplementedImageServiceServer
	asked chan *criv1.PullImageRequest
}

func (f fakeCRI) PullImage(_ context.Context, req *criv1.PullImageRequest) (*criv1.PullImageResponse, error) {
	f.asked <- req
	return &criv1.PullImageResponse{ImageRef: req.GetImage().GetImage()}, nil
}

func TestCRIImagesAsksContainerdToPullWithTheCredential(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "c.sock")
	l, err := net.Listen("unix", socket)
	require.NoError(t, err)
	cri := fakeCRI{asked: make(chan *criv1.PullImageRequest, 1)}
	srv := grpc.NewServer()
	criv1.RegisterImageServiceServer(srv, cri)
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(srv.Stop)
	images, err := DialCRIImages(socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = images.Close() })

	require.NoError(t, images.PullImage(t.Context(), preparedImage, "mica-light", &v1alpha2.RegistryCredential{Username: "puller", Password: "p", IdentityToken: "i"}))

	got := <-cri.asked
	assert.Equal(t, preparedImage, got.GetImage().GetImage())
	assert.Equal(t, "mica-light", got.GetImage().GetRuntimeHandler())
	assert.Equal(t, []string{"puller", "p", "i"}, []string{got.GetAuth().GetUsername(), got.GetAuth().GetPassword(), got.GetAuth().GetIdentityToken()})
}
