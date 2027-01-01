//go:build kubernetes_upgrade

package kubernetes_test

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	fromSnapshotAnnotation = "sandbox.garam.sh/from-snapshot"
	endpointAnnotation     = "sandbox.garam.sh/node-endpoint"

	// heldNode is a Node with no machine behind it (holdRollout).
	heldNode = "without-a-machine"
)

// classes are MICA's RuntimeClasses, one for each VMM.
var classes = []string{"mica-light", "mica-computer"}

//go:embed values.yaml
var installValues string

// upgradeValues are what the upgrade's tests set beside values.yaml: the node API, by which a client
// puts a Sandbox to sleep, the time after which one that sleeps goes to the node's disk, and the
// operator's own key of the gateway, by the name that was the default before MICA v0.5.0.
const upgradeValues = `node:
  diskAfter: 5s
  nodeAPI: {tlsSecretName: node-api}
gateway:
  keySecretName: sluice-keys
`

// release is one version of MICA, by the arguments node.sh takes.
type release struct{ tag, packages, chart, images string }

func releaseOf(t *testing.T, env string) release {
	t.Helper()
	f := strings.Fields(os.Getenv(env))
	require.Len(t, f, 4, "%s names a version, its packages, its chart and its images: run make test-kubernetes-upgrade", env)
	return release{tag: f[0], packages: f[1], chart: f[2], images: f[3]}
}

// deb is the file of the release's package name.
func (r release) deb(t *testing.T, name string) string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(r.packages, name+"_*.deb"))
	require.NoError(t, err)
	require.Len(t, found, 1, "the package %s of %s", name, r.tag)
	return found[0]
}

// saved is a Sandbox and what its VM held when it was last looked at: files in the claim, or in the
// emptyDir for none, and outside it, and a program that counts in memory.
type saved struct {
	name, boot, files string
	n                 int
}

const (
	writeOutside = "mkdir /tmp/outside; echo outside >/tmp/outside/file; chmod 600 /tmp/outside/file"
	readOutside  = "stat -c '%n %a %u:%g %s' /tmp/outside/file; cat /tmp/outside/file"
)

// upgrade is one node, the two releases it goes between and the Sandboxes on it.
type upgrade struct {
	from, to    release
	node        string
	certificate string
	mica        string
	// revision is the Helm revision of the release before, which going back names.
	revision string
}

