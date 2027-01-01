//go:build envtest_real

package tests_test

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

// The release the tests render: its namespace and the Kubernetes version helm template is told
// the cluster runs, one where in-place Pod resize is GA, as the envtest binaries are.
const (
	releaseNamespace = "mica-system"
	kubeVersion      = "1.36.0"
)

// allOnValues turns on every optional part of the chart: the operator's own gateway key and
// address, the CloudEvents sink, a dns:/// token broker with its CA, the node API's configuration
// file, the containers' gateway sockets.
var allOnValues = []string{
	"--set", "gateway.listenAddress=10.77.0.1,gateway.keySecretName=sluice-keys",
	"--set", "gateway.transparent.httpPort=3180,gateway.transparent.tlsPort=3443,gateway.transparent.dnsPort=3053",
	"--set", "gateway.events.sink=https://events.example.test/,gateway.events.tokenSecretName=events-token",
	"--set", "tokenBroker.address=dns:///broker.example.test:443,tokenBroker.audience=broker.example.test",
	"--set", "tokenBroker.ca.configMap=broker-ca",
	"--set", "node.nodeAPI.tlsSecretName=node-api-tls,node.metricsAddress=:9090",
	"--set", "node.nodeAPI.authorization.authzen.url=https://pdp.example.test",
	"--set", "node.egressForbidden={192.168.0.0/16}",
	"--set", "node.devices.enabled=true,node.devices.sharedMemoryBytes=1073741824",
	"--set", "gateway.containerSockets.enabled=true",
}

// helmTemplate renders the chart with args after the release's, and returns what helm printed and
// whether it succeeded.
func helmTemplate(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("helm", append([]string{"template", "mica", chartDir, "--namespace", releaseNamespace, "--include-crds"}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return stderr.String(), err
	}
	return string(out), nil
}

// render renders the chart and fails the test unless it renders.
func render(t *testing.T, args ...string) []*unstructured.Unstructured {
	t.Helper()
	out, err := helmTemplate(t, append([]string{"--kube-version", kubeVersion}, args...)...)
	require.NoError(t, err, "helm template: %s", out)
	dec := utilyaml.NewYAMLOrJSONDecoder(strings.NewReader(out), 4096)
	var objs []*unstructured.Unstructured
	for {
		var m map[string]any
		err := dec.Decode(&m)
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		if len(m) > 0 {
			objs = append(objs, &unstructured.Unstructured{Object: m})
		}
	}
	require.NotEmpty(t, objs)
	return objs
}

// find is the rendered object of kind and name, failing the test when there is none.
func find(t *testing.T, objs []*unstructured.Unstructured, kind, name string) *unstructured.Unstructured {
	t.Helper()
	for _, o := range objs {
		if o.GetKind() == kind && o.GetName() == name {
			return o
		}
	}
	require.Failf(t, "not rendered", "%s %s", kind, name)
	return nil
}

func TestChart_LintPasses(t *testing.T) {
	for _, args := range [][]string{nil, {"--values", filepath.Join(chartDir, "ci", "test-cluster-values.yaml")}, allOnValues} {
		out, err := exec.Command("helm", append([]string{"lint", "--strict", chartDir, "--kube-version", kubeVersion}, args...)...).CombinedOutput()
		assert.NoError(t, err, "helm lint %v: %s", args, out)
	}
}

func TestChart_RefusesKubernetesBeforeInPlaceResizeIsGA(t *testing.T) {
	out, err := helmTemplate(t, "--kube-version", "1.34.3")
	require.Error(t, err, "Kubernetes 1.34 is refused")
	assert.Contains(t, out, "MICA needs Kubernetes 1.35 or later, where in-place Pod resize is GA")

	// The control: the same render on 1.35 succeeds, so the version alone refused it.
	out, err = helmTemplate(t, "--kube-version", "1.35.0")
	assert.NoError(t, err, "Kubernetes 1.35 is accepted: %s", out)
}

func TestChart_RefusesValuesItCannotInstall(t *testing.T) {
	for _, c := range []struct {
		name string
		set  string
		want string
	}{
		{"an unknown image cache integrity", "node.imageStore.integrity=none", "node.imageStore.integrity must be fs-verity or digest-at-pull"},
		{"a relative state directory", "node.stateDir=var/lib/mica", "node.stateDir must be an absolute path"},
		{"devices without memory to share", "node.devices.enabled=true", "node.devices.enabled needs node.devices.sharedMemoryBytes"},
		{"shared memory that is no number of bytes", "node.devices.sharedMemoryBytes=4Gi", "node.devices.sharedMemoryBytes must be a whole number of bytes"},
		{"device readers that run as a handler's VMMs do", "node.devices.enabled=true,node.devices.sharedMemoryBytes=1073741824,node.devices.users.first=108191", "node.devices.users and the vmm_uid_range of node.handlers.mica-computer overlap"},
		{"device readers with a count of users below 1", "node.devices.enabled=true,node.devices.sharedMemoryBytes=1073741824,node.devices.users.count=-5", `node.devices.users.count must be a whole number of 1 to 4294967294, not "-5"`},
		{"device readers without users", "node.devices.enabled=true,node.devices.sharedMemoryBytes=1073741824,node.devices.users.count=0", "node.devices.users.count must be a whole number"},
		{"device readers that run as root", "node.devices.enabled=true,node.devices.sharedMemoryBytes=1073741824,node.devices.users.first=0", "node.devices.users.first must be a whole number"},
		{"a gateway left out", "gateway.enabled=false", "gateway.enabled is no value of the chart any more"},
		{"a gateway asked for by the value that left it out", "gateway.enabled=true", "Take it out of your values"},
		{"no gateway address", "gateway.listenAddress=", `gateway.listenAddress must be the IPv4 address on each node the gateway listens on, not ""`},
		{"a gateway address that is none", "gateway.listenAddress=10.77.0.1/32", "gateway.listenAddress must be the IPv4 address"},
		{"a gateway without a transparent port", "gateway.transparent.dnsPort=0", "gateway.transparent.httpPort, tlsPort and dnsPort must each be set"},
		{"containers' sockets of a gateway that is not root", "gateway.containerSockets.enabled=true,gateway.securityContext.runAsUser=65532", `needs a gateway that runs as user 0, not "65532"`},
		{"an events token from both a Secret and a projected audience", "gateway.events.sink=https://events.example.test/,gateway.events.tokenSecretName=events-token,gateway.events.audience=events", "choose one"},
		{"an events Secret without a sink", "gateway.events.tokenSecretName=events-token", "need gateway.events.sink"},
		{"an events audience without a sink", "gateway.events.audience=events", "need gateway.events.sink"},
		{"an events CA without a sink", "gateway.events.ca.configMap=sink-ca", "need gateway.events.sink"},
		{"an events CA for an http sink", "gateway.events.sink=http://events.example.test/,gateway.events.ca.configMap=sink-ca", "needs an https:// gateway.events.sink"},
		{"a dns token broker without an audience", "tokenBroker.address=dns:///broker:443", "tokenBroker.audience must be set"},
		{"a token audience without a broker", "tokenBroker.audience=broker", "tokenBroker.audience is set without tokenBroker.address"},
		{"a broker CA without a broker", "tokenBroker.ca.configMap=broker-ca", "tokenBroker.ca.configMap is set without a dns:/// tokenBroker.address"},
		{"a client certificate without a broker", "tokenBroker.clientCertificate.secret=svid", "tokenBroker.clientCertificate.secret is set without a dns:/// tokenBroker.address"},
		{"a broker CA for a unix broker", "tokenBroker.address=unix:///run/broker.sock,tokenBroker.ca.configMap=broker-ca", "tokenBroker.ca.configMap is set without a dns:/// tokenBroker.address"},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, err := helmTemplate(t, "--kube-version", kubeVersion, "--set", c.set)
			require.Error(t, err)
			assert.Contains(t, out, c.want)
		})
	}
}

