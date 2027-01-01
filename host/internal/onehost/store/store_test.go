package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/agent-sandbox/api/v1beta1"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/host/internal/onehost/admission"
	"github.com/garamsh/mica/lib/nodeapi"
)

var ws = nodeapi.Sandbox{Namespace: "team-a", Name: "ws-1"}

func anything(*v1beta1.Sandbox, bool) error { return nil }

func wanted() *v1beta1.Sandbox {
	s := &v1beta1.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: ws.Namespace, Name: ws.Name, Labels: map[string]string{"a": "1"}}}
	s.Spec.PodTemplate.ObjectMeta.Annotations = map[string]string{"x": "y"}
	s.Spec.PodTemplate.Spec.Containers = []corev1.Container{{Name: "ws", Image: "img"}}
	return s
}

func opened(t *testing.T) (*Store, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "sandboxes")
	return openedAt(t, dir), dir
}

func openedAt(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(dir)
	require.NoError(t, err)
	t.Cleanup(s.Close)
	return s
}

func put(t *testing.T, s *Store, asked *v1beta1.Sandbox) *v1beta1.Sandbox {
	t.Helper()
	kept, _, err := s.Put(asked, anything)
	require.NoError(t, err)
	return kept
}

func TestPut_IsKeptAcrossARestartAndRepeats(t *testing.T) {
	s, dir := opened(t)
	first, made, err := s.Put(wanted(), anything)
	require.NoError(t, err)
	assert.True(t, made)
	assert.NotEmpty(t, first.UID)
	assert.Equal(t, "Sandbox", first.Kind)
	again, made, err := s.Put(wanted(), anything)
	require.NoError(t, err)
	assert.False(t, made)
	assert.Equal(t, first, again, "a put that changes nothing is no new version")

	require.NoError(t, s.SetContainer(ws, first.UID, "ws", Container{Attempt: 2}))
	_, err = Open(dir)
	require.ErrorContains(t, err, "another program keeps its Sandboxes here")
	s.Close()
	reopened := openedAt(t, dir)
	kept, err := reopened.Get(ws)
	require.NoError(t, err)
	assert.True(t, equality.Semantic.DeepEqual(first, kept), "%v is %v", kept, first)
	assert.Equal(t, map[string]Container{"ws": {Attempt: 2}}, reopened.Containers(ws, first.UID))
	assert.Nil(t, reopened.Containers(ws, "another"), "an earlier Sandbox of the name has none of them")
	require.ErrorIs(t, reopened.SetContainer(ws, "another", "ws", Container{}), node.ErrSandboxNotFound)
	assert.Len(t, reopened.List(""), 1)
	assert.Empty(t, reopened.List("team-b"))
}

func TestPut_ChangesOnlyWhatMayChange(t *testing.T) {
	s, _ := opened(t)
	first := put(t, s, wanted())
	asked := wanted()
	asked.Labels, asked.Annotations, asked.Spec.OperatingMode = map[string]string{"b": "2"}, map[string]string{"n": "v"}, v1beta1.SandboxOperatingModeSuspended
	next := put(t, s, asked)
	assert.Equal(t, asked.Labels, next.Labels)
	assert.Equal(t, asked.Annotations, next.Annotations)
	assert.Equal(t, v1beta1.SandboxOperatingModeSuspended, next.Spec.OperatingMode)
	assert.Equal(t, first.UID, next.UID)
	assert.NotEqual(t, first.ResourceVersion, next.ResourceVersion)

	asked.Spec.PodTemplate.Spec.Containers[0].Image = "other"
	var refused *RefusedError
	_, _, err := s.Put(asked, anything)
	require.ErrorAs(t, err, &refused)
	require.Len(t, refused.Refusals, 1)
	assert.Equal(t, "spec.podTemplate", refused.Refusals[0].Field)
	kept, err := s.Get(ws)
	require.NoError(t, err)
	assert.Equal(t, next, kept)
}

