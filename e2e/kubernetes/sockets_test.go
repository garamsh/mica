//go:build kubernetes_real

package kubernetes_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	bodies     = "bodies"
	oneURL     = "http://one.outside.svc.cluster.local:8080/"
	twoURL     = "http://two.outside.svc.cluster.local:8080/"
	doorDriver = "gateway-socket.sandbox.garam.sh"
	doorPath   = "/run/sandbox/gateway"
	refused    = "403 the destination is not one of the workspace's hosts"
)

// A container of a Pod that is no VM reaches what its own EgressPolicy names, by the gateway's socket
// in it alone, and goes on doing so after each part under it has started again (ADR 0261). The Pods
// are in a namespace at the level restricted, whose network lets nothing out.
func TestContainerSockets(t *testing.T) {
	must(t, "kubectl", "-n", "mica-gateway", "rollout", "status", "daemonset/sluice", "--timeout=200s")
	makeNamespaces(t)
	serveOutside(t)
	for name, namespace := range map[string]string{"one": bodies, "two": bodies, "elsewhere": "outside"} {
		host := name
		if name == "elsewhere" {
			host = "one"
		}
		givePolicy(t, name, namespace, host)
	}

	uid := startBody(t, "body", bodySpec("one"))
	giveAsk(t, "body")
	assert.Equal(t, "200 one", askDirect(t, "body", "one", oneURL), "the control: without a network policy the network leads there")
	apply(t, object{"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy", "metadata": object{"name": "nothing-out", "namespace": bodies},
		"spec": object{"podSelector": object{}, "policyTypes": []string{"Egress"}}})
	eventually(t, "the network lets nothing out", func() error {
		if got := askDirect(t, "body", "one", oneURL); !strings.HasPrefix(got, "no answer") {
			return fmt.Errorf("the network answers %q", got)
		}
		return nil
	})

	works := func(t *testing.T) {
		t.Helper()
		requireDoors(t, "body")
	}
	t.Run("each container has its own policy's hosts and a third has no socket", func(t *testing.T) {
		works(t)
		assert.Equal(t, refused, askDoor(t, "body", "one", twoURL))
		assert.Equal(t, refused, askDoor(t, "body", "two", oneURL))
		_, err := run("", "kubectl", "-n", bodies, "exec", "body", "-c", "none", "--", "ls", doorPath)
		assert.ErrorContains(t, err, "No such file or directory")
		_, err = run("", "kubectl", "-n", bodies, "exec", "body", "-c", "one", "--", "touch", doorPath+"/x")
		assert.ErrorContains(t, err, "Read-only file system")
	})

	t.Run("another Pod has doors of its own", func(t *testing.T) {
		before := len(openDoors(t))
		startBody(t, "second", bodySpec("one"))
		giveAsk(t, "second")
		requireDoors(t, "second")
		assert.Len(t, openDoors(t), before+2)
		must(t, "kubectl", "-n", bodies, "delete", "pod", "second", "--timeout=100s")
		assert.Len(t, openDoors(t), before)
	})

	t.Run("a policy of another namespace is none", func(t *testing.T) {
		startBody(t, "stranger", bodySpec("elsewhere"))
		giveAsk(t, "stranger")
		assert.Equal(t, refused, askDoor(t, "stranger", "one", oneURL))
		assert.Equal(t, "200 two", askDoor(t, "stranger", "two", twoURL), "the control: the Pod's other door")
		must(t, "kubectl", "-n", bodies, "delete", "pod", "stranger", "--timeout=100s")
	})

	t.Run("a Pod whose door is not one container's does not start", requireRefusals)

	t.Run("a door follows its policy while its container runs", func(t *testing.T) {
		answers := func(want string) {
			t.Helper()
			eventually(t, "the door of one", func() error {
				if got := askDoor(t, "body", "one", oneURL); got != want {
					return fmt.Errorf("the gateway answers %q", got)
				}
				return nil
			})
		}
		givePolicy(t, "one", bodies, "two")
		answers(refused)
		givePolicy(t, "one", bodies, "one")
		answers("200 one")
		must(t, "kubectl", "-n", bodies, "delete", "egresspolicy", "one")
		answers(refused)
		assert.Equal(t, "200 two", askDoor(t, "body", "two", twoURL), "the control: the Pod's other door")
		givePolicy(t, "one", bodies, "one")
		works(t)
		requireRestarts(t, "body", "0 0 0")
	})

	t.Run("the gateway starts again", func(t *testing.T) {
		restartGateway(t)
		works(t)
		requireRestarts(t, "body", "0 0 0")
	})

	t.Run("the node agent is away", func(t *testing.T) {
		startBody(t, "leaves", bodySpec("one"))
		back := takeNodeAgentAway(t)
		works(t)
		applyBody(t, "waits", bodySpec("one"))
		must(t, "kubectl", "-n", bodies, "delete", "pod", "leaves", "--force", "--grace-period=0")
		eventually(t, "the kubelet asked for the new Pod's volumes", func() error {
			if events := must(t, "kubectl", "-n", bodies, "get", "events", "--field-selector", "involvedObject.name=waits", "-o", "jsonpath={.items[*].message}"); !strings.Contains(events, doorDriver) {
				return fmt.Errorf("the events are %q", events)
			}
			return nil
		})
		assert.Equal(t, "Pending", must(t, "kubectl", "-n", bodies, "get", "pod", "waits", "-o", "jsonpath={.status.phase}"))
		back()
		readyBody(t, "waits")
		giveAsk(t, "waits")
		requireDoors(t, "waits")
		works(t)
		requireRestarts(t, "body", "0 0 0")
		must(t, "kubectl", "-n", bodies, "delete", "pod", "waits", "--timeout=100s")
		requireDoorsOf(t, uid)
	})

	t.Run("a container starts again", func(t *testing.T) {
		id := strings.TrimSpace(must(t, "k3s", "crictl", "ps", "--quiet", "--name", "^two$", "--label", "io.kubernetes.pod.uid="+uid))
		must(t, "k3s", "crictl", "stop", id)
		eventually(t, "the container started again", func() error { return restarts(t, "body", "0 0 1") })
		works(t)
	})

	t.Run("the kubelet starts again", func(t *testing.T) {
		must(t, "systemctl", "restart", "k3s")
		nodeReady(t)
		works(t)
		requireRestarts(t, "body", "0 0 1")
		requireDoorsOf(t, uid)
	})

	t.Run("the node starts again", func(t *testing.T) {
		restartNode(t)
		works(t)
		requireDoorsOf(t, uid)
	})

	must(t, "kubectl", "-n", bodies, "delete", "pod", "body", "--timeout=100s")
	assert.Empty(t, openDoors(t), "no door is left")
	assert.Empty(t, doorMounts(t), "no mount is left")
}

