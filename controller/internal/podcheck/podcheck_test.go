package podcheck_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	"github.com/garamsh/mvmd/controller/internal/podcheck"
	"github.com/garamsh/mvmd/lib/podpolicy"
)

var checker = podcheck.NewChecker([]string{"mvmd-light", "mvmd-computer"})

func probe() *corev1.Probe {
	return &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}}}
}

// everyRefusedField is a spec that holds one of each thing the Checker refuses.
func everyRefusedField(runtimeClass *string) corev1.PodSpec {
	return corev1.PodSpec{
		RuntimeClassName: runtimeClass,
		Containers: []corev1.Container{{
			Name:           "main",
			LivenessProbe:  probe(),
			ReadinessProbe: probe(),
			StartupProbe:   probe(),
			Env: []corev1.EnvVar{{
				Name: "TOKEN",
				ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "bot-token"},
					Key:                  "value",
				}},
			}},
		}},
		InitContainers: []corev1.Container{{
			Name:          "sidecar",
			RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways),
			LivenessProbe: probe(),
		}},
		Volumes: []corev1.Volume{
			{Name: "host", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/var/run"}}},
			{Name: "secret", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "bot-token"}}},
		},
	}
}

func TestCheck_RefusesProbesHostPathAndSecretsInAnMvmdPod(t *testing.T) {
	refusals := checker.Check(everyRefusedField(new("mvmd-light")))

	paths := make([]string, len(refusals))
	for i, refusal := range refusals {
		paths[i] = refusal.FieldPath
	}
	assert.Equal(t, []string{
		"spec.initContainers",
		"spec.containers[0].livenessProbe",
		"spec.containers[0].readinessProbe",
		"spec.containers[0].startupProbe",
		"spec.initContainers[0].livenessProbe",
		"spec.volumes[0].hostPath",
		"spec.containers[0].env[0]",
		"spec.volumes[1].secret",
	}, paths)
}

func TestCheck_RefusesASecondContainerAndAnInitContainerNamingTheCapability(t *testing.T) {
	tests := []struct {
		name string
		spec corev1.PodSpec
		path string
	}{
		{"a second container", corev1.PodSpec{Containers: []corev1.Container{{Name: "a"}, {Name: "b"}}}, "spec.containers"},
		{"an init container", corev1.PodSpec{Containers: []corev1.Container{{Name: "a"}}, InitContainers: []corev1.Container{{Name: "i"}}}, "spec.initContainers"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.spec.RuntimeClassName = new("mvmd-light")

			refusals := checker.Check(tt.spec)

			if assert.Len(t, refusals, 1) {
				assert.Equal(t, tt.path, refusals[0].FieldPath)
				assert.Contains(t, refusals[0].Reason, "does not announce multi-container")
			}
		})
	}
	other := corev1.PodSpec{RuntimeClassName: new("runc"), Containers: []corev1.Container{{Name: "a"}, {Name: "b"}}}
	assert.Empty(t, checker.Check(other), "a Pod of another RuntimeClass is not looked at")
}

func TestCheck_RefusalsNameNoValueOfTheSpec(t *testing.T) {
	for _, refusal := range checker.Check(everyRefusedField(new("mvmd-computer"))) {
		assert.NotContains(t, refusal.Reason, "bot-token")
		assert.NotContains(t, refusal.FieldPath, "bot-token")
		assert.NotContains(t, refusal.Reason, "/var/run")
	}
}

func TestCheck_LeavesOtherPodsAlone(t *testing.T) {
	tests := []struct {
		name         string
		runtimeClass *string
	}{
		{"no RuntimeClass", nil},
		{"another RuntimeClass", new("kata")},
		{"an empty RuntimeClass", new("")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := everyRefusedField(tt.runtimeClass)

			assert.False(t, checker.Applies(spec))
			assert.Empty(t, checker.Check(spec))
		})
	}
}

func TestCheck_AllowsAnMvmdPodWithoutProbesHostPathOrSecrets(t *testing.T) {
	spec := corev1.PodSpec{
		RuntimeClassName: new("mvmd-light"),
		ImagePullSecrets: []corev1.LocalObjectReference{{Name: "registry"}},
		Containers: []corev1.Container{{
			Name: "main",
			Env:  []corev1.EnvVar{{Name: "MODE", Value: "bot"}},
		}},
		Volumes: []corev1.Volume{
			{Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "settings"},
			}}},
		},
	}

	assert.Equal(t, []podpolicy.Refusal(nil), checker.Check(spec))
}

func TestNewChecker_JudgesOnlyTheClassesItNames(t *testing.T) {
	only := podcheck.NewChecker([]string{"mvmd-computer"})

	assert.Empty(t, only.Check(everyRefusedField(new("mvmd-light"))))
	assert.NotEmpty(t, only.Check(everyRefusedField(new("mvmd-computer"))))
}
