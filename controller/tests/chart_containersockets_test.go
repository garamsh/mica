//go:build envtest_real

package tests_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

const (
	socketDriver    = "gateway-socket.sandbox.garam.sh"
	socketDriverDir = "/var/lib/kubelet/plugins/" + socketDriver
)

// certManager has the chart make no certificate of its own, which would differ at each render.
var certManager = []string{"--set", "controller.webhook.certManager.enabled=true"}

// TestChart_ContainerSocketsOffRendersWhatAChartWithoutThemDoes holds the whole render, byte for byte,
// against that of a copy of the chart without their blocks and their file. What of them stands outside
// a block is in both, so the names of what they add are looked for too.
func TestChart_ContainerSocketsOffRendersWhatAChartWithoutThemDoes(t *testing.T) {
	without := filepath.Join(t.TempDir(), "mica")
	require.NoError(t, os.CopyFS(without, os.DirFS(chartDir)))
	require.NoError(t, os.Remove(filepath.Join(without, "templates", "containersockets.yaml")))
	node := filepath.Join(without, "templates", "node.yaml")
	b, err := os.ReadFile(node)
	require.NoError(t, err)
	stripped, blocks := withoutContainerSockets(string(b))
	require.Equal(t, 4, blocks, "the blocks of node.yaml: the flag, the mounts, the registrar, the volumes")
	require.NotContains(t, stripped, "containerSockets")
	require.NoError(t, os.WriteFile(node, []byte(stripped), 0o600))

	off := slices.DeleteFunc(slices.Clone(allOnValues), func(s string) bool { return strings.HasPrefix(s, "gateway.containerSockets") })
	require.Equal(t, "--set", off[len(off)-1])
	for name, args := range map[string][]string{"default values": nil, "every other option on": off[:len(off)-1]} {
		t.Run(name, func(t *testing.T) {
			render := func(chart string) string {
				cmd := exec.Command("helm", slices.Concat([]string{"template", "mica", chart, "--namespace", releaseNamespace, "--include-crds", "--kube-version", kubeVersion}, certManager, args)...)
				out, err := cmd.Output()
				require.NoError(t, err)
				return string(out)
			}
			got := render(chartDir)
			// Not assert.Equal: a difference of two whole renders is no message to read.
			assert.True(t, render(without) == got, "the renders differ")
			for _, name := range []string{socketDriver, "socket-driver", "plugins_registry", "--container-sockets"} {
				assert.False(t, strings.Contains(got, name), name)
			}
			assert.Equal(t, 3, strings.Count(got, "- name: kubelet-pods"), "the mounts of the two handlers' micad and the volume, and none of mica-node's")
		})
	}
}

// withoutContainerSockets answers template without its blocks that gateway.containerSockets.enabled
// guards, and how many there were. A block ends at the end of its own indentation.
func withoutContainerSockets(template string) (string, int) {
	var kept []string
	blocks, end := 0, ""
	for line := range strings.Lines(template) {
		switch indent, guarded := strings.CutSuffix(line, "{{- if .Values.gateway.containerSockets.enabled }}\n"); {
		case end != "":
			if line == end {
				end = ""
			}
		case guarded:
			blocks++
			end = indent + "{{- end }}\n"
		default:
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, ""), blocks
}

func TestChart_ContainerSocketsAreServedByTheNodeAgentAsACSIDriver(t *testing.T) {
	objs := render(t, "--set", "gateway.listenAddress=10.77.0.1,gateway.containerSockets.enabled=true")

	var driver storagev1.CSIDriver
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(find(t, objs, "CSIDriver", socketDriver).Object, &driver))
	no, yes, none := false, true, storagev1.NoneFSGroupPolicy
	assert.Equal(t, storagev1.CSIDriverSpec{AttachRequired: &no, PodInfoOnMount: &yes, FSGroupPolicy: &none,
		VolumeLifecycleModes: []storagev1.VolumeLifecycleMode{storagev1.VolumeLifecycleEphemeral}}, driver.Spec)

	var ds appsv1.DaemonSet
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(find(t, objs, "DaemonSet", "mica-node").Object, &ds))
	pod := ds.Spec.Template.Spec
	container := func(name string) corev1.Container {
		i := slices.IndexFunc(pod.Containers, func(c corev1.Container) bool { return c.Name == name })
		require.GreaterOrEqual(t, i, 0, name)
		return pod.Containers[i]
	}
	agent := container("mica-node")
	assert.Contains(t, agent.Args, "--container-sockets="+socketDriverDir+"/csi.sock")
	both := corev1.MountPropagationBidirectional
	assert.Contains(t, agent.VolumeMounts, corev1.VolumeMount{Name: "kubelet-pods", MountPath: "/var/lib/kubelet/pods", MountPropagation: &both})
	assert.Contains(t, agent.VolumeMounts, corev1.VolumeMount{Name: "socket-driver", MountPath: socketDriverDir})

	registrar := container("socket-driver-registrar")
	assert.Equal(t, []string{"--csi-address=/csi/csi.sock", "--kubelet-registration-path=" + socketDriverDir + "/csi.sock"}, registrar.Args)
	assert.Equal(t, []corev1.VolumeMount{{Name: "socket-driver", MountPath: "/csi"}, {Name: "kubelet-plugins-registry", MountPath: "/registration"}}, registrar.VolumeMounts)
	assert.Contains(t, registrar.Image, "@sha256:")
	sc := registrar.SecurityContext
	require.NotNil(t, sc)
	assert.Nil(t, sc.Privileged)
	assert.Equal(t, &no, sc.AllowPrivilegeEscalation)
	assert.Equal(t, &yes, sc.ReadOnlyRootFilesystem)
	assert.Equal(t, &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}, sc.Capabilities)

	for name, want := range map[string]string{"socket-driver": socketDriverDir, "kubelet-plugins-registry": "/var/lib/kubelet/plugins_registry"} {
		i := slices.IndexFunc(pod.Volumes, func(v corev1.Volume) bool { return v.Name == name })
		require.GreaterOrEqual(t, i, 0, name)
		require.NotNil(t, pod.Volumes[i].HostPath)
		assert.Equal(t, want, pod.Volumes[i].HostPath.Path)
	}
}

// TestChart_ContainerSocketsAddNoRight holds the RBAC objects of a render with them on and off equal.
func TestChart_ContainerSocketsAddNoRight(t *testing.T) {
	rights := func(args ...string) []map[string]any {
		var found []map[string]any
		for _, o := range render(t, append([]string{"--set", "gateway.listenAddress=10.77.0.1"}, args...)...) {
			if o.GroupVersionKind().Group == "rbac.authorization.k8s.io" {
				found = append(found, o.Object)
			}
		}
		return found
	}
	off := rights()
	require.NotEmpty(t, off)
	assert.Equal(t, off, rights("--set", "gateway.containerSockets.enabled=true"))
}
