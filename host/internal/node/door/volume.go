package door

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/garamsh/mica/host/internal/node"
)

// volume names one volume of a Pod. It is made by parseTarget alone, or read from a record it was
// written to.
type volume struct {
	PodUID string `json:"podUid"`
	Name   string `json:"name"`
}

// uidForm is what a Pod's uid may be here: one element of a path, and neither "." nor "..". The
// kubelet gives a Pod of the API server a UUID.
var uidForm = regexp.MustCompile(`^[0-9a-zA-Z]([0-9a-zA-Z-]{0,62}[0-9a-zA-Z])?$`)

// csiVolumes is the directory of a Pod's CSI volumes in the Pod's own.
const csiVolumes = "volumes/kubernetes.io~csi"

// dir is the volume's directory below the kubelet's directory of Pods, where the kubelet wants the
// volume mounted at "mount".
func (v volume) dir() string { return filepath.Join(v.PodUID, csiVolumes, v.Name) }

// mountName is the last element of a target path.
const mountName = "mount"

// parseTarget reads which volume of which Pod the kubelet means by a target path. It takes only the
// path the kubelet makes, letter for letter, so nothing else on the node is ever mounted over,
// unmounted or removed.
func parseTarget(kubeletRoot, target string) (volume, error) {
	pods := filepath.Join(kubeletRoot, "pods") + "/"
	refused := fmt.Errorf("the target path %q is no CSI volume of a Pod below %s", target, pods)
	rest, ok := strings.CutPrefix(target, pods)
	if !ok {
		return volume{}, refused
	}
	uid, rest, _ := strings.Cut(rest, "/")
	name, ok := strings.CutPrefix(rest, csiVolumes+"/")
	if !ok {
		return volume{}, refused
	}
	name, ok = strings.CutSuffix(name, "/"+mountName)
	if !ok || !uidForm.MatchString(uid) || len(validation.IsDNS1123Label(name)) > 0 {
		return volume{}, refused
	}
	return volume{PodUID: uid, Name: name}, nil
}

// asked is what the kubelet asks a door for.
type asked struct {
	volume         volume
	namespace, pod string
	policy         string
}

// The attributes of a volume: the Pod's one, and those the kubelet adds for podInfoOnMount, which win
// over the Pod's of the same name.
const (
	attributePolicy    = "egressPolicy"
	attributeNamespace = "csi.storage.k8s.io/pod.namespace"
	attributePod       = "csi.storage.k8s.io/pod.name"
	attributeUID       = "csi.storage.k8s.io/pod.uid"
	attributeAccount   = "csi.storage.k8s.io/serviceAccount.name"
	attributeEphemeral = "csi.storage.k8s.io/ephemeral"
)

// attributes are all a volume of a door has, and a volume with another is refused. To look at when
// Kubernetes is moved: a kubelet that adds a name for podInfoOnMount has every new door refused.
var attributes = []string{attributePolicy, attributeNamespace, attributePod, attributeUID, attributeAccount, attributeEphemeral}

// maxPodDoors is how many doors a Pod may have, so that a few Pods do not take all of a node's.
const maxPodDoors = 16

// parsePublish reads the kubelet's request for a door.
func parsePublish(kubeletRoot string, r *csi.NodePublishVolumeRequest) (asked, error) {
	v, err := parseTarget(kubeletRoot, r.GetTargetPath())
	if err != nil {
		return asked{}, err
	}
	said := r.GetVolumeContext()
	for key := range said {
		if !slices.Contains(attributes, key) {
			return asked{}, fmt.Errorf("the volume %s has the attribute %q: it takes %s alone", v.Name, key, attributePolicy)
		}
	}
	a := asked{volume: v, namespace: said[attributeNamespace], pod: said[attributePod], policy: said[attributePolicy]}
	switch {
	case r.GetVolumeId() == "" || r.GetVolumeCapability() == nil:
		return asked{}, fmt.Errorf("the request names no volume id or no capability")
	case r.GetVolumeCapability().GetMount() == nil:
		return asked{}, fmt.Errorf("the volume %s is asked for as a block device", v.Name)
	case said[attributeEphemeral] != "true":
		return asked{}, fmt.Errorf("the volume %s is not an ephemeral one of a Pod", v.Name)
	case said[attributeUID] != v.PodUID:
		return asked{}, fmt.Errorf("the target path is the Pod %s's and the request the Pod %q's", v.PodUID, said[attributeUID])
	case len(validation.IsDNS1123Label(a.namespace)) > 0 || len(validation.IsDNS1123Subdomain(a.pod)) > 0:
		return asked{}, fmt.Errorf("the request names no Pod: namespace %q, name %q", a.namespace, a.pod)
	case len(validation.IsDNS1123Subdomain(a.policy)) > 0:
		return asked{}, fmt.Errorf("the volume %s names no EgressPolicy: %s is %q", v.Name, attributePolicy, a.policy)
	case len(r.GetSecrets()) > 0:
		return asked{}, fmt.Errorf("the volume %s names a Secret, which a door does not take", v.Name)
	case !r.GetReadonly():
		return asked{}, fmt.Errorf("the volume %s is not readOnly: set csi.readOnly to true", v.Name)
	}
	return a, nil
}

// containerOf answers the name of the one container a's volume is a door of, or why it is none.
func containerOf(a asked, pod node.Pod, nodeName string) (string, error) {
	if pod.UID != a.volume.PodUID {
		return "", fmt.Errorf("the Pod %s/%s is another one now, of uid %s", a.namespace, a.pod, pod.UID)
	}
	if pod.Spec.NodeName != nodeName {
		return "", fmt.Errorf("the Pod %s/%s is on the node %q, not on this one", a.namespace, a.pod, pod.Spec.NodeName)
	}
	doors := map[string]bool{}
	for _, v := range pod.Spec.Volumes {
		if v.CSI != nil && v.CSI.Driver == DriverName {
			doors[v.Name] = true
		}
	}
	if !doors[a.volume.Name] {
		return "", fmt.Errorf("the Pod %s/%s has no volume %s of %s", a.namespace, a.pod, a.volume.Name, DriverName)
	}
	if len(doors) > maxPodDoors {
		return "", fmt.Errorf("the Pod %s/%s has %d volumes of %s, and a Pod may have %d", a.namespace, a.pod, len(doors), DriverName, maxPodDoors)
	}
	container := ""
	for _, c := range slices.Concat(pod.Spec.InitContainers, pod.Spec.Containers) {
		i := slices.IndexFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == a.volume.Name })
		if i < 0 {
			continue
		}
		if container != "" {
			return "", fmt.Errorf("more than one container mounts the volume %s: %s and %s; give each a volume of its own", a.volume.Name, container, c.Name)
		}
		if m := c.VolumeMounts[i]; m.SubPath != "" || m.SubPathExpr != "" {
			return "", fmt.Errorf("the container %s mounts the volume %s by a subPath, which would keep a socket the gateway has made anew", c.Name, a.volume.Name)
		}
		for j, m := range c.VolumeMounts {
			if j != i && doors[m.Name] {
				return "", fmt.Errorf("the container %s mounts the volume %s and another door at %s; it may have one, once", c.Name, a.volume.Name, m.MountPath)
			}
		}
		container = c.Name
	}
	if container == "" {
		return "", fmt.Errorf("no container mounts the volume %s", a.volume.Name)
	}
	return container, nil
}