// TestChart_LabelsEveryObjectWithItsReleaseOutsideSelectors holds ADR 0188 item 6: every object of
// micad's, its CRDs and its Pod templates carry app.kubernetes.io/version, the chart's appVersion,
// which mica cluster upgrade-check reads, and no selector uses it, since it changes at each upgrade.
func TestChart_LabelsEveryObjectWithItsReleaseOutsideSelectors(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(chartDir, "Chart.yaml"))
	require.NoError(t, err)
	var chart struct {
		AppVersion string `json:"appVersion"`
	}
	require.NoError(t, utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(b), 4096).Decode(&chart))
	require.NotEmpty(t, chart.AppVersion)

	objs := render(t, allOnValues...)
	mine, crds := 0, 0
	for _, o := range objs {
		group, _, _ := unstructured.NestedString(o.Object, "spec", "group")
		isCRD := o.GetKind() == "CustomResourceDefinition" && group == "sandbox.garam.sh"
		if o.GetLabels()["app.kubernetes.io/part-of"] != "mica" && !isCRD {
			continue
		}
		mine++
		if isCRD {
			crds++
		}
		assert.Equal(t, chart.AppVersion, o.GetLabels()["app.kubernetes.io/version"], "%s %s", o.GetKind(), o.GetName())
		if _, ok, _ := unstructured.NestedMap(o.Object, "spec", "template"); ok {
			v, _, _ := unstructured.NestedString(o.Object, "spec", "template", "metadata", "labels", "app.kubernetes.io/version")
			assert.Equal(t, chart.AppVersion, v, "the Pod template of %s %s", o.GetKind(), o.GetName())
			selector, _, _ := unstructured.NestedStringMap(o.Object, "spec", "selector", "matchLabels")
			assert.NotContains(t, selector, "app.kubernetes.io/version", "the selector of %s %s", o.GetKind(), o.GetName())
		}
		if o.GetKind() == "Service" {
			selector, _, _ := unstructured.NestedStringMap(o.Object, "spec", "selector")
			assert.NotContains(t, selector, "app.kubernetes.io/version", "the selector of Service %s", o.GetName())
		}
	}
	assert.Equal(t, 4, crds, "MICA's four CRDs")
	assert.Greater(t, mine, 20)
	for _, name := range []string{"mica-node", "sluice"} {
		v, _, _ := unstructured.NestedString(find(t, objs, "DaemonSet", name).Object, "spec", "template", "metadata", "labels", "app.kubernetes.io/version")
		assert.Equal(t, chart.AppVersion, v, "the Pods of %s", name)
	}
	v, _, _ := unstructured.NestedString(find(t, objs, "Deployment", "mica-controller").Object, "spec", "template", "metadata", "labels", "app.kubernetes.io/version")
	assert.Equal(t, chart.AppVersion, v, "the Pods of mica-controller")
}

// TestChart_RuntimeClassesAreThePackagedOnes holds the default render of the RuntimeClasses to
// packaging/kubernetes/runtimeclasses.yaml, the chart adding its labels alone. That file knows no
// installation's ranges, so it announces no internet-egress/v1; the render has no TCP listener,
// which leaves the entry out as naming no range does.
func TestChart_RuntimeClassesAreThePackagedOnes(t *testing.T) {
	objs := render(t, append(slices.Clone(allOnValues), "--set", "gateway.transparent.tcpPort=0")...)
	b, err := os.ReadFile(filepath.Join("..", "..", "packaging", "kubernetes", "runtimeclasses.yaml"))
	require.NoError(t, err)
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(b), 4096)
	n := 0
	for {
		var want map[string]any
		if err := dec.Decode(&want); err == io.EOF {
			break
		} else {
			require.NoError(t, err)
		}
		got := find(t, objs, "RuntimeClass", want["metadata"].(map[string]any)["name"].(string)).DeepCopy()
		unstructured.RemoveNestedField(got.Object, "metadata", "labels")
		assert.Equal(t, want, got.Object)
		n++
	}
	assert.Equal(t, 2, n)
}

// TestChart_RuntimeClassesAnnounceWhatTheirNodesServe holds the annotation sandbox.garam.sh/capabilities
// of each RuntimeClass (ADR 0194 item 6): egress's entry always, the node API's and internet
// egress's only when the node serves them, a value overriding a class's list, an empty one leaving the annotation out, and
// grow-disk in none.
func TestChart_RuntimeClassesAnnounceWhatTheirNodesServe(t *testing.T) {
	announced := func(objs []*unstructured.Unstructured, class string) (string, bool) {
		v, ok, err := unstructured.NestedString(find(t, objs, "RuntimeClass", class).Object, "metadata", "annotations", "sandbox.garam.sh/capabilities")
		require.NoError(t, err)
		return v, ok
	}
	for _, class := range []string{"mica-light", "mica-computer"} {
		got, ok := announced(render(t), class)
		require.True(t, ok)
		assert.Equal(t, "suspend-memory/v1,snapshot/v1,template-restore/v1,plugins/v1,display/v1,egress/v1,trust-policy/v1,multi-container/v1,claim-volume/v1", got, "no node API and no ranges of the installation's: %s", class)
		got, _ = announced(render(t, allOnValues...), class)
		assert.Equal(t, "node-api/v1,node-wake/v1,suspend-memory/v1,snapshot/v1,template-restore/v1,plugins/v1,display/v1,egress/v1,internet-egress/v1,trust-policy/v1,multi-container/v1,claim-volume/v1", got, class)
		assert.NotContains(t, got, "grow-disk")
	}
	objs := render(t, "--set", "runtimeClassCapabilities.mica-light=snapshot/v1,runtimeClassCapabilities.mica-computer=")
	got, ok := announced(objs, "mica-light")
	assert.True(t, ok)
	assert.Equal(t, "snapshot/v1", got)
	_, ok = announced(objs, "mica-computer")
	assert.False(t, ok, "an empty list leaves the annotation out")
}

// TestChart_NodeAPIClusterRoleIsBoundToNobody holds the ClusterRole sandbox-node-api (NAPI-19 of the
// sandbox-capabilities specification): the verb on each Sandbox subresource the node API's calls are
// authorized as, and no binding of it, so no one holds the rights until the operator binds them.
func TestChart_NodeAPIClusterRoleIsBoundToNobody(t *testing.T) {
	want := []string{"get sandboxes/files", "update sandboxes/files"}
	for _, sub := range []string{"wake", "pause", "exec", "terminal", "proxy"} {
		want = append(want, "create sandboxes/"+sub)
	}
	for _, verb := range []string{"create", "get", "delete"} {
		want = append(want, verb+" sandboxes/ports")
	}
	requireUnboundClusterRole(t, render(t), "sandbox-node-api", want)
}

// TestChart_EachRoleOfASessionHasAClusterRoleBoundToNobody holds the rights of computer.md §Rights
// that the node agent serves, and that neither role's grants the other.
func TestChart_EachRoleOfASessionHasAClusterRoleBoundToNobody(t *testing.T) {
	objs := render(t)
	for _, role := range []string{"agent", "person"} {
		requireUnboundClusterRole(t, objs, "sandbox-sessions-"+role, []string{
			"get sandboxes/describe", "create sandboxes/" + role, "create sandboxes/process", "create sandboxes/halt", "delete sandboxes/halt",
			"get sandboxes/monitor", "update sandboxes/monitor", "update sandboxes/pointer", "update sandboxes/keyboard",
			"get sandboxes/elements", "update sandboxes/elements", "get sandboxes/speaker", "update sandboxes/microphone",
		})
	}
}

// requireUnboundClusterRole holds that the ClusterRole grants want, each a verb and a subresource of
// agents.x-k8s.io, and nothing else, and that no binding of objs names it.
func requireUnboundClusterRole(t *testing.T, objs []*unstructured.Unstructured, name string, want []string) {
	t.Helper()
	rules, found, err := unstructured.NestedSlice(find(t, objs, "ClusterRole", name).Object, "rules")
	require.NoError(t, err)
	require.True(t, found)
	var got []string
	for _, r := range rules {
		rule := r.(map[string]any)
		assert.Equal(t, []any{"agents.x-k8s.io"}, rule["apiGroups"])
		for _, res := range rule["resources"].([]any) {
			for _, verb := range rule["verbs"].([]any) {
				got = append(got, verb.(string)+" "+res.(string))
			}
		}
	}
	assert.ElementsMatch(t, want, got, name)
	for _, o := range objs {
		if o.GetKind() == "ClusterRoleBinding" || o.GetKind() == "RoleBinding" {
			ref, _, _ := unstructured.NestedString(o.Object, "roleRef", "name")
			assert.NotEqual(t, name, ref, "%s %s binds it", o.GetKind(), o.GetName())
		}
	}
}

