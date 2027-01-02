package door

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/garamsh/sluice/egressapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mica/host/internal/node"
)

// fakeAPI answers one Pod and the handler of each RuntimeClass.
type fakeAPI struct {
	pod      *node.Pod
	err      error
	handlers map[string]string
}

func (f *fakeAPI) Pod(context.Context, string, string) (node.Pod, error) {
	if f.err != nil {
		return node.Pod{}, f.err
	}
	if f.pod == nil {
		return node.Pod{}, node.ErrPodNotFound
	}
	return *f.pod, nil
}

func (f *fakeAPI) RuntimeHandler(_ context.Context, class string) (string, error) {
	handler, ok := f.handlers[class]
	if !ok {
		return "", errors.New("the API server is away")
	}
	return handler, nil
}

// fakeGateway listens, as sluice does, on the socket of each door it is told of, with the mode sluice
// makes it with, and closes one it is told of no more.
type fakeGateway struct {
	t      *testing.T
	driver *Driver
	err    error

	mu    sync.Mutex
	opens map[string][]net.Listener
}

func (g *fakeGateway) Sync(context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.err != nil {
		return g.err
	}
	doors := map[string]bool{}
	for _, d := range g.driver.Doors() {
		doors[d.ID] = true
		if g.opens[d.ID] != nil {
			continue
		}
		for _, socket := range []string{d.Socket, d.LLMSocket} {
			lis, err := net.Listen("unix", socket)
			require.NoError(g.t, err)
			require.NoError(g.t, os.Chmod(socket, 0o600))
			g.opens[d.ID] = append(g.opens[d.ID], lis)
		}
	}
	for id := range g.opens {
		if !doors[id] {
			g.end(id)
		}
	}
	return nil
}

func (g *fakeGateway) ServeDoor(ctx context.Context, id string) error {
	if err := g.Sync(ctx); err != nil {
		return err
	}
	return g.driver.Unlock(id)
}

func (g *fakeGateway) close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for id := range g.opens {
		g.end(id)
	}
}

func (g *fakeGateway) end(id string) {
	for _, lis := range g.opens[id] {
		_ = lis.Close()
	}
	delete(g.opens, id)
}

// fakeMounter keeps which door is mounted at which volume.
type fakeMounter struct {
	at  map[volume]string
	err error
}

func (m *fakeMounter) mount(id string, v volume) error {
	if m.err != nil {
		return m.err
	}
	m.at[v] = id
	return nil
}

func (m *fakeMounter) unmount(v volume) error {
	if m.err != nil {
		return m.err
	}
	delete(m.at, v)
	return nil
}

// fixture is a node with the Pod testPod.
type fixture struct {
	opts    Options
	api     *fakeAPI
	gateway *fakeGateway
	mounts  *fakeMounter
	driver  *Driver
	server  server
}

func newFixture(t *testing.T) *fixture {
	// A socket's path is at most 107 bytes long, which t.TempDir's may pass.
	dir, err := os.MkdirTemp("", "door")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, os.RemoveAll(dir)) })
	pod := testPod()
	f := &fixture{
		opts:    Options{KubeletRoot: testRoot, Dir: filepath.Join(dir, "run"), StateDir: filepath.Join(dir, "state"), Node: "node-1", VMHandlers: []string{"mica-light"}},
		api:     &fakeAPI{pod: &pod, handlers: map[string]string{"light": "mica-light", "plain": "runc"}},
		gateway: &fakeGateway{t: t, opens: map[string][]net.Listener{}},
		mounts:  &fakeMounter{at: map[volume]string{}},
	}
	t.Cleanup(f.gateway.close)
	f.restart(t)
	return f
}

