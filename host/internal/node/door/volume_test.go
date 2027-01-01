package door

import (
	"fmt"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/garamsh/mica/host/internal/node"
)

const (
	testRoot = "/var/lib/kubelet"
	testUID  = "0b494448-76e7-49a7-8c5d-5d2ede0a2c74"
	testPath = testRoot + "/pods/" + testUID + "/volumes/kubernetes.io~csi/gateway/mount"
)

func TestParseTarget_TakesThePathOfAVolumeAlone(t *testing.T) {
	v, err := parseTarget(testRoot, testPath)
	require.NoError(t, err)
	assert.Equal(t, volume{PodUID: testUID, Name: "gateway"}, v)

	for name, path := range map[string]string{
		"nothing":                       "",
		"a relative path":               strings.TrimPrefix(testPath, "/"),
		"another root":                  strings.Replace(testPath, "/var/lib/kubelet", "/etc", 1),
		"a root that only starts alike": strings.Replace(testPath, "kubelet/pods", "kubelet/podsx", 1),
		"the kubelet's root itself":     testRoot,
		"the directory of Pods":         testRoot + "/pods/",
		"a Pod's directory":             testRoot + "/pods/" + testUID,
		"a volume of another plugin":    strings.Replace(testPath, "kubernetes.io~csi", "kubernetes.io~empty-dir", 1),
		"the volume's directory":        strings.TrimSuffix(testPath, "/mount"),
		"another name than mount":       strings.TrimSuffix(testPath, "mount") + "vol_data.json",
		"more below the mount":          testPath + "/x",
		"a slash at the end":            testPath + "/",
		"a doubled slash":               strings.Replace(testPath, "/volumes", "//volumes", 1),
		"no uid":                        strings.Replace(testPath, testUID, "", 1),
		"a uid of ..":                   strings.Replace(testPath, testUID, "..", 1),
		"a uid of .":                    strings.Replace(testPath, testUID, ".", 1),
		"a uid with a dot":              strings.Replace(testPath, testUID, "a.b", 1),
		"a uid with a line feed":        strings.Replace(testPath, testUID, testUID+"\n", 1),
		"a uid too long":                strings.Replace(testPath, testUID, strings.Repeat("a", 65), 1),
		"a volume of ..":                strings.Replace(testPath, "/gateway/", "/../", 1),
		"a volume with an upper letter": strings.Replace(testPath, "/gateway/", "/Gateway/", 1),
		"no volume":                     strings.Replace(testPath, "/gateway/", "//", 1),
		"a way out and back in":         strings.Replace(testPath, "/gateway/", "/gateway/../gateway/", 1),
		"a NUL":                         strings.Replace(testPath, "/gateway/", "/gate\x00way/", 1),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseTarget(testRoot, path)
			assert.ErrorContains(t, err, "is no CSI volume of a Pod")
		})
	}
}

// publishRequest is the kubelet's request for the volume "gateway" of testPod.
func publishRequest() *csi.NodePublishVolumeRequest {
	return &csi.NodePublishVolumeRequest{
		VolumeId:         "csi-1",
		TargetPath:       testPath,
		Readonly:         true,
		VolumeCapability: &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}}},
		VolumeContext: map[string]string{
			"egressPolicy":                           "web",
			"csi.storage.k8s.io/ephemeral":           "true",
			"csi.storage.k8s.io/pod.name":            "app-1",
			"csi.storage.k8s.io/pod.namespace":       "team-a",
			"csi.storage.k8s.io/pod.uid":             testUID,
			"csi.storage.k8s.io/serviceAccount.name": "default",
		},
	}
}

func TestParsePublish_RefusesWhatIsNoDoor(t *testing.T) {
	a, err := parsePublish(testRoot, publishRequest())
	require.NoError(t, err)
	assert.Equal(t, asked{volume: volume{PodUID: testUID, Name: "gateway"}, namespace: "team-a", pod: "app-1", policy: "web"}, a)

	set := func(key, value string) func(*csi.NodePublishVolumeRequest) {
		return func(r *csi.NodePublishVolumeRequest) { r.VolumeContext[key] = value }
	}
	for name, c := range map[string]struct {
		change func(*csi.NodePublishVolumeRequest)
		want   string
	}{
		"another path":                     {func(r *csi.NodePublishVolumeRequest) { r.TargetPath = "/etc" }, "is no CSI volume"},
		"no volume id":                     {func(r *csi.NodePublishVolumeRequest) { r.VolumeId = "" }, "no volume id"},
		"no capability":                    {func(r *csi.NodePublishVolumeRequest) { r.VolumeCapability = nil }, "no capability"},
		"a block device":                   {func(r *csi.NodePublishVolumeRequest) { r.VolumeCapability.AccessType = &csi.VolumeCapability_Block{} }, "block device"},
		"a writable volume":                {func(r *csi.NodePublishVolumeRequest) { r.Readonly = false }, "not readOnly"},
		"a Secret":                         {func(r *csi.NodePublishVolumeRequest) { r.Secrets = map[string]string{"k": "v"} }, "names a Secret"},
		"an unknown attribute":             {set("container", "app"), `the attribute "container"`},
		"an unknown name of the kubelet's": {set("csi.storage.k8s.io/other", "x"), `the attribute "csi.storage.k8s.io/other"`},
		"a persistent volume":              {set("csi.storage.k8s.io/ephemeral", "false"), "not an ephemeral one"},
		"another Pod's uid":                {set("csi.storage.k8s.io/pod.uid", "other"), "and the request the Pod"},
		"a namespace of a path":            {set("csi.storage.k8s.io/pod.namespace", "../x"), "names no Pod"},
		"a Pod's name of a path":           {set("csi.storage.k8s.io/pod.name", "a/b"), "names no Pod"},
		"no policy":                        {set("egressPolicy", ""), "names no EgressPolicy"},
		"a policy of another one":          {set("egressPolicy", "team-b/web"), "names no EgressPolicy"},
	} {
		t.Run(name, func(t *testing.T) {
			r := publishRequest()
			c.change(r)
			_, err := parsePublish(testRoot, r)
			assert.ErrorContains(t, err, c.want)
		})
	}
}