// The steps are docs/operations/cluster-upgrade.md's, in its order. Each is a subtest, and one that
// fails ends the test, since the next starts from what it left.
func TestUpgrade_FromTheReleaseBefore(t *testing.T) {
	u := &upgrade{from: releaseOf(t, "UPGRADE_FROM"), to: releaseOf(t, "UPGRADE_TO")}
	u.node = strings.TrimSpace(must(t, "kubectl", "get", "nodes", "-o", "jsonpath={.items[*].metadata.name}"))
	step := func(name string, run func(*testing.T)) {
		t.Helper()
		if !t.Run(name, run) {
			t.FailNow()
		}
	}
	running, suspended, asleep := map[string]*saved{}, map[string]*saved{}, map[string]*saved{}
	snapshots := map[string]*saved{}

	step("the release before serves Sandboxes", func(t *testing.T) {
		u.serveNodeAPI(t)
		makeGatewayKey(t)
		u.helmUpgrade(t, u.from)
		u.revision = strings.TrimSpace(must(t, "kubectl", "-n", "mica-system", "get", "secrets", "-l", "owner=helm,status=deployed", "-o", "jsonpath={.items[*].metadata.labels.version}"))
		u.requireAgent(t, u.from)
		u.requireGateway(t, u.from)
		for _, class := range classes {
			running[class] = u.start(t, "running", class, true)
			suspended[class] = u.start(t, "suspended", class, true)
			asleep[class] = u.start(t, "asleep", class, true)
			snapshots[class] = u.start(t, "source", class, false)
			suspend(t, suspended[class].name, nil)
			u.sleepOnDisk(t, asleep[class].name)
			u.snapshot(t, snapshots[class].name)
			u.end(t, snapshots[class])
		}
	})

	step("the check passes", func(t *testing.T) {
		u.mica = u.unpackMica(t)
		out := u.check(t, u.to.tag, true)
		assert.Contains(t, out, u.from.tag)
		assert.NotContains(t, out, "warnings", "the target restores every VM saved on the node")
	})

	step("the new controller works with the old node agent and shim", func(t *testing.T) {
		u.importImages(t)
		u.holdRollout(t)
		u.helmUpgrade(t, u.to)
		must(t, "kubectl", "-n", "mica-system", "rollout", "status", "deployment", "--timeout=200s")
		u.requireAgent(t, u.from)
		for _, class := range classes {
			u.requireKept(t, running[class])
			made := u.start(t, "window", class, false)
			suspend(t, made.name, nil)
			resume(t, made.name)
			u.requireKept(t, made)
			u.sleepOnDisk(t, made.name)
			u.requireKept(t, made)
			u.end(t, made)
		}
		out := u.check(t, u.to.tag, true)
		assert.Contains(t, out, u.from.tag)
		assert.Contains(t, out, u.to.tag)
		u.requireAgent(t, u.from)
	})

	step("the new node agent works with the old shim and keeps every VM", func(t *testing.T) {
		u.releaseRollout(t)
		must(t, "kubectl", "-n", "mica-system", "rollout", "status", "daemonset/mica-node", "--timeout=230s")
		u.requireAgent(t, u.to)
		u.requireGateway(t, u.to)
		for _, class := range classes {
			u.requireKept(t, running[class])

			require.True(t, onDisk(t, asleep[class].name), "it sleeps on through the upgrade")
			u.requireKept(t, asleep[class])

			require.NotEmpty(t, annotation(t, suspended[class].name, suspendAnnotation))
			resume(t, suspended[class].name)
			u.requireKept(t, suspended[class])

			copied := *snapshots[class]
			copied.name = "copy-" + class
			u.startFrom(t, copied.name, class, snapshots[class].name)
			u.requireKept(t, &copied)
			u.end(t, &copied)

			// A VM the release before started runs on in the VMM it started in, and is saved by it.
			suspend(t, running[class].name, nil)
			resume(t, running[class].name)
			u.requireKept(t, running[class])
			u.sleepOnDisk(t, running[class].name)
			u.requireKept(t, running[class])

			u.end(t, u.start(t, "agent", class, false))
		}
	})

	step("the node's package is upgraded under its VMs", func(t *testing.T) {
		before := must(t, "systemctl", "show", "--property=MainPID", "k3s")
		// needrestart, which Ubuntu Server has, restarts k3s for the shims in its unit that run the file
		// replaced. The step that goes back has it do so.
		t.Log(must(t, "env", "NEEDRESTART_SUSPEND=1", "apt-get", "install", "-y", u.to.deb(t, "mica-node")))
		assert.Equal(t, before, must(t, "systemctl", "show", "--property=MainPID", "k3s"), "the package restarts nothing")
		for _, class := range classes {
			u.requireKept(t, running[class])
			u.end(t, u.start(t, "shim", class, false))
		}
		u.requireWindow(t, "node agent "+u.to.tag+", shim "+u.to.tag+", controller "+u.to.tag)
		out := u.check(t, u.to.tag, true)
		assert.NotContains(t, out, u.from.tag, "every step is taken")
		assert.NotContains(t, out, "warnings")
		assert.Contains(t, u.check(t, u.from.tag, false), "is older than", "going back is not the check's")
	})

	// Cloud Hypervisor's version differs between the two, so what the new one saved the old one does
	// not restore. Firecracker's does not.
	kept, cold, dozing := map[string]*saved{}, (*saved)(nil), (*saved)(nil)
	step("going back keeps the VMs and what it cannot restore", func(t *testing.T) {
		for _, class := range classes {
			kept[class] = u.start(t, "kept", class, false)
			suspend(t, kept[class].name, nil)
		}
		cold, dozing = u.start(t, "cold", "mica-computer", true), u.start(t, "dozing", "mica-computer", false)
		suspend(t, cold.name, nil)
		u.sleepOnDisk(t, dozing.name)

		must(t, "helm", "rollback", "mica", u.revision, "--namespace", "mica-system")
		must(t, "kubectl", "-n", "mica-system", "rollout", "status", "deployment", "--timeout=200s")
		must(t, "kubectl", "-n", "mica-system", "rollout", "status", "daemonset/mica-node", "--timeout=230s")
		u.requireAgent(t, u.from)
		t.Log(must(t, "apt-get", "install", "-y", "--allow-downgrades", u.from.deb(t, "mica-node")))
		for _, class := range classes {
			// needrestart restarted k3s, whose kubelet refuses an exec until it has read its Pods again.
			eventually(t, running[class].name+" is reached", func() error {
				_, err := run("", "kubectl", "exec", running[class].name, "--", "true")
				return err
			})
			u.requireKept(t, running[class])
			u.end(t, u.start(t, "back", class, false))
		}
		resume(t, kept["mica-light"].name)
		u.requireKept(t, kept["mica-light"])

		name := kept["mica-computer"].name
		patch(t, name, object{"spec": object{"operatingMode": "Running"}})
		eventually(t, name+" is refused", func() error {
			events, err := run("", "kubectl", "get", "events", "--field-selector", "involvedObject.kind=Pod,involvedObject.name="+name, "-o", "jsonpath={.items[*].message}")
			if err == nil && !strings.Contains(events, "was made by") {
				err = fmt.Errorf("the Pod's events are %q", events)
			}
			return err
		})
		require.NotEmpty(t, annotation(t, name, suspendAnnotation), "the snapshot is kept")

		_, err := run("", "kubectl", "exec", dozing.name, "--", "true")
		require.ErrorContains(t, err, "was made by")
		require.True(t, onDisk(t, dozing.name))

		must(t, "kubectl", "annotate", "sandbox", cold.name, suspendAnnotation+"-")
		resume(t, cold.name)
		assert.NotEqual(t, cold.boot, bootID(t, cold.name), "it boots cold")
		assert.Equal(t, cold.files, sh(t, cold.name, listTree))
	})

	step("upgrading again restores it", func(t *testing.T) {
		u.helmUpgrade(t, u.to)
		must(t, "kubectl", "-n", "mica-system", "rollout", "status", "daemonset/mica-node", "--timeout=230s")
		u.requireAgent(t, u.to)
		must(t, "apt-get", "install", "-y", u.to.deb(t, "mica-node"))
		u.requirePodsKnown(t)
		ready(t, kept["mica-computer"].name)
		for _, b := range []*saved{kept["mica-computer"], dozing, running["mica-light"], running["mica-computer"]} {
			u.requireKept(t, b)
		}
	})

	step("the claims' files outlive their VMs", func(t *testing.T) {
		for _, class := range classes {
			for _, box := range []*saved{running[class], suspended[class], asleep[class]} {
				deletePod(t, box.name)
				ready(t, box.name)
				assert.NotEqual(t, box.boot, bootID(t, box.name), "the VM is another one")
				assert.Equal(t, box.files, sh(t, box.name, listTree))
			}
		}
	})
}