// makeNamespaces makes, until the test ends, the namespace of the Pods with doors, at the level
// restricted, and outside, of what they reach.
func makeNamespaces(t *testing.T) {
	t.Helper()
	apply(t, object{"apiVersion": "v1", "kind": "Namespace", "metadata": object{"name": bodies, "labels": object{"pod-security.kubernetes.io/enforce": "restricted"}}})
	apply(t, object{"apiVersion": "v1", "kind": "Namespace", "metadata": object{"name": "outside"}})
	t.Cleanup(func() { must(t, "kubectl", "delete", "namespace", bodies, "outside", "--timeout=200s") })
}

// serveOutside serves, in the namespace outside, a page at each of two names that says the name.
func serveOutside(t *testing.T) {
	t.Helper()
	for _, name := range []string{"one", "two"} {
		apply(t, object{"apiVersion": "v1", "kind": "Service", "metadata": object{"name": name, "namespace": "outside"}, "spec": object{
			"selector": object{"app": name}, "ports": []object{{"port": 8080}},
		}})
		apply(t, object{"apiVersion": "v1", "kind": "Pod", "metadata": object{"name": name, "namespace": "outside", "labels": object{"app": name}}, "spec": object{
			"terminationGracePeriodSeconds": 1,
			"containers": []object{{
				"name": "main", "image": busybox, "readinessProbe": object{"tcpSocket": object{"port": 8080}},
				"command": []string{"sh", "-c", "mkdir /www; echo " + name + " >/www/index.html; exec httpd -f -p 8080 -h /www"},
			}},
		}})
	}
	must(t, "kubectl", "-n", "outside", "wait", "--for=condition=Ready", "pod/one", "pod/two", "--timeout=100s")
}

