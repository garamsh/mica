package admission_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/json"

	"github.com/garamsh/mica/host/internal/onehost/admission"
)

const digest = "@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// served is a Sandbox that asks for every kind of thing one host serves.
const served = `{
  "apiVersion": "agents.x-k8s.io/v1beta1",
  "kind": "Sandbox",
  "metadata": {
    "name": "ws-1", "namespace": "team-a",
    "labels": {"app": "ws"},
    "annotations": {"example.com/owner": "a person", "sandbox.garam.sh/plugins": "[{\"name\":\"display\",\"ref\":\"registry.test/display` + digest + `\"}]", "sandbox.garam.sh/restart-requested": "1"}
  },
  "spec": {
    "operatingMode": "Running",
    "service": false,
    "shutdownPolicy": "Retain",
    "podTemplate": {
      "metadata": {
        "labels": {"app": "ws"},
        "annotations": {
          "kubectl.kubernetes.io/default-container": "ws",
          "sandbox.garam.sh/probes": "[{\"name\":\"up\",\"httpGet\":{\"port\":8080,\"path\":\"/\"}}]"
        }
      },
      "spec": {
        "runtimeClassName": "mica-computer",
        "restartPolicy": "OnFailure",
        "terminationGracePeriodSeconds": 5,
        "automountServiceAccountToken": false,
        "enableServiceLinks": false,
        "setHostnameAsFQDN": false,
        "hostNetwork": false,
        "shareProcessNamespace": true,
        "os": {"name": "linux"},
        "resources": {"limits": {"cpu": "2", "memory": "2Gi"}, "requests": {"cpu": "1"}},
        "securityContext": {"runAsUser": 1000, "runAsGroup": 1000, "runAsNonRoot": true, "supplementalGroups": [2000], "seccompProfile": {"type": "Unconfined"}},
        "volumes": [
          {"name": "work", "emptyDir": {"sizeLimit": "1Gi", "mode": 511}},
          {"name": "fast", "emptyDir": {"medium": "Memory"}},
          {"name": "tools", "image": {"reference": "registry.test/tools` + digest + `", "pullPolicy": "IfNotPresent"}}
        ],
        "initContainers": [
          {"name": "setup", "image": "registry.test/setup` + digest + `", "command": ["true"]},
          {"name": "side", "image": "registry.test/side` + digest + `", "restartPolicy": "Always"}
        ],
        "containers": [{
          "name": "ws", "image": "registry.test/ws` + digest + `", "imagePullPolicy": "Always",
          "command": ["sleep"], "args": ["infinity"], "workingDir": "/work",
          "ports": [{"name": "web", "containerPort": 8080, "protocol": "TCP"}],
          "env": [{"name": "A", "value": "b"}, {"name": "NAME", "valueFrom": {"fieldRef": {"fieldPath": "metadata.name"}}}],
          "resources": {"limits": {"cpu": "1", "memory": "1Gi", "ephemeral-storage": "4Gi"}, "requests": {"memory": "1Gi"}},
          "volumeMounts": [
            {"name": "work", "mountPath": "/work", "subPath": "a/b"},
            {"name": "tools", "mountPath": "/tools", "readOnly": true, "mountPropagation": "None"}
          ],
          "securityContext": {
            "capabilities": {"add": ["SYS_PTRACE"], "drop": ["ALL"]}, "privileged": false,
            "readOnlyRootFilesystem": true, "allowPrivilegeEscalation": false, "procMount": "Default"
          },
          "stdin": true, "tty": true
        }]
      }
    }
  }
}`

// check answers the refusals of the Sandbox that JSON holds, each as text.
func check(t *testing.T, object string) []string {
	t.Helper()
	sandbox := &v1beta1.Sandbox{}
	strict, err := json.UnmarshalStrict([]byte(object), sandbox)
	require.NoError(t, err)
	require.Empty(t, strict)
	var said []string
	for _, r := range admission.Check(sandbox, []string{"mica-computer", "mica-other"}) {
		said = append(said, r.String())
	}
	return said
}

func TestCheck_ServesWhatOneHostDoes(t *testing.T) {
	assert.Empty(t, check(t, served))
}

