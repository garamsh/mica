package node

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

type pullRecord struct {
	pod, reason, message string
	warning              bool
}

type fakePullEvents struct {
	mu   sync.Mutex
	seen []pullRecord
}

func (f *fakePullEvents) RecordPodEvent(_ context.Context, namespace, name, uid, reason, message string, warning bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, pullRecord{namespace + "/" + name + "/" + uid, reason, message, warning})
	return nil
}

func (f *fakePullEvents) events() []pullRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]pullRecord(nil), f.seen...)
}

var pulledRef = &v1alpha2.ImageRef{Repository: "registry.example/ws/base", Digest: testDigest}

// pullFixture is a shim whose pull of pulledRef the test holds until release is
// closed, with its events reported at once.
func pullFixture(t *testing.T, release uint32) (*fakeRuntime, *Shim, v1alpha2.RuntimeServiceClient, *fakePullEvents, chan struct{}) {
	t.Helper()
	rt := newFakeRuntime()
	held := make(chan struct{})
	rt.set(func() { rt.holdPull, rt.release = held, release })
	rt.set(func() { rt.imagePull = &v1alpha2.ImagePull{LayerBytesRead: 40 << 20, LayerBytesTotal: 176 << 20} })
	runtime := rt.serve(t)
	_, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, runtime)
	events := &fakePullEvents{}
	shim.SetPullEvents(events)
	shim.pullReportAfter, shim.pullReportEvery = time.Millisecond, time.Millisecond
	return rt, shim, runtime, events, held
}

var pullingPod = pod{Namespace: "team-a", Name: "ws-1", UID: "uid-1"}

const pulling = "pulling image registry.example/ws/base@" + testDigest

func TestARunningPullIsReportedOnThePod(t *testing.T) {
	for name, c := range map[string]struct {
		release uint32
		want    string
	}{
		"with how far it is":                    {pullProgressRelease, pulling + ": 40 of 176 MiB of its layers read"},
		"by a micad that does not tell how far": {pullProgressRelease - 1, pulling},
	} {
		t.Run(name, func(t *testing.T) {
			_, shim, runtime, events, held := pullFixture(t, c.release)
			done := make(chan error, 1)
			go func() { done <- shim.pullImage(t.Context(), runtime, pullingPod, pulledRef) }()

			require.Eventually(t, func() bool { return len(events.events()) > 0 }, 10*time.Second, time.Millisecond)
			close(held)

			require.NoError(t, <-done)
			assert.Equal(t, pullRecord{"team-a/ws-1/uid-1", "PullingImage", c.want, false}, events.events()[0])
		})
	}
}

func TestAnAttemptThatGivesUpSaysThePullGoesOn(t *testing.T) {
	_, shim, runtime, events, _ := pullFixture(t, pullProgressRelease)
	shim.pullReportAfter = time.Hour
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	err := shim.pullImage(ctx, runtime, pullingPod, pulledRef)

	want := "this attempt gave up before image registry.example/ws/base@" + testDigest + " was pulled; a pull that runs on the node goes on, and a later attempt joins it or follows it"
	assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
	assert.Equal(t, want, status.Convert(err).Message())
	assert.Equal(t, []pullRecord{{"team-a/ws-1/uid-1", "PullingImage", want, true}}, events.events())
}

// endedRuntime answers each pull that time ran out.
type endedRuntime struct{ v1alpha2.RuntimeServiceClient }

func (endedRuntime) PullImage(context.Context, *v1alpha2.PullImageRequest, ...grpc.CallOption) (*v1alpha2.PullImageResponse, error) {
	return nil, status.Error(codes.DeadlineExceeded, "stream terminated by RST_STREAM")
}

// The runtime keeps the attempt's deadline, and its answer can come before the
// attempt's context has ended.
func TestARuntimeThatSaysTimeRanOutAtTheDeadlineIsTheAttemptGivingUp(t *testing.T) {
	for name, c := range map[string]struct {
		left     time.Duration
		reported int
	}{
		"at the deadline":                         {500 * time.Millisecond, 1},
		"the runtime's own bound, long before it": {time.Hour, 0},
	} {
		t.Run(name, func(t *testing.T) {
			_, shim, _, events, _ := pullFixture(t, pullProgressRelease)
			shim.pullReportAfter = time.Hour
			ctx, cancel := context.WithTimeout(t.Context(), c.left)
			defer cancel()

			err := shim.pullImage(ctx, endedRuntime{}, pullingPod, pulledRef)

			assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
			assert.Len(t, events.events(), c.reported)
		})
	}
}

func TestARunningPullIsReportedAgainWithHowFarItIsUntilItEnds(t *testing.T) {
	rt, shim, runtime, events, held := pullFixture(t, pullProgressRelease)
	done := make(chan error, 1)
	go func() { done <- shim.pullImage(t.Context(), runtime, pullingPod, pulledRef) }()
	require.Eventually(t, func() bool { return len(events.events()) > 0 }, 10*time.Second, time.Millisecond)

	rt.mu.Lock()
	rt.imagePull = &v1alpha2.ImagePull{LayerBytesRead: 90 << 20, LayerBytesTotal: 176 << 20}
	rt.mu.Unlock()

	assert.Eventually(t, func() bool {
		seen := events.events()
		return seen[len(seen)-1].message == pulling+": 90 of 176 MiB of its layers read"
	}, 10*time.Second, time.Millisecond)
	close(held)
	require.NoError(t, <-done)
	reported := len(events.events())
	assert.Never(t, func() bool { return len(events.events()) > reported }, 200*time.Millisecond, 10*time.Millisecond)
}

// Each report is an event, so they are spaced out as a pull goes on.
func TestTheReportsOfAPullGrowApart(t *testing.T) {
	_, shim, runtime, events, held := pullFixture(t, pullProgressRelease)
	shim.pullReportEvery = 20 * time.Millisecond
	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- shim.pullImage(t.Context(), runtime, pullingPod, pulledRef) }()

	require.Eventually(t, func() bool { return len(events.events()) >= 4 }, 10*time.Second, time.Millisecond)
	// The waits after the first report double: 20, 40 and 80 milliseconds.
	assert.GreaterOrEqual(t, time.Since(start), 140*time.Millisecond)
	close(held)
	require.NoError(t, <-done)
}

func TestAPullGivenUpBecauseItsPodIsGoneWarnsNobody(t *testing.T) {
	_, shim, runtime, events, _ := pullFixture(t, pullProgressRelease)
	shim.pullReportAfter = time.Hour
	shim.pods = &fakePods{}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	require.Error(t, shim.pullImage(ctx, runtime, pullingPod, pulledRef))

	assert.Empty(t, events.events())
}

func TestAPullIsFirstReportedAfterFiveSecondsAndThenAfterThirty(t *testing.T) {
	rt := newFakeRuntime()
	_, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))

	assert.Equal(t, 5*time.Second, shim.pullReportAfter)
	assert.Equal(t, 30*time.Second, shim.pullReportEvery)
}