// box is the name of a Sandbox of a class.
func box(what, class string) string { return what + "-" + strings.TrimPrefix(class, "mica-") }

// start runs a Sandbox and has it write its files.
func (u *upgrade) start(t *testing.T, what, class string, claimed bool) *saved {
	t.Helper()
	b := &saved{name: box(what, class)}
	claim := ""
	if claimed {
		claim = newVolume(t, b.name).name
	}
	startSandbox(t, b.name, specOf(class, claim))
	sh(t, b.name, tree+"\n"+writeOutside)
	b.boot, b.files, b.n = bootID(t, b.name), sh(t, b.name, listTree), count(t, b.name)
	return b
}

// startFrom runs a Sandbox whose VM is restored from a SandboxSnapshot.
func (u *upgrade) startFrom(t *testing.T, name, class, snapshot string) {
	t.Helper()
	describeOnFailure(t, name)
	apply(t, object{"apiVersion": "agents.x-k8s.io/v1beta1", "kind": "Sandbox",
		"metadata": object{"name": name, "annotations": object{fromSnapshotAnnotation: snapshot}},
		"spec":     object{"operatingMode": "Running", "podTemplate": object{"spec": specOf(class, "")}},
	})
	ready(t, name)
}

// specOf is podSpec for a class, asking for less CPU so that the node holds every Sandbox of a step.
func specOf(class, claim string) object {
	spec := podSpec(busybox, 1000, claim)
	spec["runtimeClassName"] = class
	spec["containers"].([]object)[0]["resources"] = object{
		"requests": object{"cpu": "50m", "memory": "256Mi"}, "limits": object{"cpu": "250m", "memory": "256Mi"},
	}
	return spec
}

