package suspendpin_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/garamsh/mica/lib/workspaceapi/suspendpin"
)

func template() corev1.PodSpec {
	return corev1.PodSpec{Containers: []corev1.Container{{
		Name: "main", Image: "img:1", Command: []string{"serve"},
		Env:       []corev1.EnvVar{{Name: "TOKEN", Value: "plain-value"}},
		Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")}},
	}}}
}

func digest(t *testing.T, spec corev1.PodSpec) string {
	t.Helper()
	d, err := suspendpin.TemplateDigest(spec)
	require.NoError(t, err)
	return d
}

func TestTemplateDigest_ChangesWithWhatASuspendSnapshotIsRestoredInto(t *testing.T) {
	was := digest(t, template())
	assert.True(t, suspendpin.Comparable(was))
	assert.False(t, suspendpin.Comparable(""), "an annotation written before the digest")
	assert.False(t, suspendpin.Comparable("v0:abc"), "another release's")
	assert.NotContains(t, was, "plain-value")

	for name, change := range map[string]func(*corev1.PodSpec){
		"a limit": func(s *corev1.PodSpec) {
			s.Containers[0].Resources.Limits[corev1.ResourceMemory] = resource.MustParse("2Gi")
		},
		"a command":     func(s *corev1.PodSpec) { s.Containers[0].Command = []string{"other"} },
		"an env value":  func(s *corev1.PodSpec) { s.Containers[0].Env[0].Value = "changed" },
		"an image":      func(s *corev1.PodSpec) { s.Containers[0].Image = "img:2" },
		"a volume":      func(s *corev1.PodSpec) { s.Volumes = []corev1.Volume{{Name: "data"}} },
		"runtime class": func(s *corev1.PodSpec) { s.RuntimeClassName = new("other") },
	} {
		spec := template()
		change(&spec)
		assert.NotEqual(t, was, digest(t, spec), name)
	}

	for name, change := range map[string]func(*corev1.PodSpec){
		"a limit written another way": func(s *corev1.PodSpec) {
			s.Containers[0].Resources.Limits[corev1.ResourceMemory] = resource.MustParse("1024Mi")
		},
		"the pin": func(s *corev1.PodSpec) {
			s.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: suspendpin.PinTerms(nil, "n1")}}}
		},
		"a request": func(s *corev1.PodSpec) {
			s.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}
		},
	} {
		spec := template()
		change(&spec)
		assert.Equal(t, was, digest(t, spec), name)
	}
}