// TestCheck_RefusesWhatOneHostDoesNotDoByItsPath changes one thing of the
// Sandbox that is served, and is answered that one path.
func TestCheck_RefusesWhatOneHostDoesNotDoByItsPath(t *testing.T) {
	const (
		pod       = `"restartPolicy": "OnFailure",`
		ws        = `"command": ["sleep"], `
		spec      = "spec.podTemplate.spec."
		container = spec + "containers[0]."
	)
	for name, tc := range map[string]struct{ old, new, path, reason string }{
		"another kind":                     {`"kind": "Sandbox"`, `"kind": "Pod"`, "kind", "one host takes a Sandbox"},
		"another version":                  {`/v1beta1"`, `/v1alpha1"`, "apiVersion", "agents.x-k8s.io/v1beta1"},
		"a name of a path":                 {`"name": "ws-1"`, `"name": "../ws"`, "metadata.name", "not a DNS label"},
		"no namespace":                     {`, "namespace": "team-a"`, ``, "metadata.namespace", "not a DNS label"},
		"a finalizer":                      {`"labels": {"app": "ws"},` + "\n    " + `"annotations": {"example`, `"finalizers": ["a/b"], "annotations": {"example`, "metadata.finalizers", "only when it is asked to"},
		"an egress policy":                 {`"example.com/owner"`, `"sandbox.garam.sh/egress-policy"`, "metadata.annotations[sandbox.garam.sh/egress-policy]", "no egress gateway yet"},
		"an egress policy on the Pod":      {`"kubectl.kubernetes.io/default-container"`, `"sandbox.garam.sh/egress-policy"`, "spec.podTemplate.metadata.annotations[sandbox.garam.sh/egress-policy]", "no egress gateway yet"},
		"an annotation from a later MICA":  {`"example.com/owner"`, `"sandbox.garam.sh/later"`, "metadata.annotations[sandbox.garam.sh/later]", "does not know the annotation"},
		"the probes on the Sandbox":        {`"example.com/owner"`, `"sandbox.garam.sh/probes"`, "metadata.annotations[sandbox.garam.sh/probes]", "belongs on the Pod template"},
		"plugins that are no list":         {`"[{\"name\":\"display\"`, `"[{\"nme\":\"display\"`, "metadata.annotations[sandbox.garam.sh/plugins]", "not a JSON array"},
		"the plugins on the Pod":           {`"kubectl.kubernetes.io/default-container"`, `"sandbox.garam.sh/plugins"`, "spec.podTemplate.metadata.annotations[sandbox.garam.sh/plugins]", "belongs on the Sandbox"},
		"the plugins' status":              {`"example.com/owner"`, `"sandbox.garam.sh/plugins-status"`, "metadata.annotations[sandbox.garam.sh/plugins-status]", "mica-host writes"},
		"a probe with no kind":             {`,\"httpGet\":{\"port\":8080,\"path\":\"/\"}`, ``, "spec.podTemplate.metadata.annotations[sandbox.garam.sh/probes]", "sandbox.garam.sh/probes"},
		"a claim template":                 {`"service": false,`, `"volumeClaimTemplates": [{"metadata": {"name": "a"}, "spec": {}}],`, "spec.volumeClaimTemplates", "no claims"},
		"a Service":                        {`"service": false`, `"service": true`, "spec.service", "no Service"},
		"a time to end":                    {`"service": false,`, `"shutdownTime": "2030-01-01T00:00:00Z",`, "spec.shutdownTime", "by the clock"},
		"Delete at the end":                {`"Retain"`, `"Delete"`, "spec.shutdownPolicy", "by the clock"},
		"another operating mode":           {`"operatingMode": "Running"`, `"operatingMode": "Paused"`, "spec.operatingMode", "Running or Suspended"},
		"no runtime":                       {`"runtimeClassName": "mica-computer",`, ``, spec + "runtimeClassName", "it has mica-computer, mica-other"},
		"another runtime":                  {`"mica-computer"`, `"runc"`, spec + "runtimeClassName", "no micad of this host"},
		"another restart policy":           {`"OnFailure"`, `"Sometimes"`, spec + "restartPolicy", "not Always, OnFailure or Never"},
		"a grace below zero":               {`"terminationGracePeriodSeconds": 5`, `"terminationGracePeriodSeconds": -1`, spec + "terminationGracePeriodSeconds", "less than zero"},
		"a node by name":                   {pod, pod + `"nodeName": "n",`, spec + "nodeName", "places no Pod"},
		"an empty affinity":                {pod, pod + `"affinity": {},`, spec + "affinity", "places no Pod"},
		"a token":                          {`"automountServiceAccountToken": false`, `"automountServiceAccountToken": true`, spec + "automountServiceAccountToken", "no service accounts"},
		"the host's network":               {`"hostNetwork": false`, `"hostNetwork": true`, spec + "hostNetwork", "shares no namespace"},
		"a pull secret":                    {pod, pod + `"imagePullSecrets": [{"name": "a"}],`, spec + "imagePullSecrets", "no Secret"},
		"Windows":                          {`{"name": "linux"}`, `{"name": "windows"}`, spec + "os.name", "runs Linux"},
		"memory without cpu":               {`{"limits": {"cpu": "2", "memory": "2Gi"}, "requests": {"cpu": "1"}}`, `{"limits": {"memory": "2Gi"}}`, spec + "resources.limits", "both cpu and memory"},
		"a seccomp profile":                {`{"type": "Unconfined"}`, `{"type": "RuntimeDefault"}`, spec + "securityContext.seccompProfile", "applies no profile"},
		"a group of volumes":               {`"supplementalGroups": [2000]`, `"fsGroup": 2000`, spec + "securityContext.fsGroup", "writable for any user"},
		"a group that is none":             {`[2000]`, `[2000, -1]`, spec + "securityContext.supplementalGroups[1]", "not an id of Linux"},
		"huge pages":                       {`"Memory"`, `"HugePages"`, spec + "volumes[1].emptyDir.medium", "medium Memory"},
		"a mode of a directory":            {`511`, `448`, spec + "volumes[0].emptyDir.mode", "writable for any user"},
		"a claim":                          {`{"name": "fast", "emptyDir": {"medium": "Memory"}}`, `{"name": "fast", "persistentVolumeClaim": {"claimName": "a"}}`, spec + "volumes[1].persistentVolumeClaim", "no claims"},
		"a host's directory":               {`{"name": "fast", "emptyDir": {"medium": "Memory"}}`, `{"name": "fast", "hostPath": {"path": "/"}}`, spec + "volumes[1].hostPath", "nothing of its host's files"},
		"a volume of nothing":              {`{"name": "fast", "emptyDir": {"medium": "Memory"}}`, `{"name": "fast"}`, spec + "volumes[1]", "names no source"},
		"a volume of two":                  {`{"name": "fast", "emptyDir": {"medium": "Memory"}}`, `{"name": "fast", "emptyDir": {}, "image": {"reference": "a` + digest + `"}}`, spec + "volumes[1]", "more than one source"},
		"two volumes of a name":            {`"name": "fast"`, `"name": "work"`, spec + "volumes[1].name", "another has the name"},
		"an image volume by tag":           {`registry.test/tools` + digest, `registry.test/tools:1`, spec + "volumes[2].image.reference", "not pinned"},
		"an image volume of no image":      {`"reference": "registry.test/tools` + digest + `", `, ``, spec + "volumes[2].image.reference", "names no image"},
		"an image by tag":                  {`registry.test/ws` + digest, `registry.test/ws:1`, container + "image", "not pinned"},
		"an image nobody pulls":            {`"imagePullPolicy": "Always"`, `"imagePullPolicy": "Never"`, container + "imagePullPolicy", "is pulled"},
		"an init container that fails":     {`"restartPolicy": "Always"}`, `"restartPolicy": "OnFailure"}`, spec + "initContainers[1].restartPolicy", "only as a sidecar"},
		"a probe of the kubelet":           {ws, ws + `"livenessProbe": {},`, container + "livenessProbe", "sandbox.garam.sh/probes"},
		"a probe of an init container":     {`"command": ["true"]}`, `"command": ["true"], "startupProbe": {}}`, spec + "initContainers[0].startupProbe", "sandbox.garam.sh/probes"},
		"a hook":                           {ws, ws + `"lifecycle": {},`, container + "lifecycle", "no lifecycle hooks"},
		"a restart policy of its own":      {ws, ws + `"restartPolicy": "Always",`, container + "restartPolicy", "its Pod's restartPolicy"},
		"a port of the host":               {`"containerPort": 8080`, `"containerPort": 8080, "hostPort": 80`, container + "ports[0].hostPort", "own socket"},
		"a ConfigMap":                      {ws, ws + `"envFrom": [{"configMapRef": {"name": "a"}}],`, container + "envFrom", "no Secret or ConfigMap"},
		"a Secret's key":                   {`{"fieldRef": {"fieldPath": "metadata.name"}}`, `{"secretKeyRef": {"name": "a", "key": "b"}}`, container + "env[1].valueFrom.secretKeyRef", "no Secret"},
		"a field of the node":              {`"fieldPath": "metadata.name"`, `"fieldPath": "spec.nodeName"`, container + "env[1].valueFrom.fieldRef.fieldPath", "metadata.name, metadata.namespace, metadata.uid"},
		"a field of no source":             {`{"fieldRef": {"fieldPath": "metadata.name"}}`, `{}`, container + "env[1].valueFrom", "names no source"},
		"a variable twice":                 {`"name": "NAME"`, `"name": "A"`, container + "env[1].name", "another has the name"},
		"a GPU":                            {`"ephemeral-storage": "4Gi"}`, `"example.com/gpu": "1"}`, container + "resources.limits.example.com/gpu", "no devices"},
		"no cpu":                           {`"cpu": "1", "memory"`, `"cpu": "0", "memory"`, container + "resources.limits.cpu", "not more than zero"},
		"a request above its limit":        {`"requests": {"memory": "1Gi"}`, `"requests": {"memory": "2Gi"}`, container + "resources.requests.memory", "more than the limit"},
		"a request with no limit":          {`"cpu": "1", "memory": "1Gi", "ephemeral`, `"cpu": "1", "ephemeral`, container + "resources.requests.memory", "state the limit too"},
		"a mount of no volume":             {`{"name": "work", "mountPath"`, `{"name": "none", "mountPath"`, container + "volumeMounts[0].name", "no volume of the name"},
		"a mount out of its volume":        {`"a/b"`, `"../b"`, container + "volumeMounts[0].subPath", "below the volume"},
		"two mounts of a path":             {`"mountPath": "/tools"`, `"mountPath": "/work"`, container + "volumeMounts[1].mountPath", "another mount has the path"},
		"a mount that is not absolute":     {`"mountPath": "/tools"`, `"mountPath": "tools"`, container + "volumeMounts[1].mountPath", "not absolute"},
		"a directory that is not absolute": {`"workingDir": "/work"`, `"workingDir": "work"`, container + "workingDir", "not absolute"},
		"a privileged container":           {`"privileged": false`, `"privileged": true`, container + "securityContext.privileged", "not privileged"},
		"a capability with its prefix":     {`"SYS_PTRACE"`, `"CAP_SYS_PTRACE"`, container + "securityContext.capabilities.add[0]", "without CAP_"},
		"a capability nobody knows":        {`"SYS_PTRACE"`, `"SYS_EVERYTHING"`, container + "securityContext.capabilities.add[0]", "not a capability's name"},
		"an unmasked /proc":                {`"procMount": "Default"`, `"procMount": "Unmasked"`, container + "securityContext.procMount", "the usual /proc"},
		"two containers of a name":         {`"name": "side"`, `"name": "setup"`, spec + "initContainers[1].name", "another has the name"},
		"root that must not be":            {`"procMount": "Default"`, `"runAsUser": 0`, spec + "securityContext.runAsNonRoot", "is root"},
	} {
		t.Run(name, func(t *testing.T) {
			require.Contains(t, served, tc.old)
			said := check(t, strings.Replace(served, tc.old, tc.new, 1))
			require.Len(t, said, 1)
			path, reason, _ := strings.Cut(said[0], ": ")
			assert.Equal(t, tc.path, path)
			assert.Contains(t, reason, tc.reason)
		})
	}
}

