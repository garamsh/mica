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

func TestTemplateDigest_TakesAnEmptyListOrMapAsAbsent(t *testing.T) {
	spec := template()
	spec.Containers[0].Env = nil
	spec.Containers[0].Command = nil
	was := digest(t, spec)
	for name, change := range map[string]func(*corev1.PodSpec){
		"command": func(s *corev1.PodSpec) { s.Containers[0].Command = []string{} },
		"args":    func(s *corev1.PodSpec) { s.Containers[0].Args = []string{} },
		"env":     func(s *corev1.PodSpec) { s.Containers[0].Env = []corev1.EnvVar{} },
		"envFrom": func(s *corev1.PodSpec) { s.Containers[0].EnvFrom = []corev1.EnvFromSource{} },
		"volumes": func(s *corev1.PodSpec) { s.Volumes = []corev1.Volume{} },
	} {
		empty := *spec.DeepCopy()
		change(&empty)
		assert.Equal(t, was, digest(t, empty), name)
	}
}

// A changed value here releases every unchanged suspended Sandbox of the
// release before: give templateDigestVersion a new value with it, so that the
// digests of the two releases are not compared.
func TestTemplateDigest_OfEveryDigestedFieldDoesNotChange(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	container := func(name string) corev1.Container {
		return corev1.Container{
			Name: name, Image: "img:1", Command: []string{"serve"}, Args: []string{"-v"}, WorkingDir: "/w",
			Env: []corev1.EnvVar{
				{Name: "A", Value: "1"},
				{Name: "B", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}},
			},
			EnvFrom:         []corev1.EnvFromSource{{Prefix: "C_", ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "cm"}}}},
			SecurityContext: &corev1.SecurityContext{RunAsUser: new(int64(1000))},
			VolumeMounts:    []corev1.VolumeMount{{Name: "data", MountPath: "/data", ReadOnly: true}},
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("1Gi"),
			}},
		}
	}
	side := container("side")
	side.RestartPolicy = &always
	spec := corev1.PodSpec{
		InitContainers:        []corev1.Container{side},
		Containers:            []corev1.Container{container("main")},
		SecurityContext:       &corev1.PodSecurityContext{FSGroup: new(int64(2000))},
		ShareProcessNamespace: new(true),
		RuntimeClassName:      new("mica"),
		Volumes:               []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
		Resources: &corev1.ResourceRequirements{Limits: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceMemory: resource.MustParse("4Gi"),
		}},
	}

	assert.Equal(t, "v1:1a746a263927be8e578019e7672d9691acfcc2c838944bd0953c072e2d3ef0b0", digest(t, spec))
}