// givePolicy makes the EgressPolicy, or changes it, to name the host of outside alone.
func givePolicy(t *testing.T, name, namespace, host string) {
	t.Helper()
	apply(t, object{"apiVersion": "sandbox.garam.sh/v1alpha1", "kind": "EgressPolicy", "metadata": object{"name": name, "namespace": namespace},
		"spec": object{"hosts": []string{host + ".outside.svc.cluster.local:8080"}}})
}

// door is a volume of the Pod's that is a container's gateway socket.
func door(name, policy string) object {
	return object{"name": name, "csi": object{"driver": doorDriver, "readOnly": true, "volumeAttributes": object{"egressPolicy": policy}}}
}

// bodySpec is a Pod of three containers: one, with a door of the policy given, two, with a door of the
// policy two, and none, with no door.
func bodySpec(policy string) object {
	container := func(name string, uid int, mounts ...object) object {
		return object{
			"name": name, "image": busybox, "command": []string{"sh", "-c", "trap 'exit 0' TERM; while :; do sleep 1 & wait $!; done"},
			"securityContext": object{"runAsUser": uid, "allowPrivilegeEscalation": false, "capabilities": object{"drop": []string{"ALL"}}},
			"volumeMounts":    append([]object{{"name": "tools", "mountPath": "/tools"}}, mounts...),
		}
	}
	return object{
		"hostUsers": false, "automountServiceAccountToken": false, "terminationGracePeriodSeconds": 1,
		"securityContext": object{"runAsNonRoot": true, "runAsUser": 1000, "runAsGroup": 1000, "seccompProfile": object{"type": "RuntimeDefault"}},
		"volumes":         []object{{"name": "tools", "emptyDir": object{}}, door("one", policy), door("two", "two")},
		"containers": []object{
			container("one", 1001, object{"name": "one", "mountPath": doorPath}),
			container("two", 1002, object{"name": "two", "mountPath": doorPath}),
			container("none", 1003),
		},
	}
}

func applyBody(t *testing.T, name string, spec object) {
	t.Helper()
	t.Cleanup(func() {
		if t.Failed() {
			out, _ := run("", "kubectl", "-n", bodies, "describe", "pod", name)
			t.Log(out)
		}
	})
	apply(t, object{"apiVersion": "v1", "kind": "Pod", "metadata": object{"name": name, "namespace": bodies}, "spec": spec})
}

func readyBody(t *testing.T, name string) {
	t.Helper()
	must(t, "kubectl", "-n", bodies, "wait", "--for=condition=Ready", "pod/"+name, "--timeout=200s")
}

// startBody runs the Pod and answers its uid once it is ready.
func startBody(t *testing.T, name string, spec object) string {
	t.Helper()
	applyBody(t, name, spec)
	readyBody(t, name)
	return must(t, "kubectl", "-n", bodies, "get", "pod", name, "-o", "jsonpath={.metadata.uid}")
}

// giveAsk puts the program ask into the Pod.
func giveAsk(t *testing.T, pod string) {
	t.Helper()
	give(t, bodies, pod, "none", "ask")
}

// give puts a program, which the Makefile builds beside the tests, into the container's /tools.
func give(t *testing.T, namespace, pod, container, name string) {
	t.Helper()
	self, err := os.Executable()
	require.NoError(t, err)
	program, err := os.ReadFile(filepath.Join(filepath.Dir(self), name))
	require.NoError(t, err)
	_, err = run(string(program), "kubectl", "-n", namespace, "exec", "-i", pod, "-c", container, "--", "sh", "-ec",
		fmt.Sprintf("cat >/tools/.%[1]s; chmod 0755 /tools/.%[1]s; mv /tools/.%[1]s /tools/%[1]s", name))
	require.NoError(t, err)
}