// requireKept requires that the Sandbox's VM is the one looked at last, with its memory and its files.
func (u *upgrade) requireKept(t *testing.T, b *saved) {
	t.Helper()
	requireMemory(t, b.name, b.boot, b.n)
	assert.Equal(t, b.files, sh(t, b.name, listTree))
	assert.Equal(t, "/tmp/outside/file 600 1000:1000 8\noutside\n", sh(t, b.name, readOutside))
	b.n = count(t, b.name)
	require.False(t, t.Failed(), "%s is not what it was", b.name)
}

func (u *upgrade) end(t *testing.T, b *saved) {
	t.Helper()
	must(t, "kubectl", "delete", "sandbox", b.name, "--timeout=200s")
	gone(t, b.name)
}

// snapshot takes a SandboxSnapshot of the Sandbox's name of the Sandbox.
func (u *upgrade) snapshot(t *testing.T, name string) {
	t.Helper()
	apply(t, object{"apiVersion": "sandbox.garam.sh/v1alpha1", "kind": "SandboxSnapshot", "metadata": object{"name": name}, "spec": object{"sandboxName": name}})
	must(t, "kubectl", "wait", "--for=condition=Ready", "sandboxsnapshot/"+name, "--timeout=200s")
}

// serveNodeAPI makes what the node API needs of an operator: its serving pair, and the right to call
// it, which the ServiceAccount default gets.
func (u *upgrade) serveNodeAPI(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	key, certificate := filepath.Join(dir, "tls.key"), filepath.Join(dir, "tls.crt")
	address := strings.TrimSpace(must(t, "kubectl", "get", "node", u.node, "-o", `jsonpath={.status.addresses[?(@.type=="InternalIP")].address}`))
	must(t, "openssl", "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1", "-nodes", "-days", "2",
		"-subj", "/CN=node-api", "-addext", "subjectAltName=IP:"+address, "-keyout", key, "-out", certificate)
	must(t, "kubectl", "-n", "mica-system", "create", "secret", "tls", "node-api", "--cert="+certificate, "--key="+key)
	must(t, "kubectl", "create", "rolebinding", "node-api", "--clusterrole=sandbox-node-api", "--serviceaccount=default:default")
	pem, err := os.ReadFile(certificate)
	require.NoError(t, err)
	u.certificate = string(pem)
}

// sleepOnDisk has the node API pause the Sandbox and waits until its VM is on the node's disk.
func (u *upgrade) sleepOnDisk(t *testing.T, name string) {
	t.Helper()
	certificate := filepath.Join(t.TempDir(), "ca.crt")
	require.NoError(t, os.WriteFile(certificate, []byte(u.certificate), 0o600))
	token := strings.TrimSpace(must(t, "kubectl", "create", "token", "default", "--audience=sandbox-node-api"))
	// The node agent names the endpoint once it has seen the Sandbox's Pod run.
	var endpoint string
	eventually(t, name+" names its node's endpoint", func() error {
		if endpoint = annotation(t, name, endpointAnnotation); endpoint == "" {
			return fmt.Errorf("it has no annotation %s", endpointAnnotation)
		}
		return nil
	})
	out, err := run("Authorization: Bearer "+token, "curl", "--silent", "--show-error", "--fail-with-body", "--cacert", certificate, "--header", "@-", "--request", "POST",
		endpoint+"/v1/namespaces/default/sandboxes/"+name+"/pause")
	require.NoError(t, err, "%s", out)
	eventually(t, name+" sleeps on the node's disk", func() error {
		if !onDisk(t, name) {
			return fmt.Errorf("its Sleep condition is %q", sleepReason(t, name))
		}
		return nil
	})
}

func sleepReason(t *testing.T, name string) string {
	t.Helper()
	return must(t, "kubectl", "get", "sandbox", name, "-o", `jsonpath={.status.conditions[?(@.type=="sandbox.garam.sh/Sleep")].reason}`)
}

func onDisk(t *testing.T, name string) bool {
	t.Helper()
	return sleepReason(t, name) == "NodeSnapshot"
}

