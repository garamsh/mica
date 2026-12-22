package machine_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// annotated is a spec holding the annotations, bytes the form must carry whole.
func annotated(annotations map[string]string) machine.Spec {
	spec := baseSpec()
	spec.Annotations = annotations
	return spec
}

var odd = map[string]string{
	"spec":         `{"image":"repo@sha256:0","env":{"A":"b"}}`,
	"empty value":  "",
	" spaced key ": "\n\ttrailing \r\n",
	"ключ/键":       "значение   \xf0\x9f\x92\xa9",
}

// The annotations a Machine was created with are what Inspect reports in every
// state, and a Stop and a Start change none (ADR 0073).
func TestCreate_AnnotationsAreReportedInEveryState(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	require.NoError(t, e.svc.Create(ctx, "m", "r", annotated(odd)))
	assert.Equal(t, odd, e.requireState(t, "m", machine.StateCreated).Annotations)

	require.NoError(t, e.svc.Start(ctx, "m"))
	assert.Equal(t, odd, e.requireState(t, "m", machine.StateRunning).Annotations)
	require.NoError(t, e.svc.Stop(ctx, "m", time.Second))
	assert.Equal(t, odd, e.requireState(t, "m", machine.StateStopped).Annotations)
	require.NoError(t, e.svc.Start(ctx, "m"))
	assert.Equal(t, odd, e.requireState(t, "m", machine.StateRunning).Annotations)

	// Control: a Machine created with none reports none.
	require.NoError(t, e.svc.Create(ctx, "plain", "r2", baseSpec()))
	assert.Empty(t, e.requireState(t, "plain", machine.StateCreated).Annotations)
}

// What Inspect hands out is a copy, so a caller changing it changes no Machine.
func TestInspect_AnnotationsAreACopy(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	require.NoError(t, e.svc.Create(ctx, "m", "r", annotated(map[string]string{"k": "v"})))
	got, err := e.svc.Inspect(ctx, "m")
	require.NoError(t, err)
	got.Annotations["k"] = "changed"
	assert.Equal(t, map[string]string{"k": "v"}, e.requireState(t, "m", machine.StateCreated).Annotations)

	// The caller's own map is not the one held either.
	own := map[string]string{"k": "v"}
	require.NoError(t, e.svc.Create(ctx, "n", "r2", annotated(own)))
	own["k"] = "changed"
	assert.Equal(t, map[string]string{"k": "v"}, e.requireState(t, "n", machine.StateCreated).Annotations)
}

func TestCreate_AnnotationsWithinTheBoundAreAcceptedAndOutsideAreRefused(t *testing.T) {
	filled := func(n int) map[string]string { return map[string]string{"k": strings.Repeat("x", n-1)} }
	tests := []struct {
		name        string
		annotations map[string]string
		reason      string // empty: accepted
	}{
		{"exactly the bound", filled(machine.MaxAnnotationBytes), ""},
		{"one byte over", filled(machine.MaxAnnotationBytes + 1), "annotations"},
		{"over in keys and values together", map[string]string{strings.Repeat("k", 9000): strings.Repeat("v", 8000)}, "annotations"},
		{"several entries that sum over", map[string]string{"a": strings.Repeat("x", 8192), "b": strings.Repeat("x", 8192)}, "annotations"},
		{"an empty key", map[string]string{"": "v"}, "a key is empty"},
		{"a NUL in a key", map[string]string{"a\x00b": "v"}, "holds a NUL"},
		{"a NUL in a value", map[string]string{"a": "v\x00"}, "holds a NUL"},
		{"a key not valid UTF-8", map[string]string{"a\xffb": "v"}, "is not valid UTF-8"},
		{"a value not valid UTF-8", map[string]string{"a": "v\xc3"}, "is not valid UTF-8"},
		{"an empty value", map[string]string{"a": ""}, ""},
		// The bound is bytes: 4096 runes of four bytes are 16384 bytes, and a
		// count of runes would take 16384 of them.
		{"4096 four-byte runes exactly at the bound", map[string]string{"\U0001F4A9": strings.Repeat("\U0001F4A9", 4095)}, ""},
		{"4096 four-byte runes and a byte", map[string]string{"\U0001F4A9": strings.Repeat("\U0001F4A9", 4095) + "x"}, "annotations"},
		{"four-byte runes exactly at the bound", map[string]string{"k": strings.Repeat("\U0001F4A9", (machine.MaxAnnotationBytes-1)/4) + "xxx"}, ""},
		{"four-byte runes one byte over", map[string]string{"k": strings.Repeat("\U0001F4A9", (machine.MaxAnnotationBytes-1)/4) + "xxxx"}, "annotations"},
		{"a key of four-byte runes counts its bytes", map[string]string{strings.Repeat("\U0001F4A9", machine.MaxAnnotationBytes/4+1): ""}, "annotations"},
		{"two-byte runes in keys and values", map[string]string{strings.Repeat("ж", 4096): strings.Repeat("ж", 4097)}, "annotations"},
		{"a key of one byte", map[string]string{"a": "v"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv()
			err := e.svc.Create(context.Background(), "m", "r", annotated(tt.annotations))
			if tt.reason == "" {
				require.NoError(t, err)
				assert.Equal(t, tt.annotations, e.requireState(t, "m", machine.StateCreated).Annotations)
				return
			}
			requireKind(t, err, machine.ErrInvalid)
			assert.Contains(t, err.Error(), tt.reason)
			e.requireNoMachine(t, "m")
		})
	}
}