func TestCheck_TheUserOfAnImageCannotBeCheckedOrGivenAGroup(t *testing.T) {
	object := strings.Replace(served, `"runAsUser": 1000, `, ``, 1)
	said := check(t, object)
	assert.Len(t, said, 6, "of three containers, each the user's two refusals")
	assert.Contains(t, said, "spec.podTemplate.spec.securityContext.runAsNonRoot: name the user in runAsUser: the image's is not known before it runs")
	assert.Contains(t, said, "spec.podTemplate.spec.securityContext.runAsGroup: a group needs runAsUser")
}

func TestCheck_NamesEveryRefusalAtOnce(t *testing.T) {
	object := strings.Replace(served, `"service": false`, `"service": true`, 1)
	object = strings.Replace(object, `"hostNetwork": false`, `"hostNetwork": true`, 1)
	assert.Len(t, check(t, object), 2)
}

func TestCheck_ASandboxWithoutAContainerIsNone(t *testing.T) {
	said := check(t, `{"apiVersion": "agents.x-k8s.io/v1beta1", "kind": "Sandbox", "metadata": {"name": "a", "namespace": "b"}, "spec": {"podTemplate": {"spec": {"runtimeClassName": "mica-computer", "containers": []}}}}`)
	assert.Equal(t, []string{"spec.podTemplate.spec.containers: a computer needs a container"}, said)
}