// TestChart_SessionsAreOffUntilSetAndAChangeRestartsTheNodeAgent holds that the configuration carries
// nodeAPI.sessions, which mica-node reads when it starts, and that the DaemonSet's Pods change with it
// and with no other section, which mica-node reads again by itself.
func TestChart_SessionsAreOffUntilSetAndAChangeRestartsTheNodeAgent(t *testing.T) {
	node := func(args ...string) (sessions map[string]any, annotations map[string]string) {
		objs := render(t, append([]string{"--set", "node.nodeAPI.tlsSecretName=tls"}, args...)...)
		raw, _, err := unstructured.NestedString(find(t, objs, "ConfigMap", "mica-node-config").Object, "data", "config.yaml")
		require.NoError(t, err)
		var file struct {
			NodeAPI struct {
				Sessions map[string]any `json:"sessions"`
			} `json:"nodeAPI"`
		}
		require.NoError(t, yaml.Unmarshal([]byte(raw), &file))
		annotations, _, err = unstructured.NestedStringMap(find(t, objs, "DaemonSet", "mica-node").Object, "spec", "template", "metadata", "annotations")
		require.NoError(t, err)
		return file.NodeAPI.Sessions, annotations
	}
	off, before := node()
	assert.Equal(t, map[string]any{"enabled": false, "origins": []any{}}, off)
	on, after := node("--set", "node.nodeAPI.sessions.enabled=true", "--set", "node.nodeAPI.sessions.origins={https://screen.example.com}")
	assert.Equal(t, map[string]any{"enabled": true, "origins": []any{"https://screen.example.com"}}, on)
	assert.NotEqual(t, before, after)
	_, same := node("--set", "node.nodeAPI.authorization.cache.size=10")
	assert.Equal(t, before, same)
}

// TestChart_NamespacesCarryPodSecurityLabels holds the Pod Security Admission labels of the two
// namespaces the chart makes: the level privileged by default, which the node agent's and the
// gateway's Pods need (hostNetwork, hostPath, privileged), the values overriding each mode and a
// mode set to the empty string leaving its label out.
func TestChart_NamespacesCarryPodSecurityLabels(t *testing.T) {
	const prefix = "pod-security.kubernetes.io/"
	podSecurity := func(objs []*unstructured.Unstructured, name string) map[string]string {
		got := map[string]string{}
		for k, v := range find(t, objs, "Namespace", name).GetLabels() {
			if after, ok := strings.CutPrefix(k, prefix); ok {
				got[after] = v
			}
		}
		return got
	}
	privileged := map[string]string{"enforce": "privileged", "audit": "privileged", "warn": "privileged"}

	objs := render(t, "--set", "createNamespace=true")
	assert.Equal(t, privileged, podSecurity(objs, releaseNamespace), "the release's namespace")
	assert.Equal(t, privileged, podSecurity(objs, "mica-gateway"), "the gateway's namespace")

	objs = render(t, "--set", "createNamespace=true",
		"--set", "podSecurity.enforce=baseline,podSecurity.warn=",
		"--set", "gateway.podSecurity.enforce=restricted,gateway.podSecurity.audit=baseline,gateway.podSecurity.warn=")
	assert.Equal(t, map[string]string{"enforce": "baseline", "audit": "privileged"}, podSecurity(objs, releaseNamespace), "the release's namespace with its values")
	assert.Equal(t, map[string]string{"enforce": "restricted", "audit": "baseline"}, podSecurity(objs, "mica-gateway"), "the gateway's namespace with its values")
}

// TestChart_NodeReadsPullSecretsAsTheKubelet renders the node agent's image pull secret identity:
// the kubelet's kubeconfig (Talos's path by default) and its certificate directory are hostPath
// mounts, read-only at the same path in mica-node alone, named by --kubelet-kubeconfig; another
// distribution's value moves them, an empty one mounts nothing; and the node agent's ClusterRole
// holds no rule on secrets or serviceaccounts (the Node authorizer serves the read).
func TestChart_NodeReadsPullSecretsAsTheKubelet(t *testing.T) {
	type mount struct {
		path     string
		readOnly bool
	}
	pod := func(objs []*unstructured.Unstructured) (args []string, mounts map[string]mount, hostPaths map[string][2]string, others int) {
		ds := find(t, objs, "DaemonSet", "mica-node")
		containers, _, _ := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "containers")
		mounts, hostPaths = map[string]mount{}, map[string][2]string{}
		for _, c := range containers {
			c := c.(map[string]any)
			ms, _, _ := unstructured.NestedSlice(c, "volumeMounts")
			for _, m := range ms {
				m := m.(map[string]any)
				name := m["name"].(string)
				if !strings.HasPrefix(name, "kubelet-") || name == "kubelet-pods" {
					continue
				}
				if c["name"] != "mica-node" {
					others++
					continue
				}
				ro, _ := m["readOnly"].(bool)
				mounts[name] = mount{m["mountPath"].(string), ro}
			}
			if c["name"] == "mica-node" {
				as, _, _ := unstructured.NestedStringSlice(c, "args")
				args = as
			}
		}
		volumes, _, _ := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "volumes")
		for _, v := range volumes {
			v := v.(map[string]any)
			if name := v["name"].(string); strings.HasPrefix(name, "kubelet-") && name != "kubelet-pods" {
				path, _, _ := unstructured.NestedString(v, "hostPath", "path")
				typ, _, _ := unstructured.NestedString(v, "hostPath", "type")
				hostPaths[name] = [2]string{path, typ}
			}
		}
		return
	}
	hasArg := func(args []string, prefix string) (string, bool) {
		for _, a := range args {
			if strings.HasPrefix(a, prefix) {
				return a, true
			}
		}
		return "", false
	}

	objs := render(t)
	args, mounts, hostPaths, others := pod(objs)
	arg, _ := hasArg(args, "--kubelet-kubeconfig")
	assert.Equal(t, "--kubelet-kubeconfig=/etc/kubernetes/kubeconfig-kubelet", arg)
	assert.Equal(t, map[string]mount{
		"kubelet-kubeconfig": {"/etc/kubernetes/kubeconfig-kubelet", true},
		"kubelet-pki":        {"/var/lib/kubelet/pki", true},
	}, mounts)
	assert.Equal(t, map[string][2]string{
		"kubelet-kubeconfig": {"/etc/kubernetes/kubeconfig-kubelet", "File"},
		"kubelet-pki":        {"/var/lib/kubelet/pki", "Directory"},
	}, hostPaths)
	assert.Zero(t, others, "no container but mica-node mounts the kubelet's identity")

	role := find(t, objs, "ClusterRole", "mica-node")
	rules, _, _ := unstructured.NestedSlice(role.Object, "rules")
	for _, r := range rules {
		resources, _, _ := unstructured.NestedStringSlice(r.(map[string]any), "resources")
		for _, res := range resources {
			assert.NotContains(t, []string{"secrets", "serviceaccounts", "*"}, res, "mica-node's ClusterRole")
		}
	}

	args, mounts, hostPaths, _ = pod(render(t, "--set", "node.kubelet.kubeconfig=/etc/kubernetes/kubelet.conf", "--set", "node.kubelet.pkiDir=/etc/kubernetes/pki"))
	arg, _ = hasArg(args, "--kubelet-kubeconfig")
	assert.Equal(t, "--kubelet-kubeconfig=/etc/kubernetes/kubelet.conf", arg)
	assert.Equal(t, mount{"/etc/kubernetes/kubelet.conf", true}, mounts["kubelet-kubeconfig"])
	assert.Equal(t, [2]string{"/etc/kubernetes/pki", "Directory"}, hostPaths["kubelet-pki"])

	args, mounts, hostPaths, _ = pod(render(t, "--set", "node.kubelet.kubeconfig="))
	_, found := hasArg(args, "--kubelet-kubeconfig")
	assert.False(t, found, "no flag without a kubeconfig")
	assert.Empty(t, mounts)
	assert.Empty(t, hostPaths)
}

