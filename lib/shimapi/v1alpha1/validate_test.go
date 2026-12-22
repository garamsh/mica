package v1alpha1_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
)

func validCreate() *v1alpha1.CreateRequest {
	return &v1alpha1.CreateRequest{
		ContainerId:    "pod-1",
		SandboxId:      "pod-1",
		Kind:           v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX,
		Bundle:         "/run/containerd/io.containerd.runtime.v2.task/k8s.io/pod-1",
		RuntimeHandler: "mica-light",
		Spec:           []byte("{}"),
	}
}

func TestCreateRequest_Validate(t *testing.T) {
	tests := []struct {
		name   string
		change func(*v1alpha1.CreateRequest)
		valid  bool
	}{
		{"a sandbox naming itself", func(*v1alpha1.CreateRequest) {}, true},
		{"a container of a sandbox", func(r *v1alpha1.CreateRequest) {
			r.ContainerId, r.Kind = "app.1", v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER
		}, true},
		{"an empty container id", func(r *v1alpha1.CreateRequest) { r.ContainerId = "" }, false},
		{"a container id with a slash", func(r *v1alpha1.CreateRequest) { r.ContainerId, r.SandboxId = "a/b", "a/b" }, false},
		{"a container id past 76 bytes", func(r *v1alpha1.CreateRequest) {
			r.ContainerId = strings.Repeat("a", 77)
			r.SandboxId = r.ContainerId
		}, false},
		{"a sandbox naming another", func(r *v1alpha1.CreateRequest) { r.SandboxId = "pod-2" }, false},
		{"no kind", func(r *v1alpha1.CreateRequest) { r.Kind = v1alpha1.ContainerKind_CONTAINER_KIND_UNSPECIFIED }, false},
		{"a relative bundle", func(r *v1alpha1.CreateRequest) { r.Bundle = "pod-1" }, false},
		{"no runtime handler", func(r *v1alpha1.CreateRequest) { r.RuntimeHandler = "" }, false},
		{"no spec", func(r *v1alpha1.CreateRequest) { r.Spec = nil }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := validCreate()
			tt.change(r)
			if tt.valid {
				assert.NoError(t, r.Validate())
			} else {
				assert.Error(t, r.Validate())
			}
		})
	}
}

func TestExecRequest_Validate(t *testing.T) {
	assert.NoError(t, (&v1alpha1.ExecRequest{ContainerId: "c", ExecId: "e", Process: []byte("{}")}).Validate())
	assert.Error(t, (&v1alpha1.ExecRequest{ContainerId: "c", Process: []byte("{}")}).Validate(), "no exec id")
	assert.Error(t, (&v1alpha1.ExecRequest{ContainerId: "c", ExecId: "e"}).Validate(), "no process")
}

func TestKillRequest_Validate(t *testing.T) {
	assert.NoError(t, (&v1alpha1.KillRequest{ContainerId: "c", Signal: 9}).Validate())
	assert.Error(t, (&v1alpha1.KillRequest{ContainerId: "c"}).Validate(), "signal 0")
	assert.Error(t, (&v1alpha1.KillRequest{ContainerId: "c", Signal: 65}).Validate(), "signal 65")
	assert.Error(t, (&v1alpha1.KillRequest{ContainerId: "c", ExecId: "a b", Signal: 9}).Validate(), "a malformed exec id")
}