// Annotations are kept through Pause and Resume.
func TestPauseAndResume_KeepTheAnnotations(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	require.NoError(t, e.svc.Create(ctx, "m", "r", annotated(odd)))
	require.NoError(t, e.svc.Start(ctx, "m"))
	require.NoError(t, e.svc.Pause(ctx, "m"))
	assert.Equal(t, odd, e.requireState(t, "m", machine.StatePaused).Annotations)
	require.NoError(t, e.svc.Resume(ctx, "m"))
	assert.Equal(t, odd, e.requireState(t, "m", machine.StateRunning).Annotations)
}

// A refusal names the key and not the value, which may be secret.
func TestCreate_AnAnnotationRefusalNamesTheKeyNotTheValue(t *testing.T) {
	e := newEnv()
	err := e.svc.Create(context.Background(), "m", "r", annotated(map[string]string{"the-key": "secret\x00value"}))
	requireKind(t, err, machine.ErrInvalid)
	assert.Contains(t, err.Error(), "the-key")
	assert.NotContains(t, err.Error(), "secret")
}

// A repeat of Create with the same identifier and request ID is the same call
// only when its annotations are the same; other ones are a conflict, as is
// annotations added or removed.
func TestCreate_ARepeatWithOtherAnnotationsIsAConflict(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	require.NoError(t, e.svc.Create(ctx, "m", "r", annotated(map[string]string{"k": "v", "j": "w"})))

	assert.NoError(t, e.svc.Create(ctx, "m", "r", annotated(map[string]string{"j": "w", "k": "v"})), "control: the same annotations repeat")
	for name, other := range map[string]map[string]string{
		"another value": {"k": "v2", "j": "w"},
		"another key":   {"k2": "v", "j": "w"},
		"one fewer":     {"k": "v"},
		"one more":      {"k": "v", "j": "w", "i": "x"},
		"none":          nil,
	} {
		requireKind(t, e.svc.Create(ctx, "m", "r", annotated(other)), machine.ErrConflict)
		_ = name
	}
	assert.Equal(t, map[string]string{"k": "v", "j": "w"}, e.requireState(t, "m", machine.StateCreated).Annotations, "the Machine is unchanged")

	// Annotations given to a repeat of a Machine created with none conflict as well.
	require.NoError(t, e.svc.Create(ctx, "p", "rp", baseSpec()))
	requireKind(t, e.svc.Create(ctx, "p", "rp", annotated(map[string]string{"k": "v"})), machine.ErrConflict)
	assert.NoError(t, e.svc.Create(ctx, "p", "rp", annotated(map[string]string{})), "control: an empty map is none")
}

// A Machine restored from a snapshot of a Machine holds that Machine's
// annotations, and a source without any has a restored Machine without any.
func TestRestoreSnapshot_TheRestoredMachineHoldsTheSourcesAnnotations(t *testing.T) {
	ctx := context.Background()
	for _, tt := range []struct {
		name string
		set  map[string]string
	}{
		{"the source set some", odd},
		{"control: the source set none", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(snapshotCaps...)
			e.snapshottedWith(t, "src", func(s *machine.Spec) { s.Annotations = tt.set })
			got, _, err := e.snaps.Get(ctx, "snap")
			require.NoError(t, err)
			require.Equal(t, tt.set, got.Spec.Annotations, "the setup: the snapshot kept them")

			require.NoError(t, e.svc.RestoreSnapshot(ctx, "new", "r-new", "snap", narrowPolicy))
			assert.Equal(t, tt.set, e.requireState(t, "new", machine.StateRunning).Annotations)
			require.NoError(t, e.svc.Stop(ctx, "new", time.Second))
			require.NoError(t, e.svc.Start(ctx, "new"))
			assert.Equal(t, tt.set, e.requireState(t, "new", machine.StateRunning).Annotations)
		})
	}
}