// TestChart_StateDirIsTheNodesPathInThePod renders the test cluster's values: the state directory
// is a hostPath mounted at the same path in each container that uses it, and each handler's micad
// keeps its state under it with the integrity mode the values name.
func TestChart_StateDirIsTheNodesPathInThePod(t *testing.T) {
	objs := render(t, "--values", filepath.Join(chartDir, "ci", "test-cluster-values.yaml"))
	ds := find(t, objs, "DaemonSet", "mica-node")
	volumes, _, _ := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "volumes")
	var hostPath string
	for _, v := range volumes {
		if v.(map[string]any)["name"] == "state" {
			hostPath, _, _ = unstructured.NestedString(v.(map[string]any), "hostPath", "path")
		}
	}
	assert.Equal(t, "/var/mnt/mica-state", hostPath)
	containers, _, _ := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "containers")
	require.Len(t, containers, 3, "mica-node and one micad per handler")
	for _, c := range containers {
		c := c.(map[string]any)
		mounts, _, _ := unstructured.NestedSlice(c, "volumeMounts")
		var at string
		for _, m := range mounts {
			if m.(map[string]any)["name"] == "state" {
				at = m.(map[string]any)["mountPath"].(string)
			}
		}
		assert.Equal(t, "/var/mnt/mica-state", at, "container %s", c["name"])
		privileged, _, _ := unstructured.NestedBool(c, "securityContext", "privileged")
		assert.True(t, privileged, "container %s is privileged", c["name"])
	}
	tolerations, _, _ := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "tolerations")
	assert.Equal(t, []any{map[string]any{"key": "mica.garam.sh/bot", "operator": "Exists", "effect": "NoSchedule"}}, tolerations)

	cm := find(t, objs, "ConfigMap", "micad-config")
	for _, h := range []string{"mica-light", "mica-computer"} {
		raw, _, _ := unstructured.NestedString(cm.Object, "data", h+".json.tmpl")
		require.NotEmpty(t, raw, h)
		// Each action names a value of the image's guest.json or vmm.json, which these keys do not read.
		raw = regexp.MustCompile(`\{\{[^}]*\}\}`).ReplaceAllString(raw, "null")
		var cfg map[string]any
		require.NoError(t, yaml.Unmarshal([]byte(raw), &cfg), h)
		assert.Equal(t, "/var/mnt/mica-state/"+h, cfg["state_dir"], h)
		assert.Equal(t, "digest-at-pull", cfg["image_store"].(map[string]any)["integrity"], h)
		assert.Equal(t, "/var/mnt/mica-state/mica-node/plugins/sha256", cfg["layers"].(map[string]any)["directory"], h+" attaches layers from mica-node's plugin cache")
	}
}

// TestChart_GatewaySecurityContextIsAValue checks that the gateway's Pod and container
// securityContext come from gateway.podSecurityContext and gateway.securityContext, and that the
// defaults run as root with no capability and a read-only root filesystem: the gateway's hostPath
// directories are root's, and the gateway writes them.
func TestChart_GatewaySecurityContextIsAValue(t *testing.T) {
	contexts := func(objs []*unstructured.Unstructured) (pod, container map[string]any) {
		ds := find(t, objs, "DaemonSet", "sluice")
		pod, _, _ = unstructured.NestedMap(ds.Object, "spec", "template", "spec", "securityContext")
		containers, _, _ := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "containers")
		container, _ = containers[0].(map[string]any)["securityContext"].(map[string]any)
		return pod, container
	}

	pod, container := contexts(render(t))
	assert.Equal(t, map[string]any{"runAsUser": float64(0), "runAsGroup": float64(0), "seccompProfile": map[string]any{"type": "RuntimeDefault"}}, pod)
	assert.Equal(t, map[string]any{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "capabilities": map[string]any{"drop": []any{"ALL"}}}, container)

	pod, container = contexts(render(t,
		"--set", "gateway.podSecurityContext.runAsUser=65532,gateway.podSecurityContext.runAsGroup=65532,gateway.podSecurityContext.runAsNonRoot=true",
		"--set", "gateway.securityContext.readOnlyRootFilesystem=false"))
	assert.EqualValues(t, 65532, pod["runAsUser"])
	assert.EqualValues(t, 65532, pod["runAsGroup"])
	assert.Equal(t, true, pod["runAsNonRoot"])
	assert.Equal(t, false, container["readOnlyRootFilesystem"], "a value overrides the default")
	assert.Equal(t, false, container["allowPrivilegeEscalation"], "the rest of the default stays")
}

// TestChart_TokenBrokerIsSetOnlyWhenNamed checks ADR 0174 item 8: the gateway asks the broker the
// values name with a ServiceAccount token of the audience they name, and a chart without a broker
// gives the gateway neither flag nor token.
func TestChart_TokenBrokerIsSetOnlyWhenNamed(t *testing.T) {
	gateway := func(objs []*unstructured.Unstructured) (args []string, volumes []any) {
		ds := find(t, objs, "DaemonSet", "sluice")
		containers, _, _ := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "containers")
		raw, _, _ := unstructured.NestedStringSlice(containers[0].(map[string]any), "args")
		volumes, _, _ = unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "volumes")
		return raw, volumes
	}
	brokerToken := func(volumes []any) map[string]any {
		for _, v := range volumes {
			if v.(map[string]any)["name"] == "token-broker" {
				sources, _, _ := unstructured.NestedSlice(v.(map[string]any), "projected", "sources")
				return sources[0].(map[string]any)["serviceAccountToken"].(map[string]any)
			}
		}
		return nil
	}

	args, volumes := gateway(render(t, allOnValues...))
	assert.Contains(t, args, "--token-broker=dns:///broker.example.test:443")
	assert.Contains(t, args, "--token-broker-token-file=/var/run/secrets/mica.garam.sh/token-broker/token")
	assert.Equal(t, "broker.example.test", brokerToken(volumes)["audience"])

	args, volumes = gateway(render(t))
	for _, a := range args {
		assert.NotContains(t, a, "--token-broker", "no broker is named")
	}
	assert.Nil(t, brokerToken(volumes), "no broker token is projected")
}

// TestChart_EventsSinkTokenAndCA checks garamsh/mica#1400: the gateway sends the sink a token from
// the Secret named or a projected one of the audience, trusts the roots of the ConfigMap named, and
// has none of the three without a value that names it.
func TestChart_EventsSinkTokenAndCA(t *testing.T) {
	const (
		sink      = "gateway.events.sink=https://events.example.test/"
		tokenFile = "--events-token-file=/etc/sluice/events/token"
		caFile    = "--events-ca-file=/etc/sluice/events-ca/ca.crt"
	)
	// gateway is the gateway's arguments and its events mounts and volumes by name.
	gateway := func(t *testing.T, set string) (args []string, mounts, volumes map[string]any) {
		ds := find(t, render(t, "--set", set), "DaemonSet", "sluice")
		automount, found, _ := unstructured.NestedBool(ds.Object, "spec", "template", "spec", "automountServiceAccountToken")
		assert.True(t, found)
		assert.False(t, automount)
		containers, _, _ := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "containers")
		container := containers[0].(map[string]any)
		args, _, _ = unstructured.NestedStringSlice(container, "args")
		byName := func(list []any) map[string]any {
			m := map[string]any{}
			for _, e := range list {
				if name := e.(map[string]any)["name"].(string); strings.HasPrefix(name, "events-") {
					require.NotContains(t, m, name, "one of each name")
					m[name] = e
				}
			}
			return m
		}
		ms, _, _ := unstructured.NestedSlice(container, "volumeMounts")
		vs, _, _ := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "volumes")
		return args, byName(ms), byName(vs)
	}
	mount := func(name, path string) map[string]any {
		return map[string]any{"name": name, "mountPath": path, "readOnly": true}
	}

	t.Run("a token of a Secret", func(t *testing.T) {
		args, mounts, volumes := gateway(t, sink+",gateway.events.tokenSecretName=events-token")
		assert.Contains(t, args, tokenFile)
		assert.NotContains(t, args, caFile)
		assert.Equal(t, map[string]any{"events-token": mount("events-token", "/etc/sluice/events")}, mounts)
		name, _, _ := unstructured.NestedString(volumes, "events-token", "secret", "secretName")
		assert.Equal(t, "events-token", name)
	})
	t.Run("a projected token", func(t *testing.T) {
		args, mounts, volumes := gateway(t, sink+",gateway.events.audience=events.example.test")
		assert.Contains(t, args, tokenFile)
		assert.Equal(t, map[string]any{"events-token": mount("events-token", "/etc/sluice/events")}, mounts)
		sources, _, _ := unstructured.NestedSlice(volumes, "events-token", "projected", "sources")
		require.Len(t, sources, 1)
		token, _, _ := unstructured.NestedMap(sources[0].(map[string]any), "serviceAccountToken")
		assert.Equal(t, "events.example.test", token["audience"])
		assert.Equal(t, "token", token["path"])
		assert.NotContains(t, volumes["events-token"], "secret")
	})
	for _, c := range []struct{ name, set, key string }{
		{"a CA under the default key", sink + ",gateway.events.ca.configMap=sink-ca", "ca.crt"},
		{"a CA under a key named", sink + ",gateway.events.ca.configMap=sink-ca,gateway.events.ca.key=root.pem", "root.pem"},
	} {
		t.Run(c.name, func(t *testing.T) {
			args, mounts, volumes := gateway(t, c.set)
			assert.Contains(t, args, caFile)
			assert.NotContains(t, args, tokenFile)
			// The whole directory, with no subPath, so that a renewed ConfigMap arrives.
			assert.Equal(t, map[string]any{"events-ca": mount("events-ca", "/etc/sluice/events-ca")}, mounts)
			name, _, _ := unstructured.NestedString(volumes, "events-ca", "configMap", "name")
			assert.Equal(t, "sink-ca", name)
			items, _, _ := unstructured.NestedSlice(volumes, "events-ca", "configMap", "items")
			assert.Equal(t, []any{map[string]any{"key": c.key, "path": "ca.crt"}}, items)
		})
	}
	t.Run("a sink alone", func(t *testing.T) {
		args, mounts, volumes := gateway(t, sink)
		assert.Contains(t, args, "--events-sink=https://events.example.test/")
		assert.NotContains(t, args, tokenFile)
		assert.NotContains(t, args, caFile)
		assert.Empty(t, mounts)
		assert.Empty(t, volumes)
	})
}