// testPod is a Pod of node-1 whose container app has the volume "gateway".
func testPod() node.Pod {
	return node.Pod{UID: testUID, Spec: corev1.PodSpec{
		NodeName:       "node-1",
		Volumes:        []corev1.Volume{doorVolume("gateway"), {Name: "tmp"}},
		InitContainers: []corev1.Container{{Name: "prepare", VolumeMounts: []corev1.VolumeMount{{Name: "tmp", MountPath: "/tmp"}}}},
		Containers: []corev1.Container{
			{Name: "app", VolumeMounts: []corev1.VolumeMount{{Name: "tmp", MountPath: "/tmp"}, {Name: "gateway", MountPath: "/run/gateway"}}},
			{Name: "side"},
		},
	}}
}

func doorVolume(name string) corev1.Volume {
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{Driver: DriverName}}}
}

func TestContainerOf_TakesOneContainerWithOneDoor(t *testing.T) {
	a := asked{volume: volume{PodUID: testUID, Name: "gateway"}, namespace: "team-a", pod: "app-1", policy: "web"}
	withDoors := func(n int) func(*node.Pod) {
		return func(p *node.Pod) {
			for i := 1; i < n; i++ {
				p.Spec.Volumes = append(p.Spec.Volumes, doorVolume(fmt.Sprintf("door-%d", i)))
			}
		}
	}
	most := testPod()
	withDoors(maxPodDoors)(&most)
	for _, pod := range []node.Pod{testPod(), most} {
		got, err := containerOf(a, pod, "node-1")
		require.NoError(t, err)
		assert.Equal(t, "app", got)
	}

	mount := corev1.VolumeMount{Name: "gateway", MountPath: "/again"}
	for name, c := range map[string]struct {
		change func(*node.Pod)
		want   string
	}{
		"a Pod made anew":            {func(p *node.Pod) { p.UID = "other" }, "is another one now"},
		"a Pod of another node":      {func(p *node.Pod) { p.Spec.NodeName = "node-2" }, "not on this one"},
		"a volume of another driver": {func(p *node.Pod) { p.Spec.Volumes[0].CSI.Driver = "other" }, "has no volume gateway"},
		"no container":               {func(p *node.Pod) { p.Spec.Containers = p.Spec.Containers[1:] }, "no container mounts"},
		"more doors than a Pod has":  {withDoors(maxPodDoors + 1), "a Pod may have 16"},
		"a second container":         {func(p *node.Pod) { p.Spec.Containers[1].VolumeMounts = []corev1.VolumeMount{mount} }, "more than one container"},
		"an init container too":      {func(p *node.Pod) { p.Spec.InitContainers[0].VolumeMounts = []corev1.VolumeMount{mount} }, "more than one container"},
		"a subPath":                  {func(p *node.Pod) { p.Spec.Containers[0].VolumeMounts[1].SubPath = "gateway.sock" }, "subPath"},
		"a subPathExpr":              {func(p *node.Pod) { p.Spec.Containers[0].VolumeMounts[1].SubPathExpr = "$(X)" }, "subPath"},
		"the volume twice": {func(p *node.Pod) {
			p.Spec.Containers[0].VolumeMounts = append(p.Spec.Containers[0].VolumeMounts, mount)
		}, "another door"},
		"a second door": {func(p *node.Pod) {
			p.Spec.Volumes = append(p.Spec.Volumes, doorVolume("second"))
			p.Spec.Containers[0].VolumeMounts = append(p.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{Name: "second", MountPath: "/second"})
		}, "another door"},
	} {
		t.Run(name, func(t *testing.T) {
			pod := testPod()
			c.change(&pod)
			_, err := containerOf(a, pod, "node-1")
			assert.ErrorContains(t, err, c.want)
		})
	}
}
