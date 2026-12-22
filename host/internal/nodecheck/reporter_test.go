package nodecheck

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// fakeNode is a Node's runtime and its conditions by type.
type fakeNode struct {
	runtime    Runtime
	conditions map[string]corev1.NodeCondition
	readErr    error
	writes     int
}

func (f *fakeNode) NodeState(_ context.Context, name, conditionType string) (NodeState, error) {
	if f.readErr != nil {
		return NodeState{}, f.readErr
	}
	state := NodeState{Runtime: f.runtime}
	if c, ok := f.conditions[conditionType]; ok {
		state.Condition = &c
	}
	return state, nil
}

func (f *fakeNode) SetNodeCondition(_ context.Context, name string, c corev1.NodeCondition) error {
	f.writes++
	f.conditions[string(c.Type)] = c
	return nil
}

func testHost() Host {
	return Host{Machine: "x86_64", Root: fstest.MapFS{
		"proc/modules":                     {Data: []byte("kvm 1 0 - Live 0x0\ntun 1 0 - Live 0x0\nvhost_vsock 1 0 - Live 0x0\nnf_tables 1 0 - Live 0x0\n")},
		"sys/fs/cgroup/cgroup.controllers": {Data: []byte("cpu memory\n")},
	}}
}

func TestRoundKeepsTheTransitionTimeWhileTheStatusHolds(t *testing.T) {
	node := &fakeNode{runtime: Runtime{Version: "containerd://2.1.4"}, conditions: map[string]corev1.NodeCondition{
		"Ready": {Type: corev1.NodeReady, Status: corev1.ConditionTrue},
	}}
	r := NewReporter(testHost(), node, "node-1", 0, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t0 := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return t0 }

	require.NoError(t, r.Round(context.Background()))
	first := node.conditions[ConditionType]
	assert.Equal(t, corev1.ConditionFalse, first.Status, "the test host has no /dev/kvm")
	assert.Equal(t, ReasonNotMet, first.Reason)
	assert.Contains(t, first.Message, "/dev/kvm: there is no /dev/kvm")
	assert.Equal(t, metav1.NewTime(t0), first.LastTransitionTime)

	r.now = func() time.Time { return t0.Add(5 * time.Minute) }
	require.NoError(t, r.Round(context.Background()))
	second := node.conditions[ConditionType]
	assert.Equal(t, metav1.NewTime(t0), second.LastTransitionTime, "the status did not change")
	assert.Equal(t, metav1.NewTime(t0.Add(5*time.Minute)), second.LastHeartbeatTime)

	h := testHost()
	h.Root.(fstest.MapFS)["dev/kvm"] = &fstest.MapFile{Mode: fs.ModeDevice | fs.ModeCharDevice | 0o660}
	r.host = h
	r.now = func() time.Time { return t0.Add(10 * time.Minute) }
	require.NoError(t, r.Round(context.Background()))
	third := node.conditions[ConditionType]
	assert.Equal(t, corev1.ConditionTrue, third.Status)
	assert.Equal(t, metav1.NewTime(t0.Add(10*time.Minute)), third.LastTransitionTime, "the status changed")

	assert.Equal(t, corev1.ConditionTrue, node.conditions["Ready"].Status, "the kubelet's condition is left")
	assert.Equal(t, 3, node.writes)
}

func TestRoundWritesNothingWhenTheNodeCannotBeRead(t *testing.T) {
	node := &fakeNode{readErr: errors.New("forbidden"), conditions: map[string]corev1.NodeCondition{}}
	r := NewReporter(testHost(), node, "node-1", 0, slog.New(slog.NewTextHandler(io.Discard, nil)))

	err := r.Round(context.Background())

	require.ErrorContains(t, err, "read the Node node-1: forbidden")
	assert.Zero(t, node.writes)
}