// TestChart_TokenBrokerCAIsMountedOnlyWhenNamed checks garamsh/mica#1239: with tokenBroker.ca the
// gateway mounts that ConfigMap's key read-only and passes it as --token-broker-ca-file, and without
// it the gateway has neither, as before.
func TestChart_TokenBrokerCAIsMountedOnlyWhenNamed(t *testing.T) {
	const caFile = "/etc/sluice/token-broker-ca/ca.crt"
	gateway := func(objs []*unstructured.Unstructured) (args []string, mount, volume map[string]any) {
		ds := find(t, objs, "DaemonSet", "sluice")
		containers, _, _ := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "containers")
		container := containers[0].(map[string]any)
		args, _, _ = unstructured.NestedStringSlice(container, "args")
		mounts, _, _ := unstructured.NestedSlice(container, "volumeMounts")
		for _, m := range mounts {
			if m.(map[string]any)["name"] == "token-broker-ca" {
				mount = m.(map[string]any)
			}
		}
		volumes, _, _ := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "volumes")
		for _, v := range volumes {
			if v.(map[string]any)["name"] == "token-broker-ca" {
				volume = v.(map[string]any)
			}
		}
		return args, mount, volume
	}

	// garam's connector writes its CA as <release>-token-broker under ca.crt in the gateway's
	// namespace (garamsh/garam#3131); another key is taken too.
	for _, c := range []struct{ name, set, key string }{
		{"the default key", "tokenBroker.ca.configMap=garam-token-broker", "ca.crt"},
		{"a key named", "tokenBroker.ca.configMap=garam-token-broker,tokenBroker.ca.key=root.pem", "root.pem"},
	} {
		t.Run(c.name, func(t *testing.T) {
			args, mount, volume := gateway(render(t, append(slices.Clone(allOnValues), "--set", c.set)...))
			assert.Contains(t, args, "--token-broker-ca-file="+caFile)
			require.NotNil(t, mount, "the CA is mounted")
			assert.Equal(t, "/etc/sluice/token-broker-ca", mount["mountPath"])
			assert.Equal(t, true, mount["readOnly"])
			require.NotNil(t, volume, "the CA's volume is rendered")
			name, _, _ := unstructured.NestedString(volume, "configMap", "name")
			assert.Equal(t, "garam-token-broker", name)
			items, _, _ := unstructured.NestedSlice(volume, "configMap", "items")
			assert.Equal(t, []any{map[string]any{"key": c.key, "path": "ca.crt"}}, items)
		})
	}

	// The control: a broker without a CA, and no broker, give the gateway neither.
	for _, args := range [][]string{
		{"--set", "tokenBroker.address=dns:///broker.example.test:443,tokenBroker.audience=broker.example.test"},
		nil,
	} {
		got, mount, volume := gateway(render(t, args...))
		for _, a := range got {
			assert.NotContains(t, a, "--token-broker-ca-file", "no CA is named")
		}
		assert.Nil(t, mount, "no CA is mounted")
		assert.Nil(t, volume, "no CA volume is rendered")
	}
}

// TestChart_WarnsOfADNSTokenBrokerWithoutCA checks garamsh/mica#1239: a dns:/// broker with no CA
// still renders, with a warning in the manifest, since a broker may hold a certificate the host
// trusts; with a CA, or no broker, there is no warning.
func TestChart_WarnsOfADNSTokenBrokerWithoutCA(t *testing.T) {
	const warning = "# WARNING: tokenBroker.address is a dns:/// broker and tokenBroker.ca names no ConfigMap"
	dnsBroker := []string{"--kube-version", kubeVersion, "--set",
		"tokenBroker.address=dns:///broker.example.test:443,tokenBroker.audience=broker.example.test"}
	out, err := helmTemplate(t, dnsBroker...)
	require.NoError(t, err, "a dns:/// broker without a CA is installed: %s", out)
	assert.Contains(t, out, warning)

	out, err = helmTemplate(t, append(dnsBroker, "--set", "tokenBroker.ca.configMap=garam-token-broker")...)
	require.NoError(t, err, out)
	assert.NotContains(t, out, warning, "a CA is named")
	out, err = helmTemplate(t, "--kube-version", kubeVersion)
	require.NoError(t, err, out)
	assert.NotContains(t, out, warning, "no broker is named")
}

// TestChart_APIServerAcceptsEveryObject creates every object the chart renders, under the default
// values, the test cluster's and every option on, on a real API server, and then asks it what the
// node agent's and mica-controller's ServiceAccounts may do.
func TestChart_APIServerAcceptsEveryObject(t *testing.T) {
	for _, c := range []struct {
		name string
		args []string
	}{
		{"default values", nil},
		{"the test cluster's values", []string{"--values", filepath.Join(chartDir, "ci", "test-cluster-values.yaml")}},
		{"every option on", allOnValues},
	} {
		t.Run(c.name, func(t *testing.T) {
			cl := startBareCluster(t)
			apply(t, cl, render(t, c.args...))
			assertAccess(t, cl)
		})
	}
}

// startBareCluster starts an API server and etcd with no CRD and returns an admin client of it.
func startBareCluster(t *testing.T) client.Client {
	t.Helper()
	env := &envtest.Environment{}
	restConfig, err := env.Start()
	require.NoError(t, err, "start envtest; KUBEBUILDER_ASSETS names its binaries")
	t.Cleanup(func() { assert.NoError(t, env.Stop()) })
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))
	cl, err := client.New(restConfig, client.Options{Scheme: scheme})
	require.NoError(t, err)
	return cl
}

// apply creates the CRDs and waits until each is established, then the namespaces, then the rest,
// each create failing the test with the API server's refusal.
func apply(t *testing.T, cl client.Client, objs []*unstructured.Unstructured) {
	t.Helper()
	ctx := context.Background()
	phase := func(o *unstructured.Unstructured) int {
		switch o.GetKind() {
		case "CustomResourceDefinition":
			return 0
		case "Namespace":
			return 1
		}
		return 2
	}
	if !hasNamespace(objs, releaseNamespace) {
		ns := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": releaseNamespace}}}
		objs = append(objs, ns)
	}
	for p := range 3 {
		for _, o := range objs {
			if phase(o) != p {
				continue
			}
			require.NoError(t, cl.Create(ctx, o.DeepCopy()), "create %s %s/%s", o.GetKind(), o.GetNamespace(), o.GetName())
			if p == 0 {
				waitEstablished(t, cl, o.GetName())
			}
		}
	}
}

func hasNamespace(objs []*unstructured.Unstructured, name string) bool {
	for _, o := range objs {
		if o.GetKind() == "Namespace" && o.GetName() == name {
			return true
		}
	}
	return false
}

// waitEstablished waits until the CRD named is Established, so objects of its kind can be made.
func waitEstablished(t *testing.T, cl client.Client, name string) {
	t.Helper()
	require.Eventually(t, func() bool {
		var crd apiextensionsv1.CustomResourceDefinition
		if err := cl.Get(context.Background(), client.ObjectKey{Name: name}, &crd); err != nil {
			return false
		}
		for _, c := range crd.Status.Conditions {
			if c.Type == apiextensionsv1.Established && c.Status == apiextensionsv1.ConditionTrue {
				return true
			}
		}
		return false
	}, 30*time.Second, 100*time.Millisecond, "CRD %s established", name)
}

