package podpolicy_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mica/lib/podpolicy"
)

// The sentinels stand for the material a refusal must never carry: the secret's name and key,
// and the value of a plain env variable beside the offending reference.
const (
	sentinelSecret = "sentinel-secret-name"
	sentinelKey    = "sentinel-secret-key"
	sentinelValue  = "sentinel-plain-value"
)

func plainEnvContainer() corev1.Container {
	return corev1.Container{
		Name: "app",
		Env: []corev1.EnvVar{
			{Name: "HOME", Value: sentinelValue},
			{Name: "LANG", Value: "C.UTF-8"},
		},
	}
}

func envSecretKeyRefContainer() corev1.Container {
	container := plainEnvContainer()
	container.Env = append(container.Env, corev1.EnvVar{
		Name: "API_TOKEN",
		ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: sentinelSecret},
				Key:                  sentinelKey,
			},
		},
	})
	return container
}

func envFromSecretContainer() corev1.Container {
	container := plainEnvContainer()
	container.EnvFrom = []corev1.EnvFromSource{
		{ConfigMapRef: &corev1.ConfigMapEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
		}},
		{SecretRef: &corev1.SecretEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: sentinelSecret},
		}},
	}
	return container
}

func configMapContainer() corev1.Container {
	container := plainEnvContainer()
	container.Env = append(container.Env, corev1.EnvVar{
		Name: "MODE",
		ValueFrom: &corev1.EnvVarSource{
			ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
				Key:                  "mode",
			},
		},
	})
	container.EnvFrom = []corev1.EnvFromSource{
		{ConfigMapRef: &corev1.ConfigMapEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
		}},
	}
	return container
}

func secretVolume() corev1.Volume {
	return corev1.Volume{
		Name: "creds",
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: sentinelSecret,
		}},
	}
}

func projectedVolumeWithSecretSource() corev1.Volume {
	return corev1.Volume{
		Name: "mixed",
		VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
			Sources: []corev1.VolumeProjection{
				{ConfigMap: &corev1.ConfigMapProjection{
					LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
				}},
				{Secret: &corev1.SecretProjection{
					LocalObjectReference: corev1.LocalObjectReference{Name: sentinelSecret},
				}},
			},
		}},
	}
}

func allFourContainer() corev1.Container {
	container := envSecretKeyRefContainer() // env[0] and env[1] plain, env[2] a secret
	container.EnvFrom = envFromSecretContainer().EnvFrom
	return container
}

func configMapVolume() corev1.Volume {
	return corev1.Volume{
		Name: "config",
		VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
		}},
	}
}

func projectedVolumeOfConfigMaps() corev1.Volume {
	return corev1.Volume{
		Name: "configs",
		VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
			Sources: []corev1.VolumeProjection{
				{ConfigMap: &corev1.ConfigMapProjection{
					LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
				}},
				{DownwardAPI: &corev1.DownwardAPIProjection{}},
			},
		}},
	}
}

func TestCheckSecrets(t *testing.T) {
	tests := []struct {
		name string
		// container is the one container the spec holds, placed under Containers or
		// InitContainers by the run below, so every case is checked on both kinds.
		container func() corev1.Container
		// extra adds the spec-level fields the case needs: volumes and imagePullSecrets.
		extra func(*corev1.PodSpec)
		// want lists the refusals expected, as field-path formats with %s for the name
		// of the container list the case ran under. An empty want allows the spec.
		want []string
	}{
		{
			name:      "a plain env value is allowed",
			container: plainEnvContainer,
			want:      nil,
		},
		{
			name:      "ConfigMap references are allowed",
			container: configMapContainer,
			extra: func(spec *corev1.PodSpec) {
				spec.Volumes = []corev1.Volume{configMapVolume(), projectedVolumeOfConfigMaps()}
			},
			want: nil,
		},
		{
			name:      "imagePullSecrets are allowed",
			container: plainEnvContainer,
			extra: func(spec *corev1.PodSpec) {
				spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "registry-cred"}}
			},
			want: nil,
		},
		{
			name:      "an env takes its value from a secret",
			container: envSecretKeyRefContainer,
			want:      []string{"spec.%s[0].env[2]"},
		},
		{
			name:      "envFrom imports a secret",
			container: envFromSecretContainer,
			want:      []string{"spec.%s[0].envFrom[1].secretRef"},
		},
		{
			name:      "a volume is a secret",
			container: plainEnvContainer,
			extra: func(spec *corev1.PodSpec) {
				spec.Volumes = []corev1.Volume{secretVolume()}
			},
			want: []string{"spec.volumes[0].secret"},
		},
		{
			name:      "a projected source is a secret",
			container: plainEnvContainer,
			extra: func(spec *corev1.PodSpec) {
				spec.Volumes = []corev1.Volume{projectedVolumeWithSecretSource()}
			},
			want: []string{"spec.volumes[0].projected.sources[1].secret"},
		},
		{
			name:      "all four at once, in the order the spec holds them",
			container: allFourContainer,
			extra: func(spec *corev1.PodSpec) {
				spec.Volumes = []corev1.Volume{
					configMapVolume(),
					secretVolume(),
					projectedVolumeWithSecretSource(),
				}
			},
			want: []string{
				"spec.%s[0].env[2]",
				"spec.%s[0].envFrom[1].secretRef",
				"spec.volumes[1].secret",
				"spec.volumes[2].projected.sources[1].secret",
			},
		},
	}

	for _, tt := range tests {
		for _, placement := range []struct {
			list  string
			field string
			add   func(*corev1.PodSpec, corev1.Container)
		}{
			{
				list:  "Containers",
				field: "containers",
				add:   func(spec *corev1.PodSpec, c corev1.Container) { spec.Containers = []corev1.Container{c} },
			},
			{
				list:  "InitContainers",
				field: "initContainers",
				add:   func(spec *corev1.PodSpec, c corev1.Container) { spec.InitContainers = []corev1.Container{c} },
			},
		} {
			t.Run(tt.name+"/"+placement.field, func(t *testing.T) {
				spec := corev1.PodSpec{}
				placement.add(&spec, tt.container())
				if tt.extra != nil {
					tt.extra(&spec)
				}

				// The setup produced the state the case asks for: the one container
				// sits under the list this run places it in, and no other.
				if placement.list == "Containers" {
					require.Len(t, spec.Containers, 1, "the spec holds its container under Containers")
					require.Empty(t, spec.InitContainers)
				} else {
					require.Len(t, spec.InitContainers, 1, "the spec holds its container under InitContainers")
					require.Empty(t, spec.Containers)
				}
				got := podpolicy.CheckSecrets(spec)

				wantPaths := make([]string, 0, len(tt.want))
				for _, format := range tt.want {
					if strings.Contains(format, "%s") {
						wantPaths = append(wantPaths, fmt.Sprintf(format, placement.field))
					} else {
						wantPaths = append(wantPaths, format)
					}
				}
				if len(wantPaths) == 0 {
					wantPaths = nil
				}
				var paths []string
				for _, refusal := range got {
					paths = append(paths, refusal.FieldPath)
					assert.NotEmpty(t, refusal.Reason, "the refusal at %s says why", refusal.FieldPath)
					for _, sentinel := range []string{sentinelSecret, sentinelKey, sentinelValue} {
						assert.False(t, strings.Contains(refusal.FieldPath+refusal.Reason, sentinel),
							"the refusal at %s carries no value, name or key of the secret it names", refusal.FieldPath)
					}
				}
				assert.Equal(t, wantPaths, paths)
			})
		}
	}
}
