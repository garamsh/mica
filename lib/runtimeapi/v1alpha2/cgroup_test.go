package v1alpha2_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

func TestCgroupPath_ExpandsBothFormsOfLinuxCgroupsPath(t *testing.T) {
	for in, want := range map[string]string{
		"/kubepods/burstable/pod1/c1":                     "/kubepods/burstable/pod1/c1",
		"kubepods-burstable-pod1.slice:cri-containerd:c1": "/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod1.slice/cri-containerd-c1.scope",
		"system.slice:docker:c2":                          "/system.slice/docker-c2.scope",
		"-.slice:p:n":                                     "/p-n.scope",
	} {
		got, err := v1alpha2.CgroupPath(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
}

func TestCgroupPath_RefusesAnyOtherText(t *testing.T) {
	for _, in := range []string{"", "/", "relative", "/a/../b", "/a/", "a.slice", "a:b:c", "a--b.slice:p:n", "-a.slice:p:n", "a-.slice:p:n", "a.slice::n", "a.slice:p:", "a.slice:p:n/x", "a.slice:p:n:x", "/a\x00b"} {
		_, err := v1alpha2.CgroupPath(in)
		assert.Error(t, err, "%q", in)
	}
}