// restart starts the node agent's driver anew over what it left.
func (f *fixture) restart(t *testing.T) {
	driver, err := New(f.opts, f.api, f.api, f.gateway, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	driver.mounts = f.mounts
	f.driver, f.server, f.gateway.driver = driver, server{driver: driver}, driver
}

func (f *fixture) publish(t *testing.T) {
	t.Helper()
	_, err := f.server.NodePublishVolume(t.Context(), publishRequest())
	require.NoError(t, err)
}

func (f *fixture) unpublish(t *testing.T) error {
	t.Helper()
	_, err := f.server.NodeUnpublishVolume(t.Context(), &csi.NodeUnpublishVolumeRequest{VolumeId: "csi-1", TargetPath: testPath})
	return err
}

// requireNothingLeft fails the test while anything of the door is left on the node.
func (f *fixture) requireNothingLeft(t *testing.T) {
	t.Helper()
	assert.Empty(t, f.driver.Doors())
	assert.Empty(t, f.mounts.at)
	assert.Empty(t, f.gateway.opens)
	for _, dir := range []string{f.opts.Dir, f.opts.StateDir} {
		left, err := os.ReadDir(dir)
		if !errors.Is(err, fs.ErrNotExist) {
			require.NoError(t, err)
		}
		assert.Empty(t, left, dir)
	}
}

var gatewayVolume = volume{PodUID: testUID, Name: "gateway"}

func TestDriver_OpensADoorForItsContainerAlone(t *testing.T) {
	f := newFixture(t)
	f.publish(t)

	doors := f.driver.Doors()
	require.Len(t, doors, 1)
	door := doors[0]
	assert.Regexp(t, "^c-[0-9a-f]{40}$", door.ID)
	assert.Equal(t, node.Door{
		ID: door.ID, Policy: "web",
		Container: egressapi.Container{PodUID: testUID, Name: "app", Namespace: "team-a", Pod: "app-1"},
		Socket:    filepath.Join(f.opts.Dir, door.ID, "gateway.sock"),
		LLMSocket: filepath.Join(f.opts.Dir, door.ID, "llm.sock"),
	}, door)
	assert.Equal(t, map[volume]string{gatewayVolume: door.ID}, f.mounts.at)
	for path, want := range map[string]fs.FileMode{
		f.opts.Dir:                fs.ModeDir | 0o700,
		filepath.Dir(door.Socket): fs.ModeDir | 0o755,
		door.Socket:               fs.ModeSocket | 0o666,
		door.LLMSocket:            fs.ModeSocket | 0o666,
	} {
		info, err := os.Lstat(path)
		require.NoError(t, err)
		assert.Equal(t, want, info.Mode(), path)
	}

	f.publish(t)
	assert.Equal(t, doors, f.driver.Doors(), "the kubelet may ask again")

	require.NoError(t, f.unpublish(t))
	f.requireNothingLeft(t)
	assert.NoError(t, f.unpublish(t), "a door that is gone is no failure")
}

func TestDriver_IDIsOfThePodAndTheContainer(t *testing.T) {
	id := func(uid, container string) string {
		return record{Volume: volume{PodUID: uid, Name: "gateway"}, Container: container}.id()
	}
	assert.Equal(t, id("a", "app"), id("a", "app"))
	assert.NotEqual(t, id("a", "app"), id("b", "app"))
	assert.NotEqual(t, id("a", "app"), id("a", "side"))
	assert.NotEqual(t, id("a", "b-app"), id("a-b", "app"))
}

func TestDriver_RefusesAPublish(t *testing.T) {
	class := func(name string) func(*fixture) {
		return func(f *fixture) { f.api.pod.Spec.RuntimeClassName = &name }
	}
	for name, c := range map[string]struct {
		change func(*fixture)
		code   codes.Code
		want   string
	}{
		"a Pod that is gone":          {func(f *fixture) { f.api.pod = nil }, codes.NotFound, ""},
		"an API server away":          {func(f *fixture) { f.api.err = errors.New("away") }, codes.Unavailable, "away"},
		"a Pod that may not have it":  {func(f *fixture) { f.api.pod.Spec.NodeName = "node-2" }, codes.InvalidArgument, "not on this one"},
		"a VM":                        {class("light"), codes.InvalidArgument, "is a VM"},
		"a class that cannot be read": {class("unknown"), codes.Unavailable, "RuntimeClass unknown"},
		"a gateway away":              {func(f *fixture) { f.gateway.err = errors.New("no gateway") }, codes.Unavailable, "no gateway"},
		"a mount that fails":          {func(f *fixture) { f.mounts.err = errors.New("no mount") }, codes.Unavailable, "no mount"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			c.change(f)
			_, err := f.server.NodePublishVolume(t.Context(), publishRequest())
			assert.Equal(t, c.code, status.Code(err))
			assert.ErrorContains(t, err, c.want)
			assert.Empty(t, f.mounts.at)
		})
	}

	f := newFixture(t)
	class("plain")(f)
	f.publish(t)
}

