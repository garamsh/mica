package keeper

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/agent-sandbox/api/v1beta1"

	"github.com/garamsh/mica/host/internal/node"
)

func TestRunOf_IsWhatThePodSays(t *testing.T) {
	sandbox := &v1beta1.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "ws-1", UID: "uid-1"}}
	sandbox.Spec.PodTemplate.ObjectMeta.Annotations = map[string]string{node.AnnotationProbes: `[{"name":"http","httpGet":{"port":8080,"path":"/"}}]`}
	sandbox.Spec.PodTemplate.Spec.SecurityContext = &corev1.PodSecurityContext{RunAsUser: new(int64(1000)), RunAsGroup: new(int64(2000)), SupplementalGroups: []int64{7}}
	field := func(path string) *corev1.EnvVarSource {
		return &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: path}}
	}
	ctr := corev1.Container{
		Name: "ws", Image: "img", WorkingDir: "/w", Stdin: true, TTY: true,
		Command: []string{"sh", "$(DIR)"}, Args: []string{"$(NAME)", "$(NOBODY)"},
		Env: []corev1.EnvVar{
			{Name: "EARLY", Value: "$(DIR)"}, {Name: "DIR", Value: "/w"}, {Name: "FILE", Value: "$(DIR)/f"},
			{Name: "NAME", ValueFrom: field("metadata.name")}, {Name: "SPACE", ValueFrom: field("metadata.namespace")}, {Name: "UID", ValueFrom: field("metadata.uid")},
		},
		Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"cpu": resource.MustParse("1500m"), "memory": resource.MustParse("1Gi")}},
		SecurityContext: &corev1.SecurityContext{
			RunAsUser: new(int64(0)), ReadOnlyRootFilesystem: new(true), AllowPrivilegeEscalation: new(false),
			Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}, Add: []corev1.Capability{"NET_ADMIN", "KILL"}},
		},
	}
	run, err := runOf(sandbox, ctr)
	require.NoError(t, err)
	require.Len(t, run.Probes, 1)
	require.NotNil(t, run.Terminal)
	run.Probes, run.Terminal = nil, nil
	assert.Equal(t, node.ContainerRun{
		Name: "ws", Image: "img", WorkingDir: "/w", Stdin: true,
		Command: []string{"sh", "/w"}, Args: []string{"ws-1", "$(NOBODY)"},
		Env: map[string]string{
			"HOSTNAME": "ws-1", "EARLY": "$(DIR)", "DIR": "/w", "FILE": "/w/f", "NAME": "ws-1", "SPACE": "team-a", "UID": "uid-1",
		},
		User: "0:2000", AdditionalGids: []uint32{7}, Capabilities: []string{"CAP_KILL", "CAP_NET_ADMIN"},
		NoNewPrivileges: true, ReadOnlyRoot: true, CPULimitMillis: 1500, MemoryLimitBytes: 1 << 30,
	}, run)
}

func TestRunOf_LeavesTheImageWhatThePodDoesNotSay(t *testing.T) {
	run, err := runOf(&v1beta1.Sandbox{}, corev1.Container{Name: "ws", Image: "img"})
	require.NoError(t, err)
	assert.Empty(t, run.Command)
	assert.Empty(t, run.Args)
	assert.Empty(t, run.User)
	assert.Len(t, run.Capabilities, 14, "containerd's own set")
	assert.False(t, run.NoNewPrivileges)
	assert.Zero(t, run.CPULimitMillis)
	assert.Nil(t, run.Terminal)
}

func TestCapabilitiesOf_AddsToAndTakesFromTheUsualOnes(t *testing.T) {
	assert.Len(t, capabilitiesOf(&corev1.Capabilities{Add: []corev1.Capability{"ALL"}}), 41)
	less := capabilitiesOf(&corev1.Capabilities{Drop: []corev1.Capability{"KILL"}, Add: []corev1.Capability{"SYS_ADMIN"}})
	assert.Len(t, less, 14)
	assert.NotContains(t, less, "CAP_KILL")
	assert.Contains(t, less, "CAP_SYS_ADMIN")
}

func TestExpand_IsTheKubelets(t *testing.T) {
	env := map[string]string{"A": "1", "EMPTY": "", "NESTED": "$(A)"}
	for value, want := range map[string]string{
		"":              "",
		"a$(A)b$(A)":    "a1b1",
		"$(EMPTY)":      "",
		"$(NESTED)":     "$(A)",
		"$(B)":          "$(B)",
		"$()":           "$()",
		"$$(A)":         "$(A)",
		"$$$(A)":        "$1",
		"$$$$":          "$$",
		"$A ${A} $":     "$A ${A} $",
		"$(A":           "$(A",
		"$(B$(A))":      "$(B$(A))",
		"x$(A)$$(A)$(A": "x1$(A)$(A",
	} {
		assert.Equal(t, want, expand(value, env), value)
	}
}