func TestPut_ThatIsRefusedMakesNothing(t *testing.T) {
	s, dir := opened(t)
	_, _, err := s.Put(wanted(), func(_ *v1beta1.Sandbox, there bool) error {
		assert.False(t, there)
		return &RefusedError{Refusals: []admission.Refusal{{Field: "spec.x", Reason: "no"}}}
	})
	require.EqualError(t, err, "spec.x: no")
	_, err = s.Get(ws)
	require.ErrorIs(t, err, node.ErrSandboxNotFound)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestPut_HoldsTheObjectItNames(t *testing.T) {
	s, _ := opened(t)
	asked := wanted()
	asked.UID = "one-that-is-gone"
	_, _, err := s.Put(asked, anything)
	require.ErrorIs(t, err, node.ErrSandboxConflict, "no object has the uid")

	first := put(t, s, wanted())
	put(t, s, first)
	_, err = s.SetConditions(t.Context(), ws, first.ResourceVersion, []metav1.Condition{{Type: "Ready"}})
	require.NoError(t, err)
	_, _, err = s.Put(first, anything)
	require.ErrorIs(t, err, node.ErrSandboxConflict, "it has changed since")
}

func TestPut_LeavesWhatIsTheHosts(t *testing.T) {
	s, _ := opened(t)
	first := put(t, s, wanted())
	value := "https://here"
	version, err := s.SetAnnotation(t.Context(), ws, first.ResourceVersion, "sandbox.garam.sh/own", &value)
	require.NoError(t, err)
	_, err = s.SetConditions(t.Context(), ws, version, []metav1.Condition{{Type: "Ready"}})
	require.NoError(t, err)

	// Both a put of the whole object as it was read and one from a file.
	read, err := s.Get(ws)
	require.NoError(t, err)
	assert.Equal(t, value, read.Annotations["sandbox.garam.sh/own"])
	for name, asked := range map[string]*v1beta1.Sandbox{"read": read, "file": wanted()} {
		_, _, err = s.Put(asked, func(asked *v1beta1.Sandbox, there bool) error {
			assert.True(t, there)
			assert.NotContains(t, asked.Annotations, "sandbox.garam.sh/own", "%s: what the host wrote is not asked for", name)
			return nil
		})
		require.NoError(t, err)
		kept, err := s.Get(ws)
		require.NoError(t, err)
		assert.Equal(t, read, kept, name)
	}

	version, err = s.SetAnnotation(t.Context(), ws, read.ResourceVersion, "sandbox.garam.sh/own", nil)
	require.NoError(t, err)
	kept, err := s.Get(ws)
	require.NoError(t, err)
	assert.Empty(t, kept.Annotations)
	assert.Equal(t, version, kept.ResourceVersion)
}

func TestDelete_IsBegunOnceAndEndsAtRemove(t *testing.T) {
	s, dir := opened(t)
	first := put(t, s, wanted())
	going, err := s.Delete(ws)
	require.NoError(t, err)
	require.NotNil(t, going.DeletionTimestamp)
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	again, err := s.Delete(ws)
	require.NoError(t, err)
	assert.Equal(t, going, again)
	_, _, err = s.Put(wanted(), anything)
	require.ErrorIs(t, err, ErrDeleting)

	require.NoError(t, s.Remove(ws, "another"), "one that is not it")
	s.Close()
	s = openedAt(t, dir)
	kept, err := s.Get(ws)
	require.NoError(t, err)
	assert.NotNil(t, kept.DeletionTimestamp, "a delete that was begun goes on after a restart")

	require.NoError(t, s.Remove(ws, first.UID))
	_, err = s.Delete(ws)
	require.ErrorIs(t, err, node.ErrSandboxNotFound)
	s.Close()
	s = openedAt(t, dir)
	assert.Empty(t, s.List(""))
	second := put(t, s, wanted())
	assert.NotEqual(t, first.UID, second.UID)
}

func TestSetConditions_DoesNotUndoAnothersWrite(t *testing.T) {
	s, _ := opened(t)
	first := put(t, s, wanted())
	version, err := s.SetConditions(t.Context(), ws, first.ResourceVersion, []metav1.Condition{{Type: "Ready"}})
	require.NoError(t, err)
	_, err = s.SetConditions(t.Context(), ws, first.ResourceVersion, nil)
	require.ErrorIs(t, err, node.ErrSandboxConflict)
	require.NoError(t, s.SetContainer(ws, first.UID, "ws", Container{Attempt: 1}))
	_, err = s.SetConditions(t.Context(), ws, version, nil)
	require.NoError(t, err, "what the keeper records for itself is no new version")
}

func TestPut_ThatCannotBeWrittenIsNotMade(t *testing.T) {
	s, dir := opened(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ws.Namespace), nil, 0o600))
	_, _, err := s.Put(wanted(), anything)
	require.Error(t, err)
	_, err = s.Get(ws)
	require.ErrorIs(t, err, node.ErrSandboxNotFound)
}

func TestOpen_NamesAFileItCannotRead(t *testing.T) {
	for name, content := range map[string]string{
		"cut off":       `{"version":1,"sandbox":`,
		"a later one":   `{"version":2,"sandbox":{"metadata":{"namespace":"team-a","name":"ws-1"}}}`,
		"of another":    `{"version":1,"sandbox":{"metadata":{"namespace":"team-a","name":"ws-2"}}}`,
		"of no version": `{}`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(dir, "team-a"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "team-a", "ws-1.json"), []byte(content), 0o600))
			for range 2 {
				_, err := Open(dir)
				require.ErrorContains(t, err, filepath.Join(dir, "team-a", "ws-1.json"), "each time: it keeps no lock")
			}
		})
	}
}

func TestOpen_ClearsAWriteThatWasCutOff(t *testing.T) {
	s, dir := opened(t)
	put(t, s, wanted())
	left := filepath.Join(dir, ws.Namespace, ".atomic-1")
	require.NoError(t, os.WriteFile(left, []byte("{"), 0o600))
	s.Close()
	assert.Len(t, openedAt(t, dir).List(""), 1)
	_, err := os.Stat(left)
	assert.True(t, errors.Is(err, os.ErrNotExist))
}

func TestPod_IsThePodTemplateUnderTheSandboxsName(t *testing.T) {
	s, _ := opened(t)
	first := put(t, s, wanted())
	pod, err := s.Pod(t.Context(), ws.Namespace, ws.Name)
	require.NoError(t, err)
	assert.Equal(t, string(first.UID), pod.UID)
	assert.Equal(t, map[string]string{"x": "y"}, pod.Annotations)
	assert.Equal(t, "ws", pod.Spec.Containers[0].Name)
	_, err = s.Pod(t.Context(), ws.Namespace, "ws-2")
	require.ErrorIs(t, err, node.ErrPodNotFound)
}