func TestDriver_ATroubledPublishSucceedsLaterAndIsTakenAwayWhole(t *testing.T) {
	f := newFixture(t)
	f.gateway.err = errors.New("no gateway")
	_, err := f.server.NodePublishVolume(t.Context(), publishRequest())
	require.Error(t, err)
	f.gateway.err = nil
	f.publish(t)

	f.gateway.err = errors.New("no gateway")
	require.NoError(t, f.unpublish(t), "a gateway that is away holds no Pod's end up")
	assert.Empty(t, f.mounts.at)
	assert.Empty(t, f.driver.Doors())
	f.gateway.err = nil
	require.NoError(t, f.gateway.Sync(t.Context()))
	f.requireNothingLeft(t)
}

func TestDriver_AFailedUnmountIsTriedAgainWithTheSocketGone(t *testing.T) {
	f := newFixture(t)
	f.publish(t)
	f.mounts.err = errors.New("busy")
	require.Error(t, f.unpublish(t))
	assert.Empty(t, f.gateway.opens)
	assert.Empty(t, f.driver.Doors(), "no table holds a door that is being taken away")

	f.restart(t)
	f.mounts.err = nil
	require.NoError(t, f.unpublish(t))
	f.requireNothingLeft(t)
}

func TestDriver_KeepsItsDoorsOverARestartAndMakesTheirDirectoriesAnew(t *testing.T) {
	f := newFixture(t)
	f.publish(t)
	before := f.driver.Doors()

	// A reboot empties /run and ends the gateway.
	f.gateway.close()
	require.NoError(t, os.RemoveAll(f.opts.Dir))
	require.NoError(t, os.WriteFile(filepath.Join(f.opts.StateDir, "broken.json"), []byte("{"), 0o600))
	f.restart(t)
	require.NoError(t, f.gateway.Sync(t.Context()))
	assert.Equal(t, before, f.driver.Doors())
	assert.FileExists(t, before[0].Socket)
}

func TestDriver_HoldsNoMoreDoorsThanANodeMayHave(t *testing.T) {
	f := newFixture(t)
	for i := range node.MaxDoors - 1 {
		f.driver.hold(record{Volume: volume{PodUID: fmt.Sprintf("uid-%d", i), Name: "gateway"}, Container: "app"})
	}
	f.publish(t)
	require.Len(t, f.driver.Doors(), node.MaxDoors)
	f.publish(t)

	other := publishRequest()
	other.TargetPath = strings.Replace(other.GetTargetPath(), "/gateway/", "/other/", 1)
	f.api.pod.Spec.Volumes = append(f.api.pod.Spec.Volumes, doorVolume("other"))
	f.api.pod.Spec.Containers = append(f.api.pod.Spec.Containers, corev1.Container{Name: "other", VolumeMounts: []corev1.VolumeMount{{Name: "other", MountPath: "/x"}}})
	_, err := f.server.NodePublishVolume(t.Context(), other)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.ErrorContains(t, err, "it may have no more")
	assert.Len(t, f.driver.Doors(), node.MaxDoors, "the doors it has stay")

	require.NoError(t, f.unpublish(t))
	_, err = f.server.NodePublishVolume(t.Context(), other)
	assert.NoError(t, err, "the kubelet asks again")
}

func TestDriver_SweepTakesAwayADirectoryThatIsNoDoors(t *testing.T) {
	f := newFixture(t)
	f.publish(t)
	door := f.driver.Doors()[0]
	stray := filepath.Join(f.opts.Dir, "c-of-a-broken-record")
	require.NoError(t, os.Mkdir(stray, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(stray, "gateway.sock"), nil, 0o600))
	f.driver.sweep(t.Context())
	assert.NoDirExists(t, stray)
	assert.FileExists(t, door.Socket)
}