// askDoor asks the URL by the container's door.
func askDoor(t *testing.T, pod, container, url string) string {
	t.Helper()
	out, _ := run("", "kubectl", "-n", bodies, "exec", pod, "-c", container, "--", "/tools/ask", url, doorPath+"/gateway.sock")
	return strings.TrimSpace(out)
}

// askDirect asks the URL over the Pod's network.
func askDirect(t *testing.T, pod, container, url string) string {
	t.Helper()
	out, _ := run("", "kubectl", "-n", bodies, "exec", pod, "-c", container, "--", "/tools/ask", url)
	return strings.TrimSpace(out)
}

// requireDoors requires that the Pod's two doors lead where their policies say. A gateway that started
// again has its table within the node agent's next pass.
func requireDoors(t *testing.T, pod string) {
	t.Helper()
	for container, url := range map[string]string{"one": oneURL, "two": twoURL} {
		eventually(t, "the door of "+container, func() error {
			if got := askDoor(t, pod, container, url); got != "200 "+container {
				return fmt.Errorf("the gateway answers %q", got)
			}
			return nil
		})
	}
}

// openDoors are the directories of the doors on the node.
func openDoors(t *testing.T) []string {
	t.Helper()
	found, err := filepath.Glob("/run/sluice/doors/*")
	require.NoError(t, err)
	return found
}

// doorMounts are the places doors are mounted at below the kubelet's directory.
func doorMounts(t *testing.T) []string {
	t.Helper()
	info, err := os.ReadFile("/proc/self/mountinfo")
	require.NoError(t, err)
	var found []string
	for line := range strings.Lines(string(info)) {
		if at := strings.Fields(line)[4]; strings.Contains(at, "/volumes/kubernetes.io~csi/") {
			found = append(found, at)
		}
	}
	return found
}

// requireDoorsOf requires that the two doors of the Pod of uid, each mounted once, are all there are.
func requireDoorsOf(t *testing.T, uid string) {
	t.Helper()
	eventually(t, "the doors are the Pod's two", func() error {
		mounts, doors := doorMounts(t), openDoors(t)
		if len(mounts) != 2 || len(doors) != 2 || !strings.Contains(mounts[0], uid) || !strings.Contains(mounts[1], uid) {
			return fmt.Errorf("the mounts are %q and the doors %q", mounts, doors)
		}
		return nil
	})
}

func restarts(t *testing.T, pod, want string) error {
	t.Helper()
	got := must(t, "kubectl", "-n", bodies, "get", "pod", pod, "-o",
		`jsonpath={.status.containerStatuses[?(@.name=="none")].restartCount} {.status.containerStatuses[?(@.name=="one")].restartCount} {.status.containerStatuses[?(@.name=="two")].restartCount}`)
	if got != want {
		return fmt.Errorf("the containers none, one and two started again %s times", got)
	}
	return nil
}

func requireRestarts(t *testing.T, pod, want string) {
	t.Helper()
	assert.NoError(t, restarts(t, pod, want))
}

// takeNodeAgentAway ends the node agent's Pod and answers what brings it back.
func takeNodeAgentAway(t *testing.T) func() {
	t.Helper()
	selector := func(value any) {
		doc, err := json.Marshal(object{"spec": object{"template": object{"spec": object{"nodeSelector": object{"mica-e2e-away": value}}}}})
		require.NoError(t, err)
		must(t, "kubectl", "-n", "mica-system", "patch", "daemonset", "mica-node", "--type=merge", "-p", string(doc))
	}
	selector("true")
	must(t, "kubectl", "-n", "mica-system", "wait", "--for=delete", "pod", "-l", "app.kubernetes.io/name=mica-node", "--timeout=100s")
	return func() {
		selector(nil)
		must(t, "kubectl", "-n", "mica-system", "rollout", "status", "daemonset/mica-node", "--timeout=200s")
	}
}