// makeGatewayKey makes the gateway's key as cluster-keys.md does, in the namespace the chart made.
func makeGatewayKey(t *testing.T) {
	t.Helper()
	key := filepath.Join(t.TempDir(), "gateway.pem")
	must(t, "openssl", "genpkey", "-algorithm", "X25519", "-out", key)
	must(t, "kubectl", "-n", "mica-gateway", "create", "secret", "generic", "sluice-keys", "--from-file=gateway.pem="+key)
}

// requireGateway requires that the gateway of the release runs on the node.
func (u *upgrade) requireGateway(t *testing.T, r release) {
	t.Helper()
	must(t, "kubectl", "-n", "mica-gateway", "rollout", "status", "daemonset/sluice", "--timeout=200s")
	assert.Equal(t, r.tag, must(t, "kubectl", "-n", "mica-gateway", "get", "pods", "-l", "app.kubernetes.io/name=sluice",
		"-o", `jsonpath={.items[*].metadata.labels.app\.kubernetes\.io/version}`))
}

// helmUpgrade upgrades the chart as cluster-upgrade.md does, from the release's file.
func (u *upgrade) helmUpgrade(t *testing.T, r release) {
	t.Helper()
	dir := t.TempDir()
	install, more := filepath.Join(dir, "values.yaml"), filepath.Join(dir, "upgrade-values.yaml")
	require.NoError(t, os.WriteFile(install, []byte(installValues), 0o600))
	require.NoError(t, os.WriteFile(more, []byte(upgradeValues), 0o600))
	must(t, "helm", "upgrade", "mica", r.chart, "--namespace", "mica-system", "--values", install, "--values", more)
}

// importImages gives the node the images of the tree under the chart's names, since the registry
// holds none of this commit.
func (u *upgrade) importImages(t *testing.T) {
	t.Helper()
	for _, name := range []string{"mica-node", "mica-controller"} {
		must(t, "k3s", "ctr", "-n", "k8s.io", "images", "import", "--index-name", "registry.garam.sh/mica/"+name+":"+u.to.tag, filepath.Join(u.to.images, name+"-"+u.to.tag+".oci.tar"))
	}
}

// requireAgent waits until the node's agent is the release's and ready.
func (u *upgrade) requireAgent(t *testing.T, r release) {
	t.Helper()
	eventually(t, "the node agent is of "+r.tag, func() error {
		out, err := run("", "kubectl", "-n", "mica-system", "get", "pods", "-l", "app.kubernetes.io/name=mica-node", "--field-selector", "spec.nodeName="+u.node,
			"-o", `jsonpath={range .items[*]}{.metadata.labels.app\.kubernetes\.io/version} {.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}`)
		if err == nil && out != r.tag+" True\n" {
			err = fmt.Errorf("the node agents are %q", out)
		}
		return err
	})
}

// holdRollout keeps the node's agent as it is through the chart's upgrade. The DaemonSet replaces one
// node's agent at a time and counts a node whose Pod is ending as the one, so a second Node is made
// whose Pod does not end.
func (u *upgrade) holdRollout(t *testing.T) {
	t.Helper()
	apply(t, object{"apiVersion": "v1", "kind": "Node", "metadata": object{"name": heldNode, "labels": object{"mica.garam.sh/node": "true"}}})
	var pod string
	eventually(t, "the DaemonSet makes the second Node's Pod", func() error {
		out := must(t, "kubectl", "-n", "mica-system", "get", "pods", "-l", "app.kubernetes.io/name=mica-node", "-o", `jsonpath={.items[?(@.status.phase=="Pending")].metadata.name}`)
		if pod = strings.TrimSpace(out); pod == "" {
			return fmt.Errorf("no Pod is Pending")
		}
		return nil
	})
	must(t, "kubectl", "-n", "mica-system", "patch", "pod", pod, "--type=merge", "-p", `{"metadata":{"finalizers":["mica.garam.sh/held-by-the-test"]}}`)
	must(t, "kubectl", "-n", "mica-system", "delete", "pod", pod, "--wait=false")
	eventually(t, "the second Node's Pod is ending", func() error {
		if must(t, "kubectl", "-n", "mica-system", "get", "pod", pod, "-o", "jsonpath={.metadata.deletionTimestamp}") == "" {
			return errRuns
		}
		return nil
	})
}