// assertAccess asks the API server, by SubjectAccessReview, what the chart's RBAC grants the node
// agent and mica-controller: what each needs (docs/architecture/workspace.md), and, as controls, a
// Secret outside the gateway's namespace and a write the node agent does not make.
func assertAccess(t *testing.T, cl client.Client) {
	t.Helper()
	node := "system:serviceaccount:" + releaseNamespace + ":mica-node"
	controller := "system:serviceaccount:" + releaseNamespace + ":mica-controller"
	for _, c := range []struct {
		user string
		attr authorizationv1.ResourceAttributes
		want bool
	}{
		{node, authorizationv1.ResourceAttributes{Group: "sandbox.garam.sh", Resource: "egresspolicies", Verb: "list"}, true},
		{node, authorizationv1.ResourceAttributes{Group: "sandbox.garam.sh", Resource: "modelproviders", Verb: "list"}, true},
		{node, authorizationv1.ResourceAttributes{Group: "sandbox.garam.sh", Resource: "modelproviders", Subresource: "status", Verb: "patch", Name: "anthropic"}, true},
		{node, authorizationv1.ResourceAttributes{Resource: "secrets", Verb: "get", Namespace: "mica-gateway", Name: "anthropic-key"}, true},
		{node, authorizationv1.ResourceAttributes{Resource: "secrets", Verb: "get", Namespace: "team-a", Name: "anthropic-key"}, false},
		{node, authorizationv1.ResourceAttributes{Group: "sandbox.garam.sh", Resource: "modelproviders", Verb: "update", Name: "anthropic"}, false},
		{node, authorizationv1.ResourceAttributes{Group: "agents.x-k8s.io", Resource: "sandboxes", Verb: "get", Namespace: "team-a"}, true},
		{node, authorizationv1.ResourceAttributes{Group: "agents.x-k8s.io", Resource: "sandboxes", Subresource: "status", Verb: "patch", Namespace: "team-a"}, true},
		{node, authorizationv1.ResourceAttributes{Group: "extensions.agents.x-k8s.io", Resource: "sandboxtemplates", Verb: "get", Namespace: "team-a"}, true},
		{node, authorizationv1.ResourceAttributes{Group: "sandbox.garam.sh", Resource: "trustpolicies", Verb: "get", Name: "default"}, true},
		{node, authorizationv1.ResourceAttributes{Group: "sandbox.garam.sh", Resource: "trustpolicies", Verb: "update", Name: "default"}, false},
		{node, authorizationv1.ResourceAttributes{Group: "sandbox.garam.sh", Resource: "sandboxsnapshots", Verb: "list"}, true},
		{node, authorizationv1.ResourceAttributes{Group: "sandbox.garam.sh", Resource: "sandboxsnapshots", Subresource: "status", Verb: "patch", Namespace: "team-a"}, true},
		{node, authorizationv1.ResourceAttributes{Resource: "pods", Subresource: "resize", Verb: "patch", Namespace: "team-a"}, true},
		{node, authorizationv1.ResourceAttributes{Resource: "nodes", Subresource: "status", Verb: "patch"}, true},
		{node, authorizationv1.ResourceAttributes{Resource: "events", Verb: "create", Namespace: "default"}, true},
		{node, authorizationv1.ResourceAttributes{Resource: "serviceaccounts", Subresource: "token", Verb: "create", Namespace: releaseNamespace, Name: "mica-node"}, true},
		{node, authorizationv1.ResourceAttributes{Resource: "serviceaccounts", Subresource: "token", Verb: "create", Namespace: releaseNamespace, Name: "mica-controller"}, false},
		{node, authorizationv1.ResourceAttributes{Group: "coordination.k8s.io", Resource: "leases", Verb: "get", Namespace: releaseNamespace, Name: "node-1"}, true},
		{node, authorizationv1.ResourceAttributes{Group: "coordination.k8s.io", Resource: "leases", Verb: "create", Namespace: releaseNamespace}, true},
		{node, authorizationv1.ResourceAttributes{Group: "coordination.k8s.io", Resource: "leases", Verb: "update", Namespace: releaseNamespace, Name: "node-1"}, true},
		{node, authorizationv1.ResourceAttributes{Group: "coordination.k8s.io", Resource: "leases", Verb: "update", Namespace: "kube-node-lease", Name: "node-1"}, false},
		{node, authorizationv1.ResourceAttributes{Group: "authorization.k8s.io", Resource: "subjectaccessreviews", Verb: "create"}, true},
		{controller, authorizationv1.ResourceAttributes{Group: "agents.x-k8s.io", Resource: "sandboxes", Verb: "list"}, true},
		// A changed Suspended Sandbox's pin (ADR 0225): the controller watches Sandboxes and Pods,
		// patches the Sandbox and deletes a Pod; it makes and changes no Pod.
		{controller, authorizationv1.ResourceAttributes{Group: "agents.x-k8s.io", Resource: "sandboxes", Verb: "watch"}, true},
		{controller, authorizationv1.ResourceAttributes{Group: "agents.x-k8s.io", Resource: "sandboxes", Verb: "patch", Namespace: "team-a"}, true},
		{controller, authorizationv1.ResourceAttributes{Group: "agents.x-k8s.io", Resource: "sandboxes", Verb: "delete", Namespace: "team-a"}, false},
		{controller, authorizationv1.ResourceAttributes{Resource: "pods", Verb: "watch"}, true},
		{controller, authorizationv1.ResourceAttributes{Resource: "pods", Verb: "delete", Namespace: "team-a"}, true},
		{controller, authorizationv1.ResourceAttributes{Resource: "pods", Verb: "patch", Namespace: "team-a"}, false},
		{controller, authorizationv1.ResourceAttributes{Resource: "pods", Verb: "create", Namespace: "team-a"}, false},
		{controller, authorizationv1.ResourceAttributes{Group: "sandbox.garam.sh", Resource: "trustpolicies", Verb: "get", Name: "default"}, true},
		{controller, authorizationv1.ResourceAttributes{Group: "sandbox.garam.sh", Resource: "sandboxsnapshots", Verb: "get", Namespace: "team-a"}, true},
		// A gone node's SandboxSnapshot (ADR 0191): the controller watches Nodes and
		// SandboxSnapshots and takes the finalizer off, with an event; it changes no Node.
		{controller, authorizationv1.ResourceAttributes{Group: "sandbox.garam.sh", Resource: "sandboxsnapshots", Verb: "watch"}, true},
		{controller, authorizationv1.ResourceAttributes{Group: "sandbox.garam.sh", Resource: "sandboxsnapshots", Verb: "patch", Namespace: "team-a"}, true},
		{controller, authorizationv1.ResourceAttributes{Resource: "nodes", Verb: "watch"}, true},
		{controller, authorizationv1.ResourceAttributes{Resource: "nodes", Verb: "patch"}, false},
		{controller, authorizationv1.ResourceAttributes{Group: "events.k8s.io", Resource: "events", Verb: "create", Namespace: "team-a"}, true},
		{controller, authorizationv1.ResourceAttributes{Resource: "secrets", Verb: "get", Namespace: "team-a"}, true},
		{controller, authorizationv1.ResourceAttributes{Resource: "secrets", Verb: "list", Namespace: "team-a"}, false},
		// The release window (ADR 0188): the controller writes its release on its RuntimeClasses and
		// the node agent reads it; neither may do the other's.
		{controller, authorizationv1.ResourceAttributes{Group: "node.k8s.io", Resource: "runtimeclasses", Verb: "patch", Name: "mica-light"}, true},
		{controller, authorizationv1.ResourceAttributes{Group: "node.k8s.io", Resource: "runtimeclasses", Verb: "delete", Name: "mica-light"}, false},
		{node, authorizationv1.ResourceAttributes{Group: "node.k8s.io", Resource: "runtimeclasses", Verb: "get", Name: "mica-light"}, true},
		{node, authorizationv1.ResourceAttributes{Group: "node.k8s.io", Resource: "runtimeclasses", Verb: "patch", Name: "mica-light"}, false},
	} {
		attr := c.attr
		sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{User: c.user, ResourceAttributes: &attr}}
		require.NoError(t, cl.Create(context.Background(), sar))
		assert.Equal(t, c.want, sar.Status.Allowed, "%s %s %s/%s in %q: %s", c.user, attr.Verb, attr.Resource, attr.Subresource, attr.Namespace, sar.Status.Reason)
	}
	// The node agent reads the cluster issuer's keys to check a ServiceAccount token.
	sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{User: node, NonResourceAttributes: &authorizationv1.NonResourceAttributes{Path: "/openid/v1/jwks", Verb: "get"}}}
	require.NoError(t, cl.Create(context.Background(), sar))
	assert.True(t, sar.Status.Allowed, "the node agent reads the issuer's keys")
}

