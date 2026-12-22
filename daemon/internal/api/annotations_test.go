package api_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/machine/memory"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// Create Machine takes annotations, and Create, Inspect and List answer them
// byte for byte; a Machine created with none reports none (ADR 0073).
func TestCreateMachine_AnnotationsAreAnsweredByCreateInspectAndList(t *testing.T) {
	ctx := context.Background()
	srv, _ := limitedServer(memory.NewSnapshotStore(), 4)
	annotations := map[string]string{
		"spec":  `{"image":"repo@sha256:0123","env":{"A":"b"}}`,
		"empty": "",
		"text":  "line\nbreak   ключ \xf0\x9f\x92\xa9",
	}

	req := createRequest("annotated", 1, 0)
	req.Annotations = annotations
	resp, err := srv.CreateMachine(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, annotations, resp.GetMachine().GetAnnotations())
	_, err = srv.CreateMachine(ctx, createRequest("plain", 1, 0))
	require.NoError(t, err)

	got, err := srv.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: "annotated"})
	require.NoError(t, err)
	assert.Equal(t, annotations, got.GetMachine().GetAnnotations(), "Inspect")

	listed, err := srv.ListMachines(ctx, &v1alpha2.ListMachinesRequest{})
	require.NoError(t, err)
	byID := map[string]*v1alpha2.Machine{}
	for _, m := range listed.GetMachines() {
		byID[m.GetId()] = m
	}
	require.Len(t, byID, 2)
	assert.Equal(t, annotations, byID["annotated"].GetAnnotations(), "List")
	assert.Empty(t, byID["plain"].GetAnnotations(), "control: none set, none reported")
}

// A request outside the bounds is INVALID_ARGUMENT with the reason, and a
// request at the bound is accepted.
func TestCreateMachine_AnnotationsOutsideTheBoundsAreInvalidArgument(t *testing.T) {
	tests := []struct {
		name        string
		annotations map[string]string
		reason      string // empty: accepted
	}{
		{"at the bound", map[string]string{"k": strings.Repeat("x", machine.MaxAnnotationBytes-1)}, ""},
		{"one byte over the bound", map[string]string{"k": strings.Repeat("x", machine.MaxAnnotationBytes)}, "at most 16384"},
		{"an empty key", map[string]string{"": "v"}, "key is empty"},
		{"a key not valid UTF-8", map[string]string{"a\xff": "v"}, "not valid UTF-8"},
		{"a value not valid UTF-8", map[string]string{"a": "\xc3("}, "not valid UTF-8"},
		{"4096 four-byte runes at the bound", map[string]string{"\U0001F4A9": strings.Repeat("\U0001F4A9", 4095)}, ""},
		{"4096 four-byte runes and a byte", map[string]string{"\U0001F4A9": strings.Repeat("\U0001F4A9", 4095) + "x"}, "at most 16384"},
		{"a NUL in a key", map[string]string{"a\x00": "v"}, "NUL"},
		{"a NUL in a value", map[string]string{"a": "\x00"}, "NUL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := limitedServer(memory.NewSnapshotStore(), 4)
			req := createRequest("m", 1, 0)
			req.Annotations = tt.annotations
			_, err := srv.CreateMachine(context.Background(), req)
			if tt.reason == "" {
				require.NoError(t, err)
				return
			}
			assert.Equal(t, codes.InvalidArgument, grpcstatus.Code(err))
			assert.Equal(t, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, v1alpha2.KindOf(err))
			assert.Contains(t, err.Error(), tt.reason)
		})
	}
}

// A repeat with the same identifier and request ID but other annotations is a
// conflict; the same annotations repeat.
func TestCreateMachine_ARepeatWithOtherAnnotationsIsAConflict(t *testing.T) {
	ctx := context.Background()
	srv, _ := limitedServer(memory.NewSnapshotStore(), 4)
	req := createRequest("m", 1, 0)
	req.Annotations = map[string]string{"k": "v"}
	_, err := srv.CreateMachine(ctx, req)
	require.NoError(t, err)

	_, err = srv.CreateMachine(ctx, req)
	assert.NoError(t, err, "control: the same request repeats")

	other := createRequest("m", 1, 0)
	other.Annotations = map[string]string{"k": "other"}
	_, err = srv.CreateMachine(ctx, other)
	assert.Equal(t, v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, v1alpha2.KindOf(err))
	assert.Equal(t, codes.AlreadyExists, grpcstatus.Code(err))
}