// releaseRollout takes the second Node away, and its Pods with it. The DaemonSets hear of no Node
// that is deleted, so each goes on waiting for that Node's Pod until something happens to one of its
// own.
func (u *upgrade) releaseRollout(t *testing.T) {
	t.Helper()
	must(t, "kubectl", "delete", "node", heldNode)
	out := must(t, "kubectl", "-n", "mica-system", "get", "pods", "-l", "app.kubernetes.io/name=mica-node", "-o", "json")
	var pods struct {
		Items []struct {
			Metadata struct{ Name, DeletionTimestamp string }
		}
	}
	require.NoError(t, json.Unmarshal([]byte(out), &pods))
	for _, p := range pods.Items {
		if p.Metadata.DeletionTimestamp != "" {
			must(t, "kubectl", "-n", "mica-system", "patch", "pod", p.Metadata.Name, "--type=merge", "-p", `{"metadata":{"finalizers":null}}`)
		}
	}
	eventually(t, "the gateway's Pod of the second Node is gone", func() error {
		out := must(t, "kubectl", "-n", "mica-gateway", "get", "pods", "-l", "app.kubernetes.io/name=sluice", "-o",
			`jsonpath={.items[?(@.spec.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms[0].matchFields[0].values[0]=="`+heldNode+`")].metadata.name}`)
		if out = strings.TrimSpace(out); out == "" {
			return nil
		}
		must(t, "kubectl", "-n", "mica-gateway", "delete", "pod", out, "--ignore-not-found", "--wait=false")
		return fmt.Errorf("the Pod %s is there", out)
	})
}

// requirePodsKnown waits until the kubelet has every running Pod of the test. needrestart may restart
// k3s as part of installing a package, and the kubelet that starts refuses an exec into a Pod with
// "pod does not exist" until it has read its Pods again.
func (u *upgrade) requirePodsKnown(t *testing.T) {
	t.Helper()
	eventually(t, "the kubelet has the running Pods", func() error {
		running, err := run("", "kubectl", "get", "pods", "--field-selector", "status.phase=Running,spec.nodeName="+u.node, "-o", "jsonpath={.items[*].metadata.uid}")
		if err != nil {
			return err
		}
		known, err := run("", "kubectl", "get", "--raw", "/api/v1/nodes/"+u.node+"/proxy/pods")
		if err != nil {
			return err
		}
		for uid := range strings.FieldsSeq(running) {
			if !strings.Contains(known, uid) {
				return fmt.Errorf("it does not have the Pod %s", uid)
			}
		}
		return nil
	})
}

// requireWindow waits until the Node says that its programs are of the releases and in one window. The
// node agent reads the controller's release every 5 minutes.
func (u *upgrade) requireWindow(t *testing.T, releases string) {
	t.Helper()
	var out string
	for end := time.Now().Add(6 * time.Minute); time.Now().Before(end); time.Sleep(2 * time.Second) {
		out = must(t, "kubectl", "get", "node", u.node, "-o", `jsonpath={.status.conditions[?(@.type=="mica.garam.sh/ReleaseWindow")].status} {.status.conditions[?(@.type=="mica.garam.sh/ReleaseWindow")].message}`)
		if out == "True "+releases {
			return
		}
	}
	require.Equal(t, "True "+releases, out)
}

// unpackMica answers the program mica of the tree's package, run as from an operator's machine: the
// node does not get the package.
func (u *upgrade) unpackMica(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "mica")
	require.NoError(t, err)
	must(t, "dpkg-deb", "--extract", u.to.deb(t, "mica"), dir)
	return filepath.Join(dir, "usr/bin/mica")
}

// check runs mica cluster upgrade-check and answers what it printed.
func (u *upgrade) check(t *testing.T, tag string, passes bool) string {
	t.Helper()
	out, err := run("", u.mica, "cluster", "upgrade-check", "--to", tag, "--kubeconfig", os.Getenv("KUBECONFIG"))
	t.Logf("upgrade-check --to %s: %v\n%s", tag, err, out)
	if passes {
		require.NoError(t, err)
	} else {
		require.Error(t, err)
		out += err.Error()
	}
	return out
}