// TestChart_CertManagerModeRendersNoPrivateKey renders the webhook's pair from cert-manager, as the
// plain manifests do: no Secret of the chart's holds a key, the self-signed Issuer issues the
// Certificate, and cert-manager fills each webhook configuration's caBundle. The control is the
// default render, which holds the pair it made.
func TestChart_CertManagerModeRendersNoPrivateKey(t *testing.T) {
	objs := render(t, "--set", "controller.webhook.certManager.enabled=true")
	for _, o := range objs {
		assert.NotEqual(t, "Secret", o.GetKind(), "a Secret %s is rendered", o.GetName())
	}
	cert := find(t, objs, "Certificate", "mica-controller")
	issuer, _, _ := unstructured.NestedString(cert.Object, "spec", "issuerRef", "name")
	assert.Equal(t, "mica-controller-selfsigned", issuer)
	find(t, objs, "Issuer", "mica-controller-selfsigned")
	for _, kind := range []string{"MutatingWebhookConfiguration", "ValidatingWebhookConfiguration"} {
		hook := find(t, objs, kind, "mica-controller")
		assert.Equal(t, releaseNamespace+"/mica-controller", hook.GetAnnotations()["cert-manager.io/inject-ca-from"], kind)
		webhooks, _, _ := unstructured.NestedSlice(hook.Object, "webhooks")
		for _, w := range webhooks {
			_, has, _ := unstructured.NestedString(w.(map[string]any), "clientConfig", "caBundle")
			assert.False(t, has, "%s %s carries a caBundle of its own", kind, w.(map[string]any)["name"])
		}
	}

	secret := find(t, render(t), "Secret", "mica-controller-tls")
	key, _, _ := unstructured.NestedString(secret.Object, "data", "tls.key")
	assert.NotEmpty(t, key, "the default render holds the pair it made")
}

// TestChart_NodeAgentMountsContainerdsRunDirectory checks that mica-node mounts the node's
// containerd run directory at the same path, receiving what is mounted under it later, because it
// relays a container's stdio through the FIFOs the CRI makes there and exec and logs open them at
// the host's path; and that node.containerdRunDir moves it.
func TestChart_NodeAgentMountsContainerdsRunDirectory(t *testing.T) {
	mounted := func(dir string, args ...string) {
		ds := find(t, render(t, args...), "DaemonSet", "mica-node")
		containers, _, _ := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "containers")
		var mount map[string]any
		for _, c := range containers {
			if c.(map[string]any)["name"] != "mica-node" {
				continue
			}
			mounts, _, _ := unstructured.NestedSlice(c.(map[string]any), "volumeMounts")
			for _, m := range mounts {
				if m.(map[string]any)["mountPath"] == dir {
					mount = m.(map[string]any)
				}
			}
		}
		require.NotNil(t, mount, "mica-node mounts %s", dir)
		assert.Equal(t, "HostToContainer", mount["mountPropagation"])
		volumes, _, _ := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "volumes")
		for _, v := range volumes {
			if v.(map[string]any)["name"] == mount["name"] {
				assert.Equal(t, map[string]any{"path": dir, "type": "Directory"}, v.(map[string]any)["hostPath"])
				return
			}
		}
		require.Fail(t, "no volume", "%v", mount["name"])
	}
	mounted("/run/containerd")
	mounted("/run/k3s/containerd", "--set", "node.containerdRunDir=/run/k3s/containerd")
}

// TestChart_GatewayKeysAreRegularFilesNotLinks checks that sluice reads its keys from a directory
// of regular files: a Secret volume's files are links into ..data, which sluice refuses, so the
// Secret is mounted apart and an init container copies each key file into a memory volume at
// /etc/sluice/keys, mode 0400, under the securityContext sluice runs with.
func TestChart_GatewayKeysAreRegularFilesNotLinks(t *testing.T) {
	ds := find(t, render(t, "--set", "gateway.keySecretName=sluice-keys"), "DaemonSet", "sluice")
	spec, _, _ := unstructured.NestedMap(ds.Object, "spec", "template", "spec")
	containers := spec["containers"].([]any)
	sluice := containers[0].(map[string]any)
	assert.Contains(t, sluice["args"], "--keys=/etc/sluice/keys")
	assert.NotContains(t, sluice["args"], "--create-key", "a gateway with the operator's keys makes none beside them")

	volumes := map[string]map[string]any{}
	for _, v := range spec["volumes"].([]any) {
		volumes[v.(map[string]any)["name"].(string)] = v.(map[string]any)
	}
	mountOf := func(c map[string]any, dir string) string {
		for _, m := range c["volumeMounts"].([]any) {
			if m.(map[string]any)["mountPath"] == dir {
				return m.(map[string]any)["name"].(string)
			}
		}
		return ""
	}
	keys := mountOf(sluice, "/etc/sluice/keys")
	require.NotEmpty(t, keys, "sluice reads /etc/sluice/keys")
	assert.Equal(t, map[string]any{"medium": "Memory"}, volumes[keys]["emptyDir"], "the keys sluice reads are in memory")

	inits := spec["initContainers"].([]any)
	require.Len(t, inits, 1)
	init := inits[0].(map[string]any)
	secret := mountOf(init, "/etc/sluice/keys-secret")
	require.NotEmpty(t, secret)
	assert.Equal(t, "sluice-keys", volumes[secret]["secret"].(map[string]any)["secretName"], "the Secret is mounted apart from sluice")
	assert.Equal(t, keys, mountOf(init, "/etc/sluice/keys"), "the init container writes where sluice reads")
	assert.Equal(t, sluice["securityContext"], init["securityContext"], "the copies are the user sluice runs as's")
	assert.Equal(t, "sh", init["command"].([]any)[0], "the image has a shell: sluice's own has none")
	assert.Contains(t, init["command"].([]any)[2], "install -m 0400", "install follows the links and sets the mode")
}

// TestChart_AGatewayWithNoKeySecretMakesItsKeyInMemory holds ADR 0260 item 2: with no Secret named
// the gateway makes a key of its own in a memory volume it alone mounts, waits for nothing the
// operator makes, and no object of the release holds a private key.
func TestChart_AGatewayWithNoKeySecretMakesItsKeyInMemory(t *testing.T) {
	emptied := filepath.Join(t.TempDir(), "values.yaml")
	require.NoError(t, os.WriteFile(emptied, []byte("gateway:\n  keySecretName:\n"), 0o600))
	for name, args := range map[string][]string{
		"the chart's own values":           nil,
		"a values file with the name bare": {"-f", emptied},
	} {
		t.Run(name, func(t *testing.T) {
			objs := render(t, args...)
			spec, _, _ := unstructured.NestedMap(find(t, objs, "DaemonSet", "sluice").Object, "spec", "template", "spec")
			assert.NotContains(t, spec, "initContainers", "there is no Secret to copy a key from")
			sluice := spec["containers"].([]any)[0].(map[string]any)
			assert.Contains(t, sluice["args"], "--keys=/etc/sluice/keys")
			assert.Contains(t, sluice["args"], "--create-key")
			assert.Contains(t, sluice["volumeMounts"], map[string]any{"name": "keys", "mountPath": "/etc/sluice/keys", "readOnly": false})
			assert.Contains(t, spec["volumes"], map[string]any{"name": "keys", "emptyDir": map[string]any{"medium": "Memory"}})
			for _, v := range spec["volumes"].([]any) {
				assert.NotContains(t, v, "secret", "the Pod starts with no Secret made")
			}
			for _, o := range objs {
				text, err := yaml.Marshal(o.Object)
				require.NoError(t, err)
				if o.GetName() != "mica-controller-tls" {
					assert.NotContains(t, string(text), "PRIVATE KEY", "%s %s", o.GetKind(), o.GetName())
				}
			}
		})
	}
}

// TestChart_EveryHandlersWorkspacesAreSentToTheGateway checks that each handler's micad has a
// network.gateway naming the gateway's address, the transparent listeners sluice is started with and
// its proxy and LLM ports, with no value set, and that the node agent sets the table at the same
// address, which gateway.listenAddress moves in both.
func TestChart_EveryHandlersWorkspacesAreSentToTheGateway(t *testing.T) {
	configs := func(args ...string) map[string]string {
		cm := find(t, render(t, args...), "ConfigMap", "micad-config")
		data, _, _ := unstructured.NestedStringMap(cm.Object, "data")
		require.Len(t, data, 2)
		return data
	}
	gateway := func(address string) *regexp.Regexp {
		return regexp.MustCompile(`"gateway": \{\s*"address": "` + regexp.QuoteMeta(address) + `",\s*"dns_port": 3053,\s*"http_port": 3180,\s*"ports": \[\s*3128,\s*3129\s*\],\s*"tcp_port": 3181,\s*"tls_port": 3443\s*\}`)
	}
	for _, c := range []struct {
		address string
		args    []string
	}{
		{"10.77.255.1", nil},
		{"192.168.200.1", []string{"--set", "gateway.listenAddress=192.168.200.1"}},
	} {
		for name, doc := range configs(c.args...) {
			assert.Regexp(t, gateway(c.address), doc, name)
		}
		node, _, _ := unstructured.NestedSlice(find(t, render(t, c.args...), "DaemonSet", "mica-node").Object, "spec", "template", "spec", "containers")
		args := node[0].(map[string]any)["args"]
		assert.Contains(t, args, "--egress-listen="+c.address)
		assert.Contains(t, args, "--egress-control=/run/sluice/control.sock")
	}
	sluice := find(t, render(t), "DaemonSet", "sluice")
	containers, _, _ := unstructured.NestedSlice(sluice.Object, "spec", "template", "spec", "containers")
	args := containers[0].(map[string]any)["args"]
	for _, want := range []string{"--transparent-http-port=3180", "--transparent-tls-port=3443", "--transparent-dns-port=3053", "--transparent-tcp-port=3181"} {
		assert.Contains(t, args, want)
	}
}