func nodeReady(t *testing.T) {
	t.Helper()
	eventually(t, "the node is ready", func() error {
		_, err := run("", "kubectl", "wait", "--for=condition=Ready", "node", "--all", "--timeout=10s")
		return err
	})
}

func restartGateway(t *testing.T) {
	t.Helper()
	must(t, "kubectl", "-n", "mica-gateway", "delete", "pod", "-l", "app.kubernetes.io/name=sluice", "--timeout=100s")
	must(t, "kubectl", "-n", "mica-gateway", "rollout", "status", "daemonset/sluice", "--timeout=100s")
}

// restartNode ends every container, takes away every mount of the kubelet's and empties /run of the
// gateway's part, as a reboot leaves them, but for what the test itself serves there. It starts
// Kubernetes then and waits until the Pod body runs.
func restartNode(t *testing.T) {
	t.Helper()
	must(t, "k3s-killall.sh")
	left, err := filepath.Glob("/run/sluice/*")
	require.NoError(t, err)
	for _, path := range left {
		if path != gatewayShared {
			require.NoError(t, os.RemoveAll(path))
		}
	}
	require.Empty(t, doorMounts(t), "the setup: no mount is left")
	must(t, "systemctl", "start", "k3s")
	nodeReady(t)
	eventually(t, "the container runs again", func() error {
		if out, err := run("", "kubectl", "-n", bodies, "exec", "body", "-c", "one", "--", "ls", doorPath+"/gateway.sock"); err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		return nil
	})
}

// requireRefusals requires that no container of a Pod runs whose door is not one container's, and that
// the Pod's events say why. The control is the Pod body, which has the same spec but for the change.
func requireRefusals(t *testing.T) {
	first := func(spec object, list string) object { return spec[list].([]object)[0] }
	cases := map[string]struct {
		change func(spec object)
		why    string
	}{
		"shared": {func(spec object) {
			none := spec["containers"].([]object)[2]
			none["volumeMounts"] = append(none["volumeMounts"].([]object), object{"name": "one", "mountPath": doorPath})
		}, "more than one container"},
		"writable": {func(spec object) { delete(spec["volumes"].([]object)[1]["csi"].(object), "readOnly") }, "not readOnly"},
		"attribute": {func(spec object) {
			spec["volumes"].([]object)[1]["csi"].(object)["volumeAttributes"].(object)["container"] = "two"
		}, `the attribute "container"`},
		"part": {func(spec object) {
			first(spec, "containers")["volumeMounts"].([]object)[1]["subPath"] = "gateway.sock"
		}, "subPath"},
		"both": {func(spec object) {
			one := first(spec, "containers")
			one["volumeMounts"] = append(one["volumeMounts"].([]object), object{"name": "two", "mountPath": "/run/sandbox/two"})
			spec["containers"].([]object)[1]["volumeMounts"] = []object{{"name": "tools", "mountPath": "/tools"}}
		}, "another door"},
		"many": {func(spec object) {
			for i := range 15 {
				spec["volumes"] = append(spec["volumes"].([]object), door(fmt.Sprintf("more-%d", i), "one"))
			}
		}, "a Pod may have 16"},
		"vm": {func(spec object) {
			delete(spec, "hostUsers")
			spec["runtimeClassName"] = "mica-light"
		}, "a VM"},
	}
	for name, c := range cases {
		spec := bodySpec("one")
		c.change(spec)
		applyBody(t, name, spec)
	}
	for name, c := range cases {
		eventually(t, "the Pod "+name+" is refused", func() error {
			events := must(t, "kubectl", "-n", bodies, "get", "events", "--field-selector", "involvedObject.name="+name+",reason=FailedMount", "-o", "jsonpath={.items[*].message}")
			if !strings.Contains(events, c.why) {
				return fmt.Errorf("its events are %q", events)
			}
			return nil
		})
		assert.Equal(t, "Pending", must(t, "kubectl", "-n", bodies, "get", "pod", name, "-o", "jsonpath={.status.phase}"), name)
		must(t, "kubectl", "-n", bodies, "delete", "pod", name, "--timeout=100s")
	}
}