func TestDriver_SweepTakesAwayTheDoorsOfPodsThatAreGone(t *testing.T) {
	f := newFixture(t)
	f.publish(t)

	f.driver.sweep(t.Context())
	assert.Len(t, f.driver.Doors(), 1, "its Pod is there")
	f.api.err = errors.New("away")
	f.driver.sweep(t.Context())
	assert.Len(t, f.driver.Doors(), 1, "nobody said its Pod is gone")
	f.api.err = nil

	f.api.pod.UID = "another"
	f.driver.sweep(t.Context())
	f.requireNothingLeft(t)

	f.api.pod.UID = testUID
	f.publish(t)
	f.api.pod = nil
	f.driver.sweep(t.Context())
	f.requireNothingLeft(t)
}

func TestDriver_UnlockLeavesWhatIsNoSocket(t *testing.T) {
	for name, socket := range map[string]func(node.Door) string{
		"the proxy's":     func(d node.Door) string { return d.Socket },
		"the model APIs'": func(d node.Door) string { return d.LLMSocket },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.publish(t)
			path := socket(f.driver.Doors()[0])
			outside := filepath.Join(filepath.Dir(f.opts.Dir), "outside")
			require.NoError(t, os.WriteFile(outside, nil, 0o600))
			require.NoError(t, os.Remove(path))
			require.NoError(t, os.Symlink(outside, path))

			_, err := f.server.NodePublishVolume(t.Context(), publishRequest())
			assert.ErrorContains(t, err, "is no socket")
			info, err := os.Stat(outside)
			require.NoError(t, err)
			assert.Equal(t, fs.FileMode(0o600), info.Mode())
		})
	}
}

func TestDriver_TrustPutsTheCertificateInTheDoor(t *testing.T) {
	f := newFixture(t)
	f.publish(t)
	door := f.driver.Doors()[0]
	path := filepath.Join(filepath.Dir(door.Socket), "ca.pem")
	assert.NoFileExists(t, path)
	for _, certificate := range []string{"first", "second", "second"} {
		require.NoError(t, f.driver.Trust(door.ID, certificate))
		held, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, certificate, string(held))
		info, err := os.Lstat(path)
		require.NoError(t, err)
		assert.Equal(t, fs.FileMode(0o644), info.Mode(), "the container's user may read it")
	}
	left, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	assert.Len(t, left, 3, "the two sockets and the certificate")
	for range 2 {
		require.NoError(t, f.driver.Trust(door.ID, ""))
		assert.NoFileExists(t, path)
	}
	assert.FileExists(t, door.Socket)
	require.NoError(t, f.unpublish(t))
	f.requireNothingLeft(t)
}

func TestDriver_TrustWritesNowhereButInADoor(t *testing.T) {
	f := newFixture(t)
	f.publish(t)
	door := f.driver.Doors()[0]
	outside := filepath.Join(filepath.Dir(f.opts.Dir), "outside")
	require.NoError(t, os.Mkdir(outside, 0o700))
	dir := filepath.Dir(door.Socket)
	require.NoError(t, os.Rename(dir, dir+"-was"))
	require.NoError(t, os.Symlink(outside, dir))
	assert.Error(t, f.driver.Trust(door.ID, "certificate"))
	left, err := os.ReadDir(outside)
	require.NoError(t, err)
	assert.Empty(t, left)
}

func TestDriver_UnpublishRefusesAnotherPath(t *testing.T) {
	f := newFixture(t)
	f.publish(t)
	_, err := f.server.NodeUnpublishVolume(t.Context(), &csi.NodeUnpublishVolumeRequest{VolumeId: "csi-1", TargetPath: "/etc"})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	assert.Len(t, f.driver.Doors(), 1)
}

func TestNew_RefusesAKubeletRootThatIsNoCleanPath(t *testing.T) {
	for _, root := range []string{"", "var/lib/kubelet", "/var/lib/kubelet/", "/var/../var/lib/kubelet"} {
		_, err := New(Options{KubeletRoot: root, StateDir: t.TempDir(), Node: "node-1"}, nil, nil, nil, slog.New(slog.DiscardHandler))
		assert.ErrorContains(t, err, "kubelet's root directory")
	}
}