// TestChart_TokenBrokerClientCertificateIsMountedOnlyWhenNamed checks garamsh/mica#1336: with
// tokenBroker.clientCertificate the gateway mounts that Secret's two keys read-only and passes them
// as --token-broker-cert-file and --token-broker-key-file (sluice ADR 0016), and without it the
// gateway has neither, as before.
func TestChart_TokenBrokerClientCertificateIsMountedOnlyWhenNamed(t *testing.T) {
	gateway := func(objs []*unstructured.Unstructured) (args []string, mount, volume map[string]any) {
		ds := find(t, objs, "DaemonSet", "sluice")
		containers, _, _ := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "containers")
		container := containers[0].(map[string]any)
		args, _, _ = unstructured.NestedStringSlice(container, "args")
		mounts, _, _ := unstructured.NestedSlice(container, "volumeMounts")
		for _, m := range mounts {
			if m.(map[string]any)["name"] == "token-broker-client" {
				mount = m.(map[string]any)
			}
		}
		volumes, _, _ := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "volumes")
		for _, v := range volumes {
			if v.(map[string]any)["name"] == "token-broker-client" {
				volume = v.(map[string]any)
			}
		}
		return args, mount, volume
	}

	for _, c := range []struct{ name, set, cert, key string }{
		{"the default keys", "tokenBroker.clientCertificate.secret=svid", "tls.crt", "tls.key"},
		{"keys named", "tokenBroker.clientCertificate.secret=svid,tokenBroker.clientCertificate.certKey=svid.pem,tokenBroker.clientCertificate.keyKey=svid-key.pem", "svid.pem", "svid-key.pem"},
	} {
		t.Run(c.name, func(t *testing.T) {
			args, mount, volume := gateway(render(t, append(slices.Clone(allOnValues), "--set", c.set)...))
			assert.Contains(t, args, "--token-broker-cert-file=/etc/sluice/token-broker-client/tls.crt")
			assert.Contains(t, args, "--token-broker-key-file=/etc/sluice/token-broker-client/tls.key")
			require.NotNil(t, mount, "the certificate is mounted")
			assert.Equal(t, "/etc/sluice/token-broker-client", mount["mountPath"])
			assert.Equal(t, true, mount["readOnly"])
			require.NotNil(t, volume, "the certificate's volume is rendered")
			name, _, _ := unstructured.NestedString(volume, "secret", "secretName")
			assert.Equal(t, "svid", name)
			items, _, _ := unstructured.NestedSlice(volume, "secret", "items")
			assert.Equal(t, []any{
				map[string]any{"key": c.cert, "path": "tls.crt"},
				map[string]any{"key": c.key, "path": "tls.key"},
			}, items)
		})
	}

	// The control: a broker without one, and no broker, give the gateway neither flag.
	for _, args := range [][]string{allOnValues, nil} {
		got, mount, volume := gateway(render(t, args...))
		for _, a := range got {
			assert.NotContains(t, a, "--token-broker-cert-file")
			assert.NotContains(t, a, "--token-broker-key-file")
		}
		assert.Nil(t, mount, "no certificate is mounted")
		assert.Nil(t, volume, "no certificate volume is rendered")
	}
}

// TestChart_MicadSeesTheKubeletsPods checks that each handler's micad, and no other container,
// mounts the kubelet's pods directory at the same path, receiving what the kubelet mounts and
// unmounts there, that mica-node is told the same root and may get claims, and that
// node.kubelet.rootDir moves it all (ADR 0221 item 18).
func TestChart_MicadSeesTheKubeletsPods(t *testing.T) {
	check := func(root string, args ...string) {
		objs := render(t, args...)
		ds := find(t, objs, "DaemonSet", "mica-node")
		containers, _, _ := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "containers")
		micads := 0
		for _, c := range containers {
			c := c.(map[string]any)
			mounts, _, _ := unstructured.NestedSlice(c, "volumeMounts")
			var pods map[string]any
			for _, m := range mounts {
				if m.(map[string]any)["name"] == "kubelet-pods" {
					pods = m.(map[string]any)
				}
			}
			if c["name"] == "mica-node" {
				assert.Nil(t, pods, "mica-node reads the directory below /host")
				got, _, _ := unstructured.NestedStringSlice(c, "args")
				assert.Contains(t, got, "--kubelet-root="+root)
				continue
			}
			micads++
			assert.Equal(t, map[string]any{"name": "kubelet-pods", "mountPath": root + "/pods", "mountPropagation": "HostToContainer"}, pods, "%s", c["name"])
		}
		assert.Equal(t, 2, micads)
		volumes, _, _ := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "volumes")
		assert.Contains(t, volumes, map[string]any{"name": "kubelet-pods", "hostPath": map[string]any{"path": root + "/pods", "type": "Directory"}})

		rules, _, _ := unstructured.NestedSlice(find(t, objs, "ClusterRole", "mica-node").Object, "rules")
		assert.Contains(t, rules, map[string]any{"apiGroups": []any{""}, "resources": []any{"persistentvolumeclaims"}, "verbs": []any{"get"}})
	}
	check("/var/lib/kubelet")
	check("/data/kubelet", "--set", "node.kubelet.rootDir=/data/kubelet/")
}

// TestChart_DevicesAreOnlyThereWhenTheOperatorEnablesThem checks that mica-node gets the reader's
// flags and the cgroups only with node.devices.enabled, and each micad a mount that reaches the node
// for the memory VMs share, without which a micad that starts again finds none of it, only with
// node.devices.sharedMemoryBytes. The two are apart so that devices can be turned off while VMs still
// have shared memory.
func TestChart_DevicesAreOnlyThereWhenTheOperatorEnablesThem(t *testing.T) {
	reader := []string{
		"--device-reader=/usr/libexec/mica/device-reader/mica-device-reader",
		"--device-reader-cgroup=/sys/fs/cgroup/mica-device-readers",
		"--device-reader-users=108192:1024",
		"--device-memory-limit=64Mi",
		"--device-readers-memory-limit=4Gi",
	}
	for _, c := range []struct {
		name            string
		args            []string
		devices, memory bool
	}{
		{"by default", nil, false, false},
		{"enabled", []string{"--set", "node.devices.enabled=true,node.devices.sharedMemoryBytes=4294967296"}, true, true},
		{"turned off again", []string{"--set", "node.devices.sharedMemoryBytes=4294967296"}, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			ds := find(t, render(t, c.args...), "DaemonSet", "mica-node")
			containers, _, _ := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "containers")
			require.Len(t, containers, 3)
			for _, container := range containers {
				container := container.(map[string]any)
				mounts, _, _ := unstructured.NestedSlice(container, "volumeMounts")
				if container["name"] != "mica-node" {
					want := map[string]any{"name": "shared-memory", "mountPath": "/run/mica-memory", "mountPropagation": "Bidirectional"}
					assert.Equal(t, c.memory, slices.ContainsFunc(mounts, func(m any) bool { return assert.ObjectsAreEqual(want, m) }), "%s: %v", container["name"], mounts)
					continue
				}
				var got []string
				args, _, _ := unstructured.NestedStringSlice(container, "args")
				for _, a := range args {
					if strings.HasPrefix(a, "--device-") {
						got = append(got, a)
					}
				}
				cgroup := slices.ContainsFunc(mounts, func(m any) bool { return m.(map[string]any)["mountPath"] == "/sys/fs/cgroup" })
				assert.Equal(t, c.devices, cgroup, "mica-node makes the readers' cgroups")
				if c.devices {
					assert.Equal(t, reader, got)
				} else {
					assert.Empty(t, got)
				}
			}
			volumes, _, _ := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "volumes")
			want := map[string]any{"name": "shared-memory", "hostPath": map[string]any{"path": "/run/mica-memory", "type": "DirectoryOrCreate"}}
			assert.Equal(t, c.memory, slices.ContainsFunc(volumes, func(v any) bool { return assert.ObjectsAreEqual(want, v) }))
		})
	}
}
